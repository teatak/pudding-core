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
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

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

func (e *Engine) streamCodexTurn(ctx context.Context, id, turnID string, resolved *resolvedModel, parts *turnPartAccumulator, active *activeTurn) (store.TurnStatus, string, store.AgentMode) {
	mode := resolved.mode
	fail := func(err error) (store.TurnStatus, string, store.AgentMode) {
		if ctx.Err() != nil {
			return store.TurnCancelled, "", mode
		}
		return store.TurnFailed, err.Error(), mode
	}
	cfg := resolved.config.LocalAgent
	if cfg == nil || (!isInteractiveAgentSource(cfg.Source) && cfg.Source != assistantResultSource) || e.codexAccounts == nil {
		return fail(ErrLocalAgentDesktop)
	}
	// Keep the same process and native turn while its account credential rotates.
	ctx, credential, release, err := e.codexAccounts.BeginTurn(ctx, cfg.AccountID)
	if err != nil {
		return fail(err)
	}
	defer release()
	sum := sha256.Sum256([]byte(cfg.AccountID))
	home := filepath.Join(e.attachmentHome, "local-agents", "codex", hex.EncodeToString(sum[:]))
	prep, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	secret := ""
	if e.localHostEndpoint != "" {
		secret = e.registerLocalHost(id, codexruntime.HostName, false)
		defer e.revokeLocalHost(secret)
	}
	cli, err := codexruntime.Open(prep, codexaccount.Executable(), home, cfg.CWD, credential.Token, secret)
	if err != nil {
		return fail(err)
	}
	defer cli.Close()
	state, err := e.store.GetLocalAgentState(ctx, id, codexaccount.Provider, cfg.AccountID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fail(err)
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
	thread, err := cli.Thread(prep, state.AgentSessionID, cfg.CWD, resolved.model, e.localHostEndpoint, session.ApprovalMode)
	if err != nil {
		return fail(err)
	}
	state.AgentSessionID = thread
	if err = e.store.PutLocalAgentState(ctx, state); err != nil {
		return fail(err)
	}
	cancel()
	partsIn, err := e.localTurnInput(ctx, id, turnID, state.LastTurnID == "")
	if err != nil {
		return fail(err)
	}
	input, err := e.codexInput(id, partsIn)
	if err != nil {
		return fail(err)
	}
	history, err := e.localPendingHistory(ctx, id, turnID, state.LastTurnID, secret != "")
	if err != nil {
		return fail(err)
	}
	if len(history) > 0 {
		input = append([]codexruntime.Input{{Type: "text", Text: history[0].Text}}, input...)
		if reason != "" {
			if err = e.store.RecordLocalAgentContext(ctx, id, turnID, store.LocalAgentContext{Reason: reason}); err != nil {
				return fail(err)
			}
		}
	}
	var outputMu sync.Mutex
	hostCtx, stopHost := context.WithCancel(ctx)
	defer stopHost()
	hostTurn := &LocalHostTurn{SessionID: id, TurnID: turnID, Context: hostCtx, mu: &outputMu, active: active, parts: parts, guideDigests: maps.Clone(state.GuideDigests)}
	if secret != "" {
		hostTurn.projectRulesDigest = state.ProjectRulesDigest
		hostTurn.userInstructionsDigest = state.UserInstructionsDigest
		hostPrompt, err := e.localHostPrompt(ctx, hostTurn, codexruntime.HostName)
		if err != nil {
			return fail(err)
		}
		input = append([]codexruntime.Input{{Type: "text", Text: hostPrompt}}, input...)
		e.startLocalHost(secret, hostTurn)
	}
	tools := codexToolTurn{engine: e, sessionID: id, turnID: turnID, parts: parts, calls: make(map[string]tool.Call)}
	result, err := cli.Run(ctx, thread, resolved.model, cfg.ReasoningEffort, input, codexruntime.Handlers{
		PreviousTotalTokens: state.CodexReportedTotal,
		RecordUsage: func(u codexruntime.Tokens) {
			e.recordUsage(context.WithoutCancel(ctx), id, turnID, resolved.providerName, resolved.model, 0, provider.UsageInfo{
				InputUncachedTokens:   max(0, u.InputTokens-u.CachedInputTokens-u.CacheWriteInputTokens),
				InputCachedTokens:     u.CachedInputTokens,
				CacheCreationTokens:   u.CacheWriteInputTokens,
				OutputContentTokens:   max(0, u.OutputTokens-u.ReasoningOutputTokens),
				OutputReasoningTokens: u.ReasoningOutputTokens,
			}, 1)
		},
		Tool: func(item codexruntime.Item, raw json.RawMessage, complete bool) error {
			outputMu.Lock()
			defer outputMu.Unlock()
			return tools.update(item, raw, complete, ctx.Err() != nil)
		},
		Approval: func(approvalCtx context.Context, method string, req codexruntime.Approval) string {
			return tools.permission(approvalCtx, method, req)
		},
		Ready:    func() { active.mu.Lock(); defer active.mu.Unlock(); active.acceptingSteers = ctx.Err() == nil },
		Steering: active.steerNotify,
		TakeSteers: func(seal bool) ([]codexruntime.Input, error) {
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
			part := provider.PartText
			if thought {
				part = provider.PartThought
			}
			return e.localOutputDelta(id, turnID, parts, part, text)
		},
	})
	if result.Status == "failed" && ctx.Err() == nil {
		expires := credential.ExpiresAt()
		slog.WarnContext(ctx, "engine: Codex turn failed", "sessionID", id, "turnID", turnID,
			"codexThreadID", thread, "codexTurnID", result.TurnID, "accessTokenExpiresAt", expires.UTC(),
			"accessTokenExpired", !time.Now().Before(expires))
	}
	active.stopAcceptingSteers()
	stopHost()
	e.finishLocalHost(secret, hostTurn)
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
	if saveErr := e.store.PutLocalAgentState(context.Background(), state); saveErr != nil {
		return fail(saveErr)
	}
	if err != nil {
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
