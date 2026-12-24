package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// Ordinary conversation lookup also runs for usage display when signed out.
// An executor must pin a usable registration before its turn enters the queue.
func (e *Engine) codexAccountID(executor bool) (string, error) {
	if e.codexAccounts == nil {
		return "", ErrLocalAgent
	}
	state, err := e.codexAccounts.Status()
	if err != nil {
		return "", err
	}
	if executor {
		if !state.Installed {
			return "", codexaccount.ErrNotInstalled
		}
		if state.Active == "" || !slices.ContainsFunc(state.Accounts, func(a codexaccount.Account) bool { return a.ID == state.Active && a.SignedIn && a.PlanEnabled }) {
			return "", codexaccount.ErrSignedOut
		}
	}
	return state.Active, nil
}

type codexSessionRuntime struct {
	mu            sync.Mutex
	client        *codexruntime.Client
	hostSecret    string
	accountID     string
	cwd           string
	approvalMode  store.ApprovalMode
	hostEndpoint  string
	threadID      string
	hosted        bool
	executorState store.LocalAgentState
	resetPending  atomic.Bool

	// Indexed under Engine.localMu for account/project-wide invalidation without
	// blocking on an active turn's mutex.
	metaAccountID string
	metaProjectID string
}

func (e *Engine) codexRuntime(id string) *codexSessionRuntime {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	if e.codexRuntimes == nil {
		e.codexRuntimes = map[string]*codexSessionRuntime{}
	}
	if e.codexRuntimes[id] == nil {
		e.codexRuntimes[id] = &codexSessionRuntime{}
	}
	return e.codexRuntimes[id]
}

func (e *Engine) closeCodexRuntimeLocked(rt *codexSessionRuntime) {
	if rt.client != nil {
		e.revokeLocalHost(rt.hostSecret)
		rt.client.Close()
		rt.client = nil
	}
	rt.hostSecret = ""
	rt.accountID = ""
	rt.cwd = ""
	rt.approvalMode = ""
	rt.hostEndpoint = ""
	rt.threadID = ""
	rt.hosted = false
	rt.resetPending.Store(false)
	e.localMu.Lock()
	rt.metaAccountID = ""
	rt.metaProjectID = ""
	e.localMu.Unlock()
}

func (e *Engine) resetCodexRuntime(rt *codexSessionRuntime) {
	if rt == nil {
		return
	}
	rt.resetPending.Store(true)
	if rt.mu.TryLock() {
		e.closeCodexRuntimeLocked(rt)
		rt.mu.Unlock()
	}
}

func (e *Engine) resetCodexSession(sessionID string) {
	e.localMu.Lock()
	rt := e.codexRuntimes[sessionID]
	e.localMu.Unlock()
	e.resetCodexRuntime(rt)
}

func (e *Engine) resetCodexProject(projectID string) {
	if projectID == "" {
		return
	}
	e.localMu.Lock()
	var targets []*codexSessionRuntime
	for _, rt := range e.codexRuntimes {
		if rt.metaProjectID == projectID {
			targets = append(targets, rt)
		}
	}
	e.localMu.Unlock()
	for _, rt := range targets {
		e.resetCodexRuntime(rt)
	}
}

func (e *Engine) CloseCodexAccount(accountID string) {
	e.localMu.Lock()
	var targets []*codexSessionRuntime
	for _, rt := range e.codexRuntimes {
		if accountID == "" || rt.metaAccountID == accountID {
			targets = append(targets, rt)
		}
	}
	e.localMu.Unlock()
	for _, rt := range targets {
		e.resetCodexRuntime(rt)
	}
}

func (e *Engine) codexInput(id string, input []store.ContentPart) ([]codexruntime.Input, error) {
	// Share Pudding's text, UI reference and attachment resolution with the ACP path.
	blocks, err := e.localPrompt(id, input, &store.LocalAgentState{Image: true, EmbeddedContext: true, Provider: codexaccount.Provider})
	if err != nil {
		return nil, err
	}
	var result []codexruntime.Input
	for _, b := range blocks {
		switch b.Type {
		case "text":
			result = append(result, codexruntime.Input{Type: "text", Text: b.Text})
		case "image":
			result = append(result, codexruntime.Input{Type: "image", URL: "data:" + b.MIMEType + ";base64," + b.Data})
		case "resource":
			resource := b.Resource.(map[string]string)
			result = append(result, codexruntime.Input{Type: "text", Text: resource["uri"] + "\n" + resource["text"]})
		}
	}
	return result, nil
}

func (rt *codexSessionRuntime) closeExecutor(e *Engine) { e.closeCodexRuntimeLocked(rt) }

func (rt *codexSessionRuntime) prompt(ctx context.Context, e *Engine, t hostedTurn, explicit []store.ContentPart) (store.TurnStatus, string, store.AgentMode) {
	id, turnID, resolved, parts, active := t.sessionID, t.turnID, t.model, t.parts, t.active
	mode := resolved.mode
	fail := func(err error) (store.TurnStatus, string, store.AgentMode) {
		if ctx.Err() != nil {
			return store.TurnCancelled, "", mode
		}
		return store.TurnFailed, err.Error(), mode
	}
	cfg := resolved.config.LocalAgent
	if cfg == nil || (!isInteractiveAgentSource(cfg.Source) && cfg.Source != assistantResultSource && !isWidgetAction(ctx, cfg.Source)) || e.codexAccounts == nil {
		return fail(ErrLocalAgentDesktop)
	}
	// Keep the same process and native turn while its account credential rotates.
	ctx, credential, release, err := e.codexAccounts.BeginTurn(ctx, cfg.AccountID)
	if err != nil {
		return fail(err)
	}
	defer release()
	flow := currentOrchestration(ctx)
	executor := parts.execution != nil
	temporary := executor && !flow.shared
	continueThread := explicit != nil && !temporary
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if err := e.auxCtx.Err(); err != nil {
		return fail(err)
	}
	sum := sha256.Sum256([]byte(cfg.AccountID))
	home := filepath.Join(e.attachmentHome, "local-agents", "codex", hex.EncodeToString(sum[:]))
	prep, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var state *store.LocalAgentState
	if temporary {
		state = &rt.executorState
		state.CWD = cfg.CWD
	} else {
		state, err = e.store.GetLocalAgentState(ctx, id, codexaccount.Provider, cfg.AccountID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fail(err)
		}
	}
	reason := ""
	if state == nil || state.CWD != cfg.CWD {
		reason = "first_use"
		if state != nil {
			reason = "directory_changed"
		}
		state = &store.LocalAgentState{Provider: codexaccount.Provider, AccountID: cfg.AccountID, SessionID: id, CWD: cfg.CWD, Image: true, EmbeddedContext: true}
	}
	// The session owns the policy, including changes made while this turn was queued.
	session, err := e.store.GetSession(prep, id)
	if err != nil {
		return fail(err)
	}
	reuse := rt.client != nil &&
		rt.client.Alive() &&
		!rt.resetPending.Load() &&
		rt.accountID == cfg.AccountID &&
		rt.cwd == cfg.CWD &&
		(flow != nil || rt.approvalMode == session.ApprovalMode) &&
		rt.hosted == (flow != nil) &&
		rt.hostEndpoint == e.localHostEndpoint &&
		rt.threadID != "" &&
		rt.threadID == state.AgentSessionID
	if continueThread && !reuse {
		return fail(errors.New("Codex planner thread is no longer available"))
	}
	if temporary && !reuse && state.AgentSessionID != "" {
		return fail(errors.New("Codex execution thread is no longer available for this plan revision"))
	}
	if flow != nil && !continueThread && (!temporary || rt.client == nil) {
		models, err := e.codexAccounts.Models(prep, cfg.AccountID)
		if err != nil {
			return fail(err)
		}
		index := slices.IndexFunc(models, func(m acp.CatalogModel) bool { return m.ID == resolved.model })
		if index < 0 {
			return fail(errors.New("selected Codex model or reasoning effort is unavailable"))
		}
		model := models[index]
		roles := []*provider.LocalAgentConfig{cfg}
		if flow.shared {
			roles = append(roles, flow.model.Config.LocalAgent)
		}
		for _, role := range roles {
			// turn/start retains the last effort. Send an explicit level on
			// every shared phase, including the return to the planner.
			if flow.shared && role.ReasoningEffort == "" {
				role.ReasoningEffort = model.DefaultReasoning
				if role.ReasoningEffort == "" {
					return fail(errors.New("Codex did not report a default reasoning effort"))
				}
			}
			if role.ReasoningEffort != "" && !slices.ContainsFunc(model.ReasoningOptions, func(option acp.Choice) bool { return option.Value == role.ReasoningEffort }) {
				return fail(errors.New("selected Codex model or reasoning effort is unavailable"))
			}
		}
	}
	var cli *codexruntime.Client
	var secret, thread string
	if reuse {
		cli = rt.client
		secret = rt.hostSecret
		thread = rt.threadID
		cli.SetTokenProvider(credential.Token)
	} else {
		e.closeCodexRuntimeLocked(rt)
		if e.localHostEndpoint != "" {
			secret = e.registerLocalHost(id, false)
		}
		cli, err = codexruntime.Open(prep, e.auxCtx, codexaccount.Executable(), home, cfg.CWD, credential.Token, secret)
		if err != nil {
			e.revokeLocalHost(secret)
			return fail(err)
		}
		if flow != nil {
			thread, err = cli.HostedThread(prep, state.AgentSessionID, cfg.CWD, resolved.model, e.localHostEndpoint, temporary)
		} else {
			thread, err = cli.Thread(prep, state.AgentSessionID, cfg.CWD, resolved.model, e.localHostEndpoint, session.ApprovalMode)
		}
		if err != nil {
			cli.Close()
			e.revokeLocalHost(secret)
			return fail(err)
		}
		rt.client = cli
		rt.hostSecret = secret
		rt.accountID = cfg.AccountID
		rt.cwd = cfg.CWD
		rt.approvalMode = session.ApprovalMode
		rt.hosted = flow != nil
		rt.hostEndpoint = e.localHostEndpoint
		rt.threadID = thread
		rt.resetPending.Store(false)
		e.localMu.Lock()
		rt.metaAccountID = cfg.AccountID
		rt.metaProjectID = session.ProjectID
		e.localMu.Unlock()
	}
	closeRuntime := false
	defer func() {
		if rt.client != nil {
			rt.client.SetTokenProvider(nil)
		}
		if closeRuntime || rt.resetPending.Load() || (rt.client != nil && !rt.client.Alive()) {
			e.closeCodexRuntimeLocked(rt)
		}
	}()
	state.AgentSessionID = thread
	if !temporary {
		if err = e.store.PutLocalAgentState(ctx, state); err != nil {
			closeRuntime = true
			return fail(err)
		}
	}
	cancel()
	var input []codexruntime.Input
	if explicit != nil {
		input, err = e.codexInput(id, explicit)
	} else {
		input, err = e.codexConversationInput(ctx, id, turnID, state.LastTurnID, secret != "", reason)
	}
	if err != nil {
		return fail(err)
	}
	var outputMu sync.Mutex
	hostCtx, stopHost := context.WithCancel(ctx)
	defer stopHost()
	hostTurn := &LocalHostTurn{
		SessionID:     id,
		TurnID:        turnID,
		Context:       hostCtx,
		mu:            &outputMu,
		active:        active,
		parts:         parts,
		guideDigests:  maps.Clone(state.GuideDigests),
		readOnlyRoots: codexSystemSkillRoots(home),
	}
	if secret != "" {
		hostTurn.projectRulesDigest = state.ProjectRulesDigest
		hostTurn.userInstructionsDigest = state.UserInstructionsDigest
		hostPrompt, err := e.localHostPrompt(ctx, hostTurn, false)
		if err != nil {
			return fail(err)
		}
		input = append([]codexruntime.Input{{Type: "text", Text: hostPrompt}}, input...)
		e.startLocalHost(secret, hostTurn)
	}
	tools := codexToolTurn{engine: e, sessionID: id, turnID: turnID, cwd: cfg.CWD, parts: parts, calls: make(map[string]tool.Call)}
	result, err := cli.Run(hostCtx, thread, resolved.model, cfg.ReasoningEffort, input, codexruntime.Handlers{
		RequestSummary:      !executor,
		PreviousTotalTokens: state.CodexReportedTotal,
		RecordUsage: func(u codexruntime.Tokens) {
			e.recordUsage(context.WithoutCancel(ctx), id, turnID, resolved.providerName, resolved.model, 0, codexUsageInfo(u), 1)
		},
		TurnDiff: tools.finishFileEdit,
		Tool: func(item codexruntime.Item, raw json.RawMessage, complete bool) error {
			outputMu.Lock()
			defer outputMu.Unlock()
			tools.finishFileEdit("")
			if item.Type == "fileChange" && item.ID != "" && e.turnFiles != nil && e.LocalHostMode(hostTurn, session.ActiveMode) == store.ModeCode {
				tools.trackFiles(hostCtx, item, complete)
			}
			return tools.update(item, raw, complete, ctx.Err() != nil)
		},
		Approval: func(approvalCtx context.Context, method string, req codexruntime.Approval) string {
			if flow != nil {
				return "cancel"
			}
			return tools.permission(approvalCtx, method, req)
		},
		Ready: func() {
			active.mu.Lock()
			defer active.mu.Unlock()
			active.checkLocalSteer = nil
			if executor {
				active.pauseExecutor = stopHost
			}
			active.acceptingSteers = ctx.Err() == nil
		},
		Steering: active.steerNotify,
		TakeSteers: func(seal bool) ([]codexruntime.Input, error) {
			if executor {
				if seal {
					active.stopAcceptingSteers()
				}
				return nil, nil
			}
			outputMu.Lock()
			defer outputMu.Unlock()
			message, err := e.takeLocalSteers(turnID, parts, active, seal)
			if len(message) == 0 || err != nil {
				return nil, err
			}
			return e.codexInput(id, message)
		},
		Delta: func(thought bool, text string) error {
			outputMu.Lock()
			defer outputMu.Unlock()
			if executor {
				return nil
			}
			if flow != nil && flow.plan != "" {
				return nil
			}
			part := provider.PartText
			if thought {
				part = provider.PartThought
			}
			return e.localOutputDelta(id, turnID, parts, part, text)
		},
	})
	tools.finishFileEdit("")
	if result.Status == "failed" && ctx.Err() == nil {
		expires := credential.ExpiresAt()
		slog.WarnContext(ctx, "engine: Codex turn failed", "sessionID", id, "turnID", turnID,
			"codexThreadID", thread, "codexTurnID", result.TurnID, "accessTokenExpiresAt", expires.UTC(),
			"accessTokenExpired", !time.Now().Before(expires))
	}
	active.stopAcceptingSteers()
	stopHost()
	e.finishLocalHost(secret, hostTurn)
	if err == nil && flow != nil && flow.plan != "" && (len(tools.calls) > 0 || !cli.Alive()) {
		err = errors.New("Codex planner did not finish cleanly")
	}
	if closeErr := tools.finish(ctx.Err() != nil); err == nil && closeErr != nil {
		err = closeErr
	}
	if err == nil && secret != "" {
		state.GuideDigests = hostTurn.guideDigests
		state.ProjectRulesDigest = hostTurn.projectRulesDigest
		state.UserInstructionsDigest = hostTurn.userInstructionsDigest
	}
	if session, readErr := e.store.GetSession(context.Background(), id); readErr == nil {
		mode = e.LocalHostMode(hostTurn, session.ActiveMode)
	} else if err == nil {
		err = readErr
	}
	if result.HasUsage {
		state.ContextSize = result.Usage.ModelContextWindow
		state.ContextUsed = result.Usage.Last.TotalTokens
		state.CodexReportedTotal = result.Usage.Total.TotalTokens
	}
	if err == nil && (result.Status == "completed" || result.Status == "interrupted") {
		state.LastTurnID = turnID
	}
	if !temporary {
		if saveErr := e.store.PutLocalAgentState(context.Background(), state); saveErr != nil {
			closeRuntime = true
			return fail(saveErr)
		}
	}
	if err != nil {
		closeRuntime = true
		return fail(err)
	}
	switch result.Status {
	case "completed":
		return store.TurnCompleted, "", mode
	case "interrupted":
		return store.TurnCancelled, "", mode
	}
	return fail(fmt.Errorf("Codex turn ended with status %s", result.Status))
}

func codexUsageInfo(u codexruntime.Tokens) provider.UsageInfo {
	return provider.UsageInfo{
		InputUncachedTokens:   max(0, u.InputTokens-u.CachedInputTokens-u.CacheWriteInputTokens),
		InputCachedTokens:     u.CachedInputTokens,
		CacheCreationTokens:   u.CacheWriteInputTokens,
		OutputContentTokens:   max(0, u.OutputTokens-u.ReasoningOutputTokens),
		OutputReasoningTokens: u.ReasoningOutputTokens,
	}
}

func (e *Engine) codexConversationInput(ctx context.Context, id, turnID, lastTurnID string, host bool, reason string) ([]codexruntime.Input, error) {
	partsIn, noticeTurnID, err := e.localTurnInput(ctx, id, turnID, lastTurnID == "")
	if err != nil {
		return nil, err
	}
	input, err := e.codexInput(id, partsIn)
	if err != nil {
		return nil, err
	}
	history, err := e.localPendingHistory(ctx, id, turnID, lastTurnID, noticeTurnID, host)
	if err != nil {
		return nil, err
	}
	if len(history) > 0 {
		input = append([]codexruntime.Input{{Type: "text", Text: history[0].Text}}, input...)
		if reason != "" {
			if err = e.store.RecordLocalAgentContext(ctx, id, turnID, store.LocalAgentContext{Reason: reason}); err != nil {
				return nil, err
			}
		}
	}
	return input, nil
}

func codexSystemSkillRoots(codexHome string) []tool.ReadOnlyRoot {
	codexHome = filepath.Clean(strings.TrimSpace(codexHome))
	if codexHome == "" || !filepath.IsAbs(codexHome) {
		return nil
	}
	return []tool.ReadOnlyRoot{{
		Root:        filepath.Join(codexHome, "skills", ".system"),
		BoundaryDir: codexHome,
	}}
}
