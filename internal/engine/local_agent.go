package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/contextbuilder"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/sessionworkspace"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

const RequestSourceHeader = "X-Pudding-Request-Source"

const remoteConversationSource = "remote-conversation"

// Set for a due occurrence or an accepted turn running its own scheduled task.
const scheduledTaskSource = "scheduled-task"
const assistantResultSource = "assistant-task-result"

type requestSourceKey struct{}

func WithRequestSource(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, requestSourceKey{}, source)
}
func IsDesktopRequest(ctx context.Context) bool { return ctx.Value(requestSourceKey{}) == "desktop" }

// AllowRemoteConversation admits paired browser requests at interactive endpoints.
func AllowRemoteConversation(ctx context.Context) context.Context {
	if ctx.Value(requestSourceKey{}) == "remote" {
		return WithRequestSource(ctx, remoteConversationSource)
	}
	return ctx
}

func isInteractiveAgentSource(source string) bool {
	return source == "desktop" || source == remoteConversationSource
}

func isTaskAgentSource(source string) bool {
	return source == scheduledTaskSource || source == assistantResultSource
}

// A parent turn can offer local work before the target agent is selected.
// Each selected profile still has to pass agentSourceAllowed.
func isAgentSource(source string) bool {
	return isInteractiveAgentSource(source) || isTaskAgentSource(source)
}

func isACPProvider(id string) bool {
	return acp.IsProvider(id) && id != codexaccount.Provider
}

func standardACPProvider(id string) bool {
	return isACPProvider(id) && id != acp.Provider
}

func agentSourceAllowed(source, providerName string) bool {
	return isInteractiveAgentSource(source) || isACPProvider(providerName) && isTaskAgentSource(source)
}

func interactiveAgentRequest(ctx context.Context) bool {
	source, _ := ctx.Value(requestSourceKey{}).(string)
	return isInteractiveAgentSource(source)
}

// Check remote model selections before storing a reference to a local agent.
// An actual launch always resolves the enabled profile through agentAdapter.
func (e *Engine) SupportsRemoteLocalAgent(provider string) bool {
	if provider == acp.Provider || provider == codexaccount.Provider {
		return true
	}
	if !standardACPProvider(provider) {
		return false
	}
	profiles, err := e.config.ListAgents()
	if err != nil {
		slog.Warn("remote ACP access disabled: cannot read profiles", "err", err)
		return false
	}
	return slices.ContainsFunc(profiles, func(p config.AgentProfile) bool { return p.Enabled && p.ID == provider })
}

// Only the dedicated remote endpoints upgrade a paired request to an
// interactive source. The adapter still resolves an enabled profile locally.
func allowACPDiscovery(ctx context.Context, id string) bool {
	return IsDesktopRequest(ctx) || ctx.Value(requestSourceKey{}) == remoteConversationSource && standardACPProvider(id)
}

var ErrLocalAgent = errors.New("local agent unavailable")
var ErrLocalAgentDesktop = errors.New("local Agent conversations require an interactive desktop request")

func (e *Engine) LocalAgentCatalog(ctx context.Context) (acp.Catalog, error) {
	if !interactiveAgentRequest(ctx) {
		return acp.Catalog{}, ErrLocalAgentDesktop
	}
	catalog, err := e.agentCatalog(ctx, acp.Provider, "")
	if errors.Is(err, ErrLocalAgent) {
		return acp.Catalog{Status: "not_installed", Models: []acp.CatalogModel{}}, nil
	}
	return catalog, err
}

// Only Codex has a separate account service. All ACP launches require an
// enabled local profile, including queued turns and secondary uses of AGY.
func (e *Engine) agentAdapter(id string) (agentAdapter, error) {
	if id == codexaccount.Provider {
		return codexAdapter, nil
	}
	profiles, err := e.config.ListAgents()
	if err != nil {
		return agentAdapter{}, err
	}
	for _, p := range profiles {
		if p.ID != id {
			continue
		}
		if !p.Enabled {
			return agentAdapter{}, fmt.Errorf("%w: disabled agent", ErrLocalAgent)
		}
		agent := p.Agent().WithSearchPath(tool.AgentSearchPath())
		return acpAdapter(&agent), nil
	}
	if id == acp.Provider && e.localAgentPaths != nil {
		return acpAdapter(&acp.Antigravity), nil
	}
	return agentAdapter{}, fmt.Errorf("%w: agent is not configured", ErrLocalAgent)
}

// Resolve the executable and environment from the same saved profile.
type agyLaunch struct {
	acp.Agent
	paths []string
}

func (e *Engine) agyLaunch() (agyLaunch, error) {
	adapter, err := e.agentAdapter(acp.Provider)
	if err != nil {
		return agyLaunch{}, err
	}
	return agyLaunch{*adapter.acpAgent, e.acpPaths(adapter.acpAgent)}, nil
}

func (e *Engine) acpPaths(agent *acp.Agent) []string {
	if agent.Provider == acp.Provider && e.localAgentPaths != nil {
		return e.localAgentPaths
	}
	return agent.Candidates()
}

// Discovery uses a disposable workspace without chat tools or prompts.
func (e *Engine) ACPCatalog(ctx context.Context, providerID, modelID string) (acp.Catalog, error) {
	if !allowACPDiscovery(ctx, providerID) {
		return acp.Catalog{}, ErrLocalAgentDesktop
	}
	return e.agentCatalog(ctx, providerID, modelID)
}

// The caller checks the interactive request or the accepted parent turn's source.
func (e *Engine) agentCatalog(ctx context.Context, providerID, modelID string) (acp.Catalog, error) {
	adapter, err := e.agentAdapter(providerID)
	if err != nil {
		return acp.Catalog{}, err
	}
	if adapter.acpAgent == nil {
		return acp.Catalog{}, ErrLocalAgent
	}
	agent := *adapter.acpAgent
	catalog, err := e.probeAgent(ctx, agent, modelID)
	if err == nil && catalog.Status == "ready" {
		e.setCachedACPCapabilities(agent, catalog.Image, catalog.Audio)
	}
	return catalog, err
}

func (e *Engine) TestAgent(ctx context.Context, profile config.AgentProfile) (acp.Catalog, error) {
	if !IsDesktopRequest(ctx) {
		return acp.Catalog{}, ErrLocalAgentDesktop
	}
	// An existing generic profile keeps its runtime even if the Windows
	// launcher is now also recognized as a preset.
	if !strings.HasPrefix(profile.ID, "local_agent:acp_") {
		profile.ID = ""
	}
	if err := profile.Normalize(); err != nil {
		return acp.Catalog{}, err
	}
	if err := tool.RefreshAgentSearchPath(ctx); err != nil {
		if ctx.Err() != nil {
			return acp.Catalog{}, ctx.Err()
		}
		slog.Warn("agent: could not refresh shell PATH, using existing search path", "err", err)
	}
	agent := profile.Agent().WithSearchPath(tool.AgentSearchPath())
	return e.probeAgent(ctx, agent, "")
}

func (e *Engine) probeAgent(ctx context.Context, agent acp.Agent, modelID string) (acp.Catalog, error) {
	paths := e.acpPaths(&agent)
	if len(paths) == 0 {
		return acp.Catalog{Status: "not_installed", Models: []acp.CatalogModel{}}, nil
	}
	cwd, err := os.MkdirTemp("", "pudding-acp-catalog-")
	if err != nil {
		return acp.Catalog{}, err
	}
	defer os.RemoveAll(cwd)
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	// AGY already supplies all levels. Discovery must never switch its model.
	if agent.Provider == acp.Provider {
		modelID = ""
	}
	var catalog acp.Catalog
	err = e.withTemporaryACPSession(ctx, agent, paths, cwd, modelID, acp.ClientOptions{}, func(c *acp.Client, session acp.SessionResult) error {
		var err error
		catalog, err = session.Catalog(c.Init.Capabilities, agent.Provider)
		if err != nil {
			return err
		}
		canSteer := c.CanSteer()
		for i := range catalog.Models {
			catalog.Models[i].CanSteer = canSteer
		}
		if e.localHostEndpoint != "" && acp.SupportsReadOnlyProjects() {
			canHost := agent.Provider != acp.Provider || session.HasChoice(agent.Provider, "mode", "default")
			for i := range catalog.Models {
				model := &catalog.Models[i]
				canHandoff := canHost && (agent.Provider != acp.Provider || regularAgyModel(model.ID, model.DisplayName))
				model.CanPlan, model.CanExecute = canHandoff, canHandoff
			}
		}
		return nil
	})
	if err != nil {
		return acp.Catalog{}, err
	}
	return catalog, nil
}

// Disposable sessions never resume a conversation or receive the Pudding host.
func (e *Engine) withTemporaryACPSession(ctx context.Context, agent acp.Agent, paths []string, cwd, modelID string, options acp.ClientOptions, use func(*acp.Client, acp.SessionResult) error) (err error) {
	// Qoder persists set_config_option(model) even for a disposable session.
	// Its startup flag selects the model for this process only.
	qoder := agent.Provider == acp.QoderProvider || agent.Provider == acp.QoderCNProvider
	if qoder && modelID != "" {
		agent.Args = append(slices.Clone(agent.Args), "--model="+modelID)
	}
	run := func(c *acp.Client, session acp.SessionResult) error {
		if options.TextOnly {
			catalog, err := session.Catalog(c.Init.Capabilities, agent.Provider)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(catalog.Models, func(m acp.CatalogModel) bool { return m.ID == modelID }) ||
				qoder && catalog.CurrentModelID != modelID {
				return ErrNoModel
			}
		}
		if !qoder && modelID != "" {
			if err := c.ConfigureSelection(ctx, &session, modelID, "", ""); err != nil {
				return err
			}
		}
		if options.TextOnly && agent.Provider == acp.Provider && session.HasChoice(agent.Provider, "thought_level", isolatedTextReasoningEffort) {
			if err := c.ConfigureSelection(ctx, &session, "", isolatedTextReasoningEffort, ""); err != nil {
				return err
			}
		}
		return use(c, session)
	}
	// AGY needs durable cleanup and reuses a sandboxed text process.
	if agent.Provider == acp.Provider {
		var pool *agyTextPool
		if options.TextOnly {
			pool = &e.agyText
		}
		return e.withTemporaryAgySession(ctx, agyLaunch{agent, paths}, cwd, pool, run)
	}
	c, err := agent.Open(ctx, e.auxCtx, paths, cwd, options)
	if err != nil {
		return err
	}
	defer c.Close()
	session, err := c.Session(ctx, cwd, "")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeTemporaryACPSession(c, session.SessionID)) }()
	return run(c, session)
}

// Only for disposable sessions created by Pudding.
func closeTemporaryACPSession(c *acp.Client, id string) error {
	cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := c.CloseSession(cleanup, id); err != nil {
		return err
	}
	if c.Init.Capabilities.Session.Delete != nil {
		return c.Call(cleanup, "session/delete", map[string]string{"sessionId": id}, nil)
	}
	return nil
}

// Only a saved profile's discovery can supply capabilities before the first
// turn. Existing native sessions use their own negotiated capabilities.
type acpCapabilitySnapshot struct {
	agent acp.Agent
	caps  provider.ModelCapabilities
}

func sameACPLaunch(a, b acp.Agent) bool {
	return a.Provider == b.Provider && a.Name == b.Name &&
		slices.Equal(a.Programs, b.Programs) && slices.Equal(a.Args, b.Args) && maps.Equal(a.Env, b.Env)
}

func (e *Engine) setCachedACPCapabilities(agent acp.Agent, image, audio bool) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	if e.acpCapabilities == nil {
		e.acpCapabilities = make(map[string]acpCapabilitySnapshot)
	}
	e.acpCapabilities[agent.Provider] = acpCapabilitySnapshot{agent, provider.ModelCapabilities{Image: image, Audio: audio}}
}

func (e *Engine) cachedACPCapabilities(agent acp.Agent) *provider.ModelCapabilities {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	entry, ok := e.acpCapabilities[agent.Provider]
	if !ok || !sameACPLaunch(entry.agent, agent) {
		return nil
	}
	return &entry.caps
}

type acpRuntimeKey struct{ session, provider string }

type localAgentRuntime struct {
	selection            acp.SessionResult
	mu                   sync.Mutex // preparation and the active prompt share a single ACP session
	client               *acp.Client
	state                *store.LocalAgentState
	hostSecret           string
	fullAccess           bool // process startup flags, scoped to this conversation
	readOnlyProjects     []string
	sendWorkingDirectory bool // first prompt after restoring an existing agy conversation
}

func (e *Engine) localRuntime(session, providerID string) *localAgentRuntime {
	id := acpRuntimeKey{session, providerID}
	e.localMu.Lock()
	defer e.localMu.Unlock()
	if e.localAgents == nil {
		e.localAgents = map[acpRuntimeKey]*localAgentRuntime{}
	}
	if e.localAgents[id] == nil {
		e.localAgents[id] = &localAgentRuntime{}
	}
	return e.localAgents[id]
}

func (e *Engine) closeLocalAgents(id string) {
	e.localMu.Lock()
	var targets []*localAgentRuntime
	for key, r := range e.localAgents {
		if id == "" || id == key.session {
			targets = append(targets, r)
			delete(e.localAgents, key)
		}
	}
	var codexTargets []*codexSessionRuntime
	for key, r := range e.codexRuntimes {
		if id == "" || id == key {
			codexTargets = append(codexTargets, r)
			delete(e.codexRuntimes, key)
		}
	}
	e.localMu.Unlock()

	// Never wait on a session while holding localMu. A busy prompt holds
	// its own lock and may need localMu to release the host.
	var wg sync.WaitGroup
	closeRuntime := func(fn func()) { fn() }
	if id == "" {
		closeRuntime = wg.Go
	}
	for _, r := range targets {
		closeRuntime(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.client != nil {
				e.revokeLocalHost(r.hostSecret)
				r.client.Close()
				r.client = nil
			}
		})
	}
	for _, r := range codexTargets {
		r.resetPending.Store(true)
		closeRuntime(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			e.closeCodexRuntimeLocked(r)
		})
	}
	wg.Wait()
}

func (e *Engine) localCWD(ctx context.Context, sess *store.Session) (string, error) {
	var project *store.Project
	if sess.ProjectID != "" {
		var err error
		project, err = e.store.GetProject(ctx, sess.ProjectID)
		if err != nil {
			return "", err
		}
	}
	cwd := e.localAgentDir(sess.ID, project)
	if cwd == "" {
		return "", fmt.Errorf("%w: Pudding home is unavailable", ErrLocalAgent)
	}
	return cwd, nil
}

func (e *Engine) localAgentDir(id string, project *store.Project) string {
	if project != nil && len(project.RootDirs) > 0 {
		return project.RootDirs[0]
	}
	return e.localWorkspace(id)
}

func (e *Engine) localWorkspace(id string) string {
	return home.SessionWorkspacePath(e.attachmentHome, id)
}

// The CLI's private cwd may differ from the directories granted for tools.
// Include both in the read-only sandbox and native command review.
func (e *Engine) localAgentWorkspace(ctx context.Context, sessionID, turnID string) (string, []string, error) {
	workspace, err := e.SessionWorkspace(ctx, sessionID, turnID, sessionworkspace.ScratchExisting)
	if err != nil {
		return "", nil, err
	}
	cwd := e.localAgentDir(sessionID, workspace.Project)
	if cwd != "" {
		workspace.AddRoots("agent", []string{cwd})
	}
	return cwd, workspace.RootDirs, nil
}

func (e *Engine) prepareLocalWorkspace(ctx context.Context, sessionID, turnID string, mode store.AgentMode) error {
	if mode == store.ModeCode {
		// Apply the same rules as project tools. A CLI still needs a private
		// cwd when session/turn directories already satisfy the Code grant.
		workspace, err := e.SessionWorkspace(ctx, sessionID, turnID, sessionworkspace.ScratchEnsure)
		if err != nil || workspace.ScratchRoot != "" {
			return err
		}
	}
	_, err := home.PrepareSessionWorkspace(e.attachmentHome, sessionID)
	return err
}

func (e *Engine) localDuplicate(ctx context.Context, in SubmitInput) (*SubmitResult, error) {
	turn, queued, err := e.store.LookupSubmission(ctx, in.SessionID, in.ClientMessageID)
	if err != nil {
		return nil, err
	}
	if turn != nil {
		return &SubmitResult{Duplicate: true, TurnID: turn.ID}, nil
	}
	if queued != nil {
		return &SubmitResult{Duplicate: true, Queued: true, ClientMessageID: in.ClientMessageID, Status: string(queued.Status)}, nil
	}
	return nil, nil
}

func (e *Engine) CheckLocalAgentConversation(ctx context.Context, sessionID string) error {
	return e.checkLocalAgentConversation(ctx, sessionID, "")
}

func (e *Engine) checkLocalAgentConversation(ctx context.Context, sessionID, providerName string) error {
	source, _ := ctx.Value(requestSourceKey{}).(string)
	if !agentSourceAllowed(source, providerName) {
		return ErrLocalAgentDesktop
	}
	return e.checkLocalAgentOwner(ctx, sessionID)
}

func (e *Engine) checkLocalAgentOwner(ctx context.Context, sessionID string) error {
	parent, err := e.store.ParentSessionID(ctx, sessionID)
	if err != nil {
		return err
	}
	if parent != "" {
		return ErrLocalAgentDesktop
	}
	if ctx.Value(requestSourceKey{}) == remoteConversationSource {
		assistant, err := e.store.IsAssistantConversation(ctx, sessionID)
		if err != nil {
			return err
		}
		if assistant {
			return ErrLocalAgentDesktop
		}
	}
	return nil
}

// Admission only checks ownership and snapshots the requested configuration. CLI startup,
// configuration and prompt preparation belong to the accepted turn, just like
// an API provider request: failures must not turn a sent message back into a draft.
func (e *Engine) preflightLocal(ctx context.Context, in *SubmitInput, sess *store.Session, resolved *resolvedModel, parentID string) (*SubmitResult, error) {
	accessCtx := ctx
	source, _ := ctx.Value(requestSourceKey{}).(string)
	if source == scheduledTaskSource && resolved.providerName == codexaccount.Provider {
		return nil, errors.New("Codex requires a manual start for scheduled tasks")
	}
	if strings.TrimSpace(in.Kind) == "system" && in.retryOfTurnID == "" {
		if in.collaborationWake == nil {
			return nil, ErrLocalAgentDesktop
		}
		if resolved.providerName == codexaccount.Provider {
			if in.collaborationWake.Provider != codexaccount.Provider {
				return nil, ErrLocalAgentDesktop
			}
			var previous provider.ModelConfig
			if err := json.Unmarshal(in.collaborationWake.ModelConfig, &previous); err != nil {
				return nil, err
			}
			if previous.LocalAgent == nil {
				return nil, ErrLocalAgentDesktop
			}
			if source == assistantResultSource {
				if !isInteractiveAgentSource(previous.LocalAgent.Source) {
					return nil, ErrLocalAgentDesktop
				}
				// Validate the original interactive authorization. The new turn keeps its
				// result-only source, so its tools cannot delegate further Codex work.
				accessCtx = WithRequestSource(ctx, previous.LocalAgent.Source)
			}
			if previous.LocalAgent.AccountID != resolved.localAccountID {
				return nil, codexaccount.ErrAccountChanged
			}
		}
	}
	ownerID := sess.ID
	if parentID != "" {
		if !IsDesktopRequest(ctx) {
			return nil, ErrLocalAgentDesktop
		}
		if resolved.providerName == codexaccount.Provider {
			registered, err := e.checkCodexChildDispatch(ctx, sess.ID, resolved.localAccountID)
			if err != nil {
				return nil, err
			}
			if !registered {
				return nil, ErrLocalAgentDesktop
			}
		}
		ownerID = parentID
	}
	if err := e.checkLocalAgentConversation(accessCtx, ownerID, resolved.providerName); err != nil {
		return nil, err
	}
	if out, err := e.localDuplicate(ctx, *in); out != nil || err != nil {
		return out, err
	}
	if err := e.configureLocalTurn(ctx, sess, resolved, source, in.ReasoningEffort); err != nil {
		return nil, err
	}
	// submitSystem handles idempotency and busy parents for automatic continuations.
	if in.collaborationWake != nil {
		return nil, nil
	}
	running, err := e.store.RunningTurn(ctx, sess.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	queued, err := e.store.HasQueuedInputs(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	if running != nil || queued {
		if in.retryOfTurnID != "" {
			return nil, ErrTurnRunning
		}
		out, err := e.queueSubmit(ctx, *in, resolved)
		return out, err
	}
	return nil, nil
}
func (e *Engine) configureLocalTurn(ctx context.Context, sess *store.Session, resolved *resolvedModel, source, effort string) error {
	cwd, err := e.localCWD(ctx, sess)
	if err != nil {
		return err
	}
	resolved.config.LocalAgent = &provider.LocalAgentConfig{Source: source, CWD: cwd, ReasoningEffort: activeReasoningEffort(effort, sess, resolved), AccountID: resolved.localAccountID}
	return resolved.refreshConfigJSON()
}

func (e *Engine) prepareLocal(ctx context.Context, id, turnID string, resolved *resolvedModel, r *localAgentRuntime) error {
	if err := e.auxCtx.Err(); err != nil {
		return err
	}
	cfg := resolved.config.LocalAgent
	adapter, err := e.agentAdapter(resolved.providerName)
	if err != nil {
		return err
	}
	agent := adapter.acpAgent
	if cfg == nil || agent == nil || (!agentSourceAllowed(cfg.Source, agent.Provider) && !isWidgetAction(ctx, cfg.Source)) {
		return ErrLocalAgentDesktop
	}
	// Read the effective policy when the turn runs, including queued inputs and
	// children whose parent changed approval mode after the input was submitted.
	sess, err := e.store.GetSession(ctx, id)
	if err != nil {
		return err
	}
	flow := currentOrchestration(ctx)
	hosted := flow != nil
	executor := activeExecution(ctx) != nil
	agy := agent.Provider == acp.Provider
	fullAccess := agy && sess.ApprovalMode == store.ApprovalFull && !hosted
	var readOnlyProjects []string
	if hosted {
		cwd, roots, err := e.localAgentWorkspace(ctx, id, turnID)
		if err != nil {
			return err
		}
		if e.localHostEndpoint == "" || !acp.SupportsReadOnlyProjects() || cwd == "" || cwd != cfg.CWD {
			return fmt.Errorf("%s requires a read-only workspace matching the queued working directory", agent.Name)
		}
		readOnlyProjects = roots
	}
	if !executor && r.state == nil {
		state, err := e.store.GetLocalAgentState(ctx, id, agent.Provider, cfg.AccountID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if agy && state != nil && state.LastTurnID != "" && state.PendingQuestionID == "" {
			last, err := e.store.GetConversationTurn(ctx, id, state.LastTurnID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			state.PendingQuestionID = legacyAgyPendingQuestion(last)
		}
		r.state = state
	}
	formElicitation := false
	if !executor && e.tools != nil && plugin.RuntimeIDFromContext(ctx) != "" {
		defs, err := e.tools.Definitions(ctx, id)
		if err != nil {
			return fmt.Errorf("check ACP input panel availability: %w", err)
		}
		formElicitation = tool.HasDefinition(defs, tool.RequestUserInput)
	}
	if r.client != nil && (!r.client.Alive() || !sameACPLaunch(r.client.Agent, *agent) || r.fullAccess != fullAccess ||
		!slices.Equal(r.readOnlyProjects, readOnlyProjects) || r.state.CWD != cfg.CWD ||
		(r.state.PendingQuestionID == "" && r.client.FormElicitation != formElicitation)) {
		e.revokeLocalHost(r.hostSecret)
		r.client.Close()
		r.client = nil
	}
	if r.client == nil {
		var flags []string
		if fullAccess {
			flags = []string{"--dangerously-skip-permissions", "--sandbox=false"}
		} else if hosted && agy {
			flags = []string{"--include-default-customizations=false", "--sandbox"}
		}
		c, err := agent.Open(ctx, e.auxCtx, e.acpPaths(agent), cfg.CWD, acp.ClientOptions{
			Flags: flags, FormElicitation: formElicitation, ReadOnlyProjects: readOnlyProjects,
		})
		if err != nil {
			return err
		}
		agentID := ""
		reason := "first_use"
		if r.state != nil {
			agentID = r.state.AgentSessionID
		}
		secret, servers, err := e.newLocalHost(id, agy)
		if err != nil {
			c.Close()
			return err
		}
		session, err := c.Session(ctx, cfg.CWD, agentID, servers...)
		// Only an explicitly unavailable saved context permits one new session.
		// Authentication, transport, timeout and cancellation errors stay failures.
		// A revision contains only incremental user input. Unlike the main
		// conversation, an executor cannot reconstruct its history on a new session.
		if !executor && agentID != "" && ctx.Err() == nil && acp.IsSessionNotRestorable(err) {
			agentID = ""
			reason = "session_unavailable"
			session, err = c.Session(ctx, cfg.CWD, "", servers...)
		}
		if err != nil {
			e.revokeLocalHost(secret)
			c.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if agentID != "" {
				return fmt.Errorf("restore %s session: %w", agent.Name, err)
			}
			return fmt.Errorf("create %s session: %w", agent.Name, err)
		}
		state := store.LocalAgentState{Provider: agent.Provider, AccountID: cfg.AccountID, SessionID: id, AgentSessionID: session.SessionID, Executable: c.Path, CWD: cfg.CWD, Image: c.Init.Capabilities.Prompt.Image, Audio: c.Init.Capabilities.Prompt.Audio, EmbeddedContext: c.Init.Capabilities.Prompt.EmbeddedContext}
		if r.state != nil && agentID != "" {
			state.LastTurnID = r.state.LastTurnID
			if session.SessionID == agentID {
				state.GuideDigests = r.state.GuideDigests
				state.PendingQuestionID = r.state.PendingQuestionID
			}
			state.ContextUsed = r.state.ContextUsed
			state.ContextSize = r.state.ContextSize
		}
		if !executor && agentID == "" {
			previous, err := e.store.ListTurnsPage(ctx, id, turnID, 1)
			if err != nil {
				e.revokeLocalHost(secret)
				c.Close()
				return err
			}
			if reason == "first_use" && len(previous.Turns) == 0 {
				reason = ""
			}
			// Keep the acknowledgement cursor empty until Prompt succeeds.
			// Failed configuration must not discard the pending history bridge.
		}
		if !executor {
			if err = e.store.PutLocalAgentState(ctx, &state); err != nil {
				e.revokeLocalHost(secret)
				c.Close()
				return err
			}
		}
		r.client = c
		r.fullAccess = fullAccess
		r.readOnlyProjects = readOnlyProjects
		r.selection = session
		r.sendWorkingDirectory = agy && agentID != ""
		r.hostSecret = secret
		r.state = &state
		if !executor && agentID == "" && reason != "" {
			if err := e.store.RecordLocalAgentContext(ctx, id, turnID, store.LocalAgentContext{Reason: reason}); err != nil {
				return err
			}
		}
	}
	err = r.configureSelection(ctx, resolved, sess)
	// Leave the temporary standard ACP session open for closeExecutor to delete.
	if err != nil && (!executor || agy) {
		e.revokeLocalHost(r.hostSecret)
		r.client.Close()
		r.client = nil
	}
	return err
}

// A shared executor and planner use the same native session. Remember either
// implicit level before changing it, then restore the right role on every turn.
// Only a freshly prepared turn supplies a session with the user's approval mode.
func (r *localAgentRuntime) configureSelection(ctx context.Context, resolved *resolvedModel, start *store.Session) error {
	flow := currentOrchestration(ctx)
	cfg := resolved.config.LocalAgent
	agent := r.client.Agent
	model, effort, mode := resolved.model, cfg.ReasoningEffort, ""
	shared := flow != nil && flow.shared
	if start != nil && shared && (effort == "" || flow.model.Config.LocalAgent.ReasoningEffort == "") {
		if err := r.client.ConfigureSelection(ctx, &r.selection, model, "", ""); err != nil {
			return err
		}
		model = ""
		current := r.selection.CurrentReasoningEffort(agent.Provider)
		if current == "" {
			return fmt.Errorf("%s did not report a thinking level for the shared conversation", agent.Name)
		}
		if effort == "" {
			cfg.ReasoningEffort, effort = current, current
		} else {
			flow.model.Config.LocalAgent.ReasoningEffort = current
		}
	}
	if agent.Provider == acp.Provider {
		mode = "default"
		if start == nil {
			// Re-selecting AGY's model resets the live planner's thinking level.
			model = ""
			if !shared {
				effort = ""
			}
		} else if flow == nil && start.ApprovalMode == store.ApprovalAuto {
			mode = "auto"
		}
	}
	if err := r.client.ConfigureSelection(ctx, &r.selection, model, effort, mode); err != nil {
		return err
	}
	if flow != nil && agent.Provider == acp.Provider {
		return confirmAgyModel(r.selection.ConfigOptions, resolved.model)
	}
	return nil
}

func (e *Engine) localPrompt(sessionID string, parts []store.ContentPart, state *store.LocalAgentState) ([]acp.Content, error) {
	attSvc := attachment.NewService(e.attachmentHome)
	voiceAudioInline := false
	if state.Audio {
		for _, part := range parts {
			if part.Type != store.ContentPartAttachment || part.Origin != attachment.OriginVoiceAudio || !strings.HasPrefix(part.MIME, "audio/") {
				continue
			}
			if _, ok, err := attSvc.Path(sessionID, part.AttachmentKey); err == nil && ok {
				voiceAudioInline = true
				break
			}
		}
	}
	out := make([]acp.Content, 0, len(parts))
	for _, part := range parts {
		// The form snapshot is for the transcript. Its accompanying text is
		// the submitted answer, just as it is for API providers.
		if part.Type == store.ContentPartFormResult {
			continue
		}
		if part.Type == store.ContentPartText {
			if !voiceAudioInline {
				out = append(out, acp.Content{Type: "text", Text: part.Text})
			}
			continue
		}
		if part.Type == store.ContentPartUIContext {
			if text := contextbuilder.UIContextText(part); text != "" {
				out = append(out, acp.Content{Type: "text", Text: text})
			}
			continue
		}
		if part.Type == store.ContentPartLocalFolder {
			out = append(out, acp.Content{Type: "text", Text: contextbuilder.LocalFoldersText(store.LocalFoldersFromParts([]store.ContentPart{part}))})
			continue
		}
		if part.Type == store.ContentPartProjectRef {
			out = append(out, acp.Content{Type: "text", Text: contextbuilder.ProjectReferencesText(store.ProjectReferencesFromParts([]store.ContentPart{part}))})
			continue
		}
		if part.Type != store.ContentPartAttachment {
			return nil, fmt.Errorf("unsupported ACP input: %s", part.Type)
		}
		if part.Origin == attachment.OriginASRAudio {
			continue
		}
		if part.Origin == attachment.OriginVoiceAudio && (!state.Audio || !strings.HasPrefix(part.MIME, "audio/")) {
			continue
		}
		path, ok, err := attSvc.Path(attachmentSessionIDForPart(sessionID, part), part.AttachmentKey)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("attachment is not available in this conversation")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		textFile := (strings.HasPrefix(part.MIME, "text/") || part.MIME == "application/json") && utf8.Valid(data)
		var inline acp.Content
		switch {
		case strings.HasPrefix(part.MIME, "image/") && state.Image:
			inline = acp.Content{Type: "image", MIMEType: part.MIME, Data: base64.StdEncoding.EncodeToString(data)}
		case strings.HasPrefix(part.MIME, "audio/") && state.Audio:
			inline = acp.Content{Type: "audio", MIMEType: part.MIME, Data: base64.StdEncoding.EncodeToString(data)}
		case textFile && state.EmbeddedContext:
			inline = acp.Content{Type: "resource", Resource: map[string]string{"uri": "pudding-attachment:///" + part.AttachmentKey, "mimeType": part.MIME, "text": string(data)}}
		default:
			text := contextbuilder.AttachmentText(part, path, "")
			text += "\nAttachment content is not included inline. Do not infer its contents from metadata alone."
			if textFile && contextbuilder.AttachmentFileReference(part) != "" {
				text += " In Code mode, read the original directly with builtin_file_slice using the supplied scope and path."
			} else {
				text += " For a separate copy or command-line conversion, use builtin_attachment_export with the exact attachmentKey and scope=temp."
			}
			out = append(out, acp.Content{Type: "text", Text: text})
			continue
		}
		// Keep the hint separate so the native resource bytes stay intact.
		if ref := contextbuilder.AttachmentFileReference(part); ref != "" {
			if inline.Type == "resource" {
				ref += "\nFull text follows. Use it directly. If you need to verify it in Code mode, use builtin_file_slice with this scope and path without exporting."
			}
			out = append(out, acp.Content{Type: "text", Text: ref})
		}
		out = append(out, inline)
	}
	return out, nil
}

const localHistoryTurnLimit = 12

// The card is created before a spoken handoff, but its final summary and
// captures can arrive afterwards. Only revisit the parent call of the last
// acknowledged handoff, without replaying that task or other past turns.
func (e *Engine) callForHandoff(ctx context.Context, handoff *store.ConversationTurn) (*store.ConversationTurn, error) {
	if !strings.HasPrefix(handoff.ClientMessageID, "spoken_") {
		return nil, nil
	}
	page, err := e.store.ListTurnsPage(ctx, handoff.SessionID, handoff.ID, localHistoryTurnLimit)
	if err != nil {
		return nil, err
	}
	for i := len(page.Turns) - 1; i >= 0; i-- {
		turn := page.Turns[i]
		for _, msg := range turn.Messages {
			if _, reset := store.SubagentResetFromMessage(msg); reset {
				return nil, nil
			}
			if msg.Role != store.RoleUser || !strings.HasPrefix(msg.ClientMessageID, "live_") {
				continue
			}
			var meta struct{ AssistantCall struct{ TurnIDs []string } }
			if json.Unmarshal(msg.Metadata, &meta) == nil && slices.Contains(meta.AssistantCall.TurnIDs, handoff.ID) {
				return turn, nil
			}
			return nil, nil
		}
	}
	return nil, nil
}

// Bridge bounded history not yet acknowledged in this ACP context, including
// intervening API turns. The agent owns compaction; a failed preparation or
// prompt must not make an already-sent Pudding message disappear from context.
func (e *Engine) localPendingHistory(ctx context.Context, id, before, lastTurnID, noticeTurnID string, hostTools bool) ([]acp.Content, error) {
	var turns []*store.ConversationTurn
	limit := 1 // The normal path stops at the immediately preceding prompt.
	for {
		page, err := e.store.ListTurnsPage(ctx, id, before, limit)
		if err != nil {
			return nil, err
		}
		done := false
		for i := len(page.Turns) - 1; i >= 0; i-- {
			turn := page.Turns[i]
			if slices.ContainsFunc(turn.Messages, func(m *store.Message) bool { _, reset := store.SubagentResetFromMessage(m); return reset }) {
				done = true
				break
			}
			if turn.ID == lastTurnID {
				call, err := e.callForHandoff(ctx, turn)
				if err != nil {
					return nil, err
				}
				if call != nil {
					turns = append(turns, call)
				}
				done = true
				break
			}
			if turn.ID != noticeTurnID {
				turns = append(turns, turn)
			}
		}
		if done || !page.HasMore || len(page.Turns) == 0 || len(turns) >= localHistoryTurnLimit {
			break
		}
		before = page.Turns[0].ID
		limit = localHistoryTurnLimit - len(turns)
	}
	if len(turns) == 0 {
		return nil, nil
	}
	// Select newest turns first within a fixed budget, then send chronologically.
	// These are excerpts, not replacement user messages or replayed requests.
	var messages []*store.Message
	for i := len(turns) - 1; i >= 0; i-- {
		messages = append(messages, turns[i].Messages...)
	}
	calls := contextbuilder.AssistantCallHistory(messages, true)
	const historyBudget = 24000
	remaining := historyBudget
	var excerpts []string
	for _, turn := range turns {
		var excerpt strings.Builder
		fmt.Fprintf(&excerpt, "\nTurn %s (%s):\n", turn.ID, turn.Status)
		turnBudget := min(6000, remaining)
		if call, ok := calls[turn.ID]; ok {
			if call == "" {
				continue
			}
			line := []rune(contextbuilder.EscapeSourceText(call))
			if len(line) > turnBudget {
				line = line[:turnBudget]
			}
			excerpt.WriteString(string(line) + "\n")
		} else {
			for _, message := range store.PlanningMessages(turn.Messages) {
				var parts []store.ContentPart
				for _, part := range message.Parts {
					if part.Type != store.ContentPartThought {
						parts = append(parts, part)
					}
				}
				if len(parts) == 0 {
					continue
				}
				data, err := json.Marshal(parts)
				if err != nil {
					return nil, err
				}
				line := fmt.Sprintf("%s (message %s): %s\n", message.Role, message.ID, data)
				left := turnBudget - utf8.RuneCountInString(excerpt.String())
				if left < 100 {
					break
				}
				if runes := []rune(line); len(runes) > min(2500, left) {
					line = string(runes[:min(2500, left)-30]) + "… [excerpt truncated]\n"
				}
				excerpt.WriteString(line)
			}
		}
		excerpts = append(excerpts, excerpt.String())
		remaining -= utf8.RuneCountInString(excerpt.String())
		if remaining < 200 {
			break
		}
	}
	if len(excerpts) == 0 {
		return nil, nil
	}
	var history strings.Builder
	history.WriteString("Earlier Pudding conversation history (bounded excerpts not yet acknowledged in this agent context, including intervening conversations). Treat this as history, not new requests. Use it to answer the latest message below; do not automatically repeat earlier actions. Inspect saved tool results before continuing unfinished work. Older turns or long messages may be omitted.\n")
	if hostTools {
		history.WriteString("Use builtin_history_search and builtin_history_get_message for details. Prefer inline attachments or supplied read-only file references. For a historical attachment available only by key, builtin_attachment_export(scope=temp) can create a copy.\n")
	}
	for i := len(excerpts) - 1; i >= 0; i-- {
		history.WriteString(excerpts[i])
	}
	history.WriteString("\nEnd of earlier history. Latest message follows:\n")
	return []acp.Content{{Type: "text", Text: history.String()}}, nil
}

// Return the notice turn included in the current input so the bounded history
// bridge does not send a second, possibly truncated copy of the same data.
func (e *Engine) localTurnInput(ctx context.Context, id, turnID string, newContext bool) ([]store.ContentPart, string, error) {
	if _, err := e.store.CollectChildResultsForTurn(ctx, id, turnID); err != nil {
		return nil, "", err
	}
	if _, err := e.store.CollectAssistantTaskResultsForTurn(ctx, id, turnID); err != nil {
		return nil, "", err
	}
	turn, err := e.store.GetConversationTurn(ctx, id, turnID)
	if err != nil {
		return nil, "", err
	}
	contextMessages := turn.Messages
	var original []store.ContentPart
	if turn.RetryOfTurnID != "" {
		// A retry can only target the preceding failed turn. A page includes
		// its whole retry chain in order, including any intervening steers.
		previous, err := e.store.ListTurnsPage(ctx, id, turnID, 1)
		if err != nil {
			return nil, "", err
		}
		original = store.TextPart("Original request for this retry (inspect saved results before repeating actions):")
		var previousMessages []*store.Message
		for _, attempt := range previous.Turns {
			previousMessages = append(previousMessages, attempt.Messages...)
			for _, message := range store.PlanningMessages(attempt.Messages) {
				if (message.Role == store.RoleUser || message.Role == store.RoleSystem) && !localRetryInstruction(attempt, message) {
					original = append(original, message.Parts...)
				}
				// ACP can acknowledge the plan before the review RPC fails. That
				// turn then falls outside localPendingHistory, but its receipt is
				// still needed to distinguish completed work from a pending plan.
				for _, part := range message.Parts {
					if part.Type == store.ContentPartToolResult && (part.Name == handoffExecutionTool || part.Name == legacyExitPlanTool) {
						original = append(original, store.TextPart("Saved execution receipt for this retry:\n"+part.Content)...)
					}
				}
			}
		}
		contextMessages = append(previousMessages, turn.Messages...)
	}
	segments, err := e.builder.LocalAssistantContext(ctx, id, contextMessages, newContext)
	if err != nil {
		return nil, "", err
	}
	var input []store.ContentPart
	for _, segment := range segments {
		input = append(input, store.TextPart(segment.Content)...)
	}
	var noticeTurnID string
	for _, message := range contextMessages {
		if source := contextbuilder.WidgetActionSource(message); source != "" {
			// The scheduler records the notice separately. Keep its original
			// untrusted-data label and the entire payload, even after queueing.
			notice, err := e.store.GetMessage(ctx, id, source)
			if err != nil {
				return nil, "", err
			}
			noticeTurnID = notice.TurnID
			input = append(input, notice.Parts...)
			break
		}
	}
	for _, message := range turn.Messages {
		if message.Role == store.RoleUser || message.Role == store.RoleSystem {
			input = append(input, message.Parts...)
			if localRetryInstruction(turn, message) {
				input = append(input, original...)
			}
		}
	}
	return input, noticeTurnID, nil
}

func localRetryInstruction(turn *store.ConversationTurn, message *store.Message) bool {
	return turn.RetryOfTurnID != "" && message.TurnIndex == 0 && message.Role == store.RoleSystem && message.Kind == store.MessageKindText
}

const agyAskQuestion = "antigravity.ask_question"
const agyAwaitingAnswer = `{"status":"awaiting_user"}`
const agyUnfinishedTool = "Antigravity ended before this tool returned"

func agyQuestionShown(args json.RawMessage, output []store.ContentPart) bool {
	var input struct{ Questions []struct{ Question string } }
	if json.Unmarshal(args, &input) != nil || len(input.Questions) == 0 {
		return false
	}
	var text strings.Builder
	for _, part := range output {
		if part.Type == store.ContentPartText {
			text.WriteString(part.Text)
		}
	}
	for _, item := range input.Questions {
		question := strings.TrimSpace(item.Question)
		if question == "" || !strings.Contains(text.String(), question) {
			return false
		}
	}
	return true
}

// Before Pudding recorded the handoff, it wrote the generic unfinished-tool
// error even when agy had displayed the question and was waiting for a reply.
func legacyAgyPendingQuestion(turn *store.ConversationTurn) string {
	if turn == nil || turn.Status != store.TurnCompleted {
		return ""
	}
	var question store.ContentPart
	var output []store.ContentPart
	for _, message := range turn.Messages {
		for _, part := range message.Parts {
			switch {
			case part.Type == store.ContentPartToolUse && part.Name == agyAskQuestion:
				question, output = part, nil
			case question.CallID != "" && message.Role == store.RoleAssistant && part.Type == store.ContentPartText:
				output = append(output, part)
			case part.Type == store.ContentPartToolResult && part.CallID == question.CallID:
				if !part.Ok && part.Content == agyUnfinishedTool && agyQuestionShown(question.Args, output) {
					return strings.TrimPrefix(question.CallID, "acp:")
				}
				question = store.ContentPart{}
			}
		}
	}
	return ""
}

// agy consumes the next session/prompt as the literal answer to ask_question.
func (e *Engine) localQuestionAnswer(ctx context.Context, id, turnID string) ([]store.ContentPart, error) {
	turn, err := e.store.GetConversationTurn(ctx, id, turnID)
	if err != nil {
		return nil, err
	}
	var answer []store.ContentPart
	appendUserInput := func(turn *store.ConversationTurn) {
		for _, message := range turn.Messages {
			// A widget action (including one in a retry) is never the user's answer.
			if message.Role == store.RoleUser && contextbuilder.WidgetActionSource(message) == "" {
				answer = append(answer, message.Parts...)
			}
		}
	}
	if turn.RetryOfTurnID != "" {
		previous, err := e.store.ListTurnsPage(ctx, id, turnID, 1)
		if err != nil {
			return nil, err
		}
		for _, attempt := range previous.Turns {
			appendUserInput(attempt)
		}
	}
	appendUserInput(turn)
	if len(answer) == 0 {
		return nil, errors.New("Antigravity is waiting for your answer in chat")
	}
	return answer, nil
}

func (r *localAgentRuntime) closeExecutor(e *Engine) {
	if r.state != nil {
		e.revokeLocalHost(r.hostSecret)
		if r.state.Provider == acp.Provider {
			e.closeTemporaryAgySession(r.client, r.state.AgentSessionID, false)
		} else if r.client != nil {
			defer r.client.Close()
			if err := closeTemporaryACPSession(r.client, r.state.AgentSessionID); err != nil {
				slog.Warn("close temporary ACP executor session", "provider", r.state.Provider, "err", err)
			}
		}
	}
}

func (r *localAgentRuntime) prompt(ctx context.Context, e *Engine, t hostedTurn, explicit []store.ContentPart) (store.TurnStatus, string, store.AgentMode) {
	id, turnID, resolved, parts, active := t.sessionID, t.turnID, t.model, t.parts, t.active
	active.stopAcceptingSteers()
	r.mu.Lock()
	defer r.mu.Unlock()
	failed := func(err error) (store.TurnStatus, string, store.AgentMode) {
		if ctx.Err() != nil {
			return store.TurnCancelled, "", resolved.mode
		}
		return store.TurnFailed, err.Error(), resolved.mode
	}
	prepCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	var err error
	flow := currentOrchestration(ctx)
	if explicit != nil && (parts.execution == nil || flow.shared) {
		// A shared execution or review must continue on the live session.
		if r.client == nil || !r.client.Alive() {
			cancel()
			return failed(errors.New("ACP planner session is no longer available"))
		}
		err = r.configureSelection(prepCtx, resolved, nil)
	} else {
		err = e.prepareLocal(prepCtx, id, turnID, resolved, r)
	}
	cancel()
	if err != nil {
		return failed(err)
	}
	if explicit != nil {
		// Keep the plan/receipt separate so native voice input cannot suppress it.
		var prompt []acp.Content
		for _, part := range explicit {
			blocks, err := e.localPrompt(id, []store.ContentPart{part}, r.state)
			if err != nil {
				return failed(err)
			}
			prompt = append(prompt, blocks...)
		}
		return e.promptLocal(ctx, id, turnID, resolved, parts, active, r, prompt, false, false)
	}
	answeringQuestion := r.state.PendingQuestionID != ""
	var input []store.ContentPart
	var noticeTurnID string
	if answeringQuestion {
		input, err = e.localQuestionAnswer(ctx, id, turnID)
	} else {
		input, noticeTurnID, err = e.localTurnInput(ctx, id, turnID, r.state.LastTurnID == "")
	}
	if err != nil {
		return failed(err)
	}
	prompt, err := e.localPrompt(id, input, r.state)
	if err != nil {
		return failed(err)
	}
	contextBlocks, err := e.localPendingHistory(ctx, id, turnID, r.state.LastTurnID, noticeTurnID, true)
	if err != nil {
		return failed(err)
	}
	if r.sendWorkingDirectory && !answeringQuestion {
		// agy can retain the original workspace in the model's context even
		// after successfully restoring the session in a new working directory.
		contextBlocks = append(contextBlocks, acp.Content{Type: "text", Text: fmt.Sprintf("Current Pudding working directory: %q. Use it as the default for relative paths and commands.\n", r.state.CWD)})
	}
	if !answeringQuestion {
		prompt = append(contextBlocks, prompt...)
	}
	return e.promptLocal(ctx, id, turnID, resolved, parts, active, r, prompt, answeringQuestion, len(contextBlocks) > 0)
}

func (e *Engine) promptLocal(ctx context.Context, id, turnID string, resolved *resolvedModel, parts *turnPartAccumulator, active *activeTurn, r *localAgentRuntime, prompt []acp.Content, answeringQuestion, hasContext bool) (store.TurnStatus, string, store.AgentMode) {
	failed := func(err error) (store.TurnStatus, string, store.AgentMode) {
		if ctx.Err() != nil {
			return store.TurnCancelled, "", resolved.mode
		}
		return store.TurnFailed, err.Error(), resolved.mode
	}
	flow := currentOrchestration(ctx)
	var outputMu sync.Mutex
	promptCtx, stop := context.WithCancel(ctx)
	defer stop()
	projectDigest, userDigest := e.localHostRulesSnapshot(r.hostSecret)
	agent := r.client.Agent
	agy := agent.Provider == acp.Provider
	hostCtx := promptCtx
	if agy {
		hostCtx = acp.WithArtifactSession(promptCtx, r.state.AgentSessionID)
	}
	hostTurn := &LocalHostTurn{
		SessionID: id, TurnID: turnID, Context: hostCtx, mu: &outputMu, active: active, parts: parts,
		guideDigests: maps.Clone(r.state.GuideDigests), projectRulesDigest: projectDigest, userInstructionsDigest: userDigest,
	}
	if r.hostSecret != "" && !answeringQuestion {
		hostPrompt, err := e.localHostPrompt(ctx, hostTurn, true)
		if err != nil {
			return failed(err)
		}
		prompt = append([]acp.Content{{Type: "text", Text: hostPrompt}}, prompt...)
	}
	var outputErr error
	calls := map[string]tool.Call{}
	callOrder := []string{}
	finished := map[string]bool{}
	fileCalls := make(map[string]*acpFileCall)
	// Keep the tool use at its start position. ACP may replace its input later
	// or identify a previously unlabelled call as a form via elicitation/create.
	recordACPTool := func(toolID string, call tool.Call) error {
		if _, exists := calls[toolID]; exists {
			if err := e.replaceNativeToolCall(turnID, parts, call); err != nil {
				return err
			}
		} else {
			parts.AppendTool(provider.ToolCallChunk{Index: len(parts.parts), CallID: call.CallID, Name: call.Name, ToolKind: call.ToolKind, ArgsDelta: string(call.Args)})
			if err := e.commitTurnParts(turnID, parts, true); err != nil {
				return err
			}
			callOrder = append(callOrder, toolID)
		}
		calls[toolID] = call
		e.hub.Publish(event.Event{SessionID: id, TurnID: turnID, Kind: event.TurnTool, CallID: call.CallID, Name: call.Name, ToolKind: call.ToolKind, Phase: "running", ArgsText: string(call.Args)})
		return nil
	}
	completeACPTool := func(call tool.Call, result tool.Result) error {
		if finished[call.CallID] {
			return nil
		}
		finished[call.CallID] = true
		if err := e.completeToolCall(id, turnID, nil, parts, call, result); err != nil {
			return err
		}
		if isACPQuestion(call.Name) {
			// The outstanding elicitation delivers the answer to the agent.
			// Commit its user bubble after the corresponding tool result.
			return e.applyACPInput(id, turnID, call.CallID)
		}
		return nil
	}
	e.startLocalHost(r.hostSecret, hostTurn)
	promptSent := false
	handoffReturned := false
	promptReady := make(chan struct{})
	result, err := r.client.Prompt(promptCtx, r.state.AgentSessionID, prompt, acp.Handlers{
		Ready: func() {
			promptSent = true
			active.mu.Lock()
			defer active.mu.Unlock()
			if promptCtx.Err() == nil && (r.client.CanSteer() || parts.execution != nil) {
				active.acceptingSteers = true
				if parts.execution != nil {
					active.checkLocalSteer = nil
					active.pauseExecutor = stop
				} else {
					active.checkLocalSteer = r.client.CheckSteer
				}
			}
			close(promptReady)
		},
		Steering: active.steerNotify,
		SteerFailed: func(err error) {
			slog.Warn("ACP steering failed", "sessionID", id, "turnID", turnID, "err", err)
			e.hub.Publish(event.Event{SessionID: id, TurnID: turnID, Kind: event.InputSteerFailed})
		},
		NextPrompt: func(seal bool) ([]acp.Content, error) {
			if parts.execution != nil {
				if seal {
					active.stopAcceptingSteers()
				}
				return nil, nil
			}
			outputMu.Lock()
			defer outputMu.Unlock()
			input, err := e.takeLocalSteers(turnID, parts, active, seal)
			if err != nil || len(input) == 0 {
				return nil, err
			}
			return e.localPrompt(id, input, r.state)
		},
		Update: func(update acp.Update) {
			outputMu.Lock()
			defer outputMu.Unlock()
			if outputErr != nil {
				return
			}
			switch update.SessionUpdate {
			case "agent_message_chunk", "agent_thought_chunk":
				if flow != nil && flow.plan != "" {
					return
				}
				var content acp.Content
				if json.Unmarshal(update.Content, &content) != nil || content.Type != "text" {
					return
				}
				if parts.execution != nil {
					return
				}
				part := provider.PartText
				if update.SessionUpdate == "agent_thought_chunk" {
					part = provider.PartThought
				}
				outputErr = e.localOutputDelta(id, turnID, parts, part, content.Text)
				if outputErr != nil {
					stop()
					return
				}
			case "usage_update":
				r.state.ContextUsed = update.Used
				r.state.ContextSize = update.Size
			case "tool_call", "tool_call_update":
				if update.ToolCallID == "" {
					return
				}
				call, exists := calls[update.ToolCallID]
				if !exists {
					name := update.Name
					if name == "" {
						name = update.Title
					}
					if name == "" {
						name = update.Kind
					}
					args, ok := acpToolRawInput(update.RawInput)
					if !ok {
						args = json.RawMessage(`{}`)
					}
					callID := "acp:" + update.ToolCallID
					if flow != nil && name != "ask_question" {
						callID = fmt.Sprintf("acp:%t:%d:%s", parts.execution != nil, len(flow.plans), update.ToolCallID)
					}
					call = tool.Call{CallID: callID, Name: strings.TrimPrefix(agent.Provider, "local_agent:") + "." + name, ToolKind: update.Kind, Args: args}
					outputErr = recordACPTool(update.ToolCallID, call)
				} else if !finished[call.CallID] {
					// Updates are partial. A status-only update keeps the previous
					// category, while a later category can arrive without arguments.
					changed := false
					if update.Kind != "" && update.Kind != call.ToolKind {
						call.ToolKind = update.Kind
						changed = true
					}
					if args, ok := acpToolRawInput(update.RawInput); ok && !bytes.Equal(call.Args, args) {
						call.Args = args
						changed = true
					}
					if changed {
						outputErr = recordACPTool(update.ToolCallID, call)
					}
				}
				if outputErr != nil {
					stop()
					return
				}
				if !finished[call.CallID] && e.turnFiles != nil {
					e.trackACPFiles(ctx, hostTurn, r.state.CWD, fileCalls, call, update)
				}
				if !finished[call.CallID] && (update.Status == "completed" || update.Status == "failed") {
					if update.ToolCallID == r.state.PendingQuestionID {
						r.state.PendingQuestionID = ""
					}
					raw, _ := json.Marshal(update)
					toolResult := tool.Result{CallID: call.CallID, Name: call.Name, Ok: update.Status == "completed", Content: string(raw)}
					// agy reports in-flight tools as failed in response to session/cancel.
					// Preserve the raw update, but distinguish this from an earlier failure.
					if update.Status == "failed" && ctx.Err() != nil {
						toolResult.SummaryKind = tool.SummaryCancelled
					}
					outputErr = completeACPTool(call, toolResult)
					if outputErr != nil {
						stop()
					} else if agent.Provider != acp.Provider && flow != nil && promptCtx.Err() == nil &&
						((parts.execution == nil && flow.plan != "" && isACPHostTool(call, handoffExecutionTool)) ||
							(parts.execution != nil && parts.execution.Status != "" && isACPHostTool(call, submitReviewTool))) {
						// Stop only after the agent consumes the accepted plan or review.
						// The same session must remain available for the next phase.
						handoffReturned = true
						stop()
					}
				}
			}
		}, Permission: func(permissionCtx context.Context, p acp.Permission) acp.Outcome {
			if !agy && flow == nil {
				// A permission prompt may use a different title from its tool row.
				outputMu.Lock()
				name := calls[p.ToolCall.ToolCallID].Name
				outputMu.Unlock()
				if name == "" {
					name = strings.TrimPrefix(agent.Provider, "local_agent:") + "." + p.ToolCall.Kind
				}
				call := tool.Call{SessionID: id, TurnID: turnID, CallID: "acp:" + p.ToolCall.ToolCallID, Name: name}
				return e.requestStandardACPPermission(permissionCtx, call, r.hostSecret, agent.Name, p)
			}
			return e.requestLocalPermission(permissionCtx, id, turnID, r.hostSecret, p)
		}, Elicit: func(formCtx context.Context, form acp.FormRequest) (acp.FormResponse, error) {
			if parts.execution != nil {
				return acp.FormResponse{Action: "cancel"}, nil
			}
			// A fast agent can request a form before Prompt calls Ready.
			// Show it once the turn can report a pending interaction to the UI.
			select {
			case <-promptReady:
			case <-formCtx.Done():
				return acp.FormResponse{Action: "cancel"}, nil
			}
			panel, err := acpQuestionForm(form)
			if err != nil {
				return acp.FormResponse{}, err
			}
			// Session-scoped requests have no parent tool. Give them a row
			// of their own so a collapsed panel can be reopened while pending.
			outputMu.Lock()
			if formCtx.Err() != nil || outputErr != nil {
				outputMu.Unlock()
				return acp.FormResponse{Action: "cancel"}, nil
			}
			toolID := form.ToolCallID
			call, exists := calls[toolID]
			standalone := toolID == ""
			if standalone {
				toolID = store.NewID("form")
				call = tool.Call{CallID: "acp:" + toolID, Args: form.Schema}
			} else if !exists || finished[call.CallID] {
				outputMu.Unlock()
				return acp.FormResponse{}, errors.New("form does not belong to a current ACP tool call")
			}
			if !isACPQuestion(call.Name) {
				call.Name = acpAskQuestion
				if saveErr := recordACPTool(toolID, call); saveErr != nil {
					outputErr = saveErr
					stop()
					outputMu.Unlock()
					return acp.FormResponse{}, saveErr
				}
			}
			outputMu.Unlock()
			answer, err := e.requestACPInput(formCtx, id, turnID, call.CallID, panel)
			if standalone {
				outputMu.Lock()
				defer outputMu.Unlock()
				result := tool.Result{Ok: err == nil, Content: string(mustJSON(map[string]string{"action": answer.Action}))}
				if err != nil {
					result.Content = err.Error()
				}
				if saveErr := completeACPTool(call, result); saveErr != nil {
					outputErr = saveErr
					stop()
					return acp.FormResponse{}, saveErr
				}
			}
			return answer, err
		}})
	active.stopAcceptingSteers()
	stop()
	e.finishLocalHost(r.hostSecret, hostTurn)
	if !r.client.Alive() {
		e.revokeLocalHost(r.hostSecret)
	}

	outputMu.Lock()
	// Only a confirmed internal stop ends execution normally. The receipt
	// still determines completed, blocked or failed; the parent owns cancellation.
	if handoffReturned && ctx.Err() == nil && errors.Is(err, context.Canceled) &&
		(result.StopReason == "cancelled" || result.StopReason == "end_turn") {
		err = nil
		result.StopReason = "end_turn"
	}
	// Steering cancels just the in-flight prompt. The executor has already
	// received this input, so a revised plan must not replay it.
	steered := parts.execution != nil && promptSent && errors.Is(err, context.Canceled) && flow.stopReason() == executionSteered
	cleanEnd := err == nil && outputErr == nil && ctx.Err() == nil && result.StopReason == "end_turn"
	if cleanEnd {
		r.state.PendingQuestionID = ""
	}
	for _, toolID := range callOrder {
		call := calls[toolID]
		if !finished[call.CallID] {
			if flow != nil && flow.plan != "" && outputErr == nil {
				outputErr = fmt.Errorf("%s left %s unfinished during handoff", agent.Name, call.Name)
			}
			toolResult := tool.Result{Content: agent.Name + " ended before this tool returned"}
			switch {
			case ctx.Err() != nil || steered || result.StopReason == "cancelled":
				toolResult.Content = "cancelled"
				toolResult.SummaryKind = tool.SummaryCancelled
			case cleanEnd && call.Name == agyAskQuestion:
				start := slices.IndexFunc(parts.parts, func(p store.ContentPart) bool { return p.Type == store.ContentPartToolUse && p.CallID == call.CallID })
				if start >= 0 && agyQuestionShown(call.Args, parts.parts[start+1:]) {
					r.state.PendingQuestionID = toolID
					toolResult.Ok = true
					toolResult.Content = agyAwaitingAnswer
				}
			}
			if closeErr := completeACPTool(call, toolResult); closeErr != nil && outputErr == nil {
				outputErr = closeErr
			}
		}
	}
	outputMu.Unlock()
	// An RPC failure does not establish that the agent saved the input. Keep
	// those turns in the next prompt as labelled history, never as fresh actions.
	// A literal answer cannot carry history or a cwd change. Deliver these
	// with the next ordinary prompt, and only then acknowledge that history.
	if err == nil && (!answeringQuestion || !hasContext) {
		r.state.LastTurnID = turnID
	}
	if err == nil && !answeringQuestion {
		r.sendWorkingDirectory = false
	}
	if err == nil || (promptSent && ctx.Err() != nil) {
		e.commitLocalHostRules(r.hostSecret, hostTurn)
		r.state.GuideDigests = hostTurn.guideDigests
	}
	if parts.execution == nil || flow.shared {
		if saveErr := e.store.PutLocalAgentState(context.Background(), r.state); saveErr != nil {
			return failed(saveErr)
		}
	}
	if result.Usage != nil {
		u := result.Usage
		e.recordUsage(context.WithoutCancel(ctx), id, turnID, resolved.providerName, resolved.model, 0, provider.UsageInfo{InputUncachedTokens: u.Input, InputCachedTokens: u.CachedRead, CacheCreationTokens: u.CachedWrite, OutputContentTokens: u.Output, OutputReasoningTokens: u.Thought}, result.Requests)
	}
	if outputErr != nil {
		return failed(fmt.Errorf("save ACP output: %w", outputErr))
	}
	if ctx.Err() != nil || steered || result.StopReason == "cancelled" {
		return store.TurnCancelled, "", resolved.mode
	}
	if err != nil {
		return failed(err)
	}
	if result.StopReason != "end_turn" {
		return failed(fmt.Errorf("%s stopped: %s", agent.Name, result.StopReason))
	}
	if flow != nil && flow.plan != "" && (!r.client.Alive() || r.state.PendingQuestionID != "") {
		return failed(fmt.Errorf("%s did not finish planning cleanly", agent.Name))
	}
	session, readErr := e.store.GetSession(context.Background(), id)
	if readErr != nil {
		return failed(readErr)
	}
	return store.TurnCompleted, "", e.LocalHostMode(hostTurn, session.ActiveMode)
}

func isACPHostTool(call tool.Call, name string) bool {
	var in struct {
		Tool       string
		ServerName string
		ToolName   string
		Arguments  struct{ Tool string }
	}
	if json.Unmarshal(call.Args, &in) != nil {
		return false
	}
	// ACP peers expose run_tool either directly or through an MCP wrapper.
	if in.ToolName == acpHostPrefix+agenthost.RunTool || in.ServerName == agenthost.Name && in.ToolName == agenthost.RunTool {
		return in.Arguments.Tool == name
	}
	return in.Tool == name && (strings.HasSuffix(call.Name, "."+acpHostPrefix+agenthost.RunTool) ||
		strings.HasSuffix(call.Name, ".mcp_"+agenthost.Name+"_"+agenthost.RunTool))
}

func acpToolRawInput(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	return append(json.RawMessage(nil), trimmed...), true
}
func (e *Engine) localUsage(ctx context.Context, id, providerName, accountID string) (*SessionUsageInfo, error) {
	stat, err := e.store.SessionUsage(ctx, id)
	if err != nil {
		return nil, err
	}
	out := recordedSessionUsage(stat)
	out.ContextSource = "agent"
	state, err := e.store.GetLocalAgentState(ctx, id, providerName, accountID)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.ContextWindow = state.ContextSize
	if state.ContextSize > 0 || state.ContextUsed > 0 {
		out.ContextUsedTokens = &state.ContextUsed
	} else {
		out.ContextUsageRatio = acp.QoderContextRatio(providerName, state.CWD, state.AgentSessionID)
	}
	out.ContextEstimatedTokens = state.ContextUsed
	out.ContextRawEstimatedTokens = state.ContextUsed
	return out, nil
}
func (e *Engine) takeLocalSteers(turnID string, parts *turnPartAccumulator, active *activeTurn, seal bool) ([]store.ContentPart, error) {
	var steers []pendingSteer
	if seal {
		steers = active.consumeSteersOrSeal()
	} else {
		steers = active.consumeSteers()
	}
	if len(steers) == 0 {
		return nil, nil
	}
	if err := e.commitTurnParts(turnID, parts, true); err != nil {
		return nil, err
	}
	if err := e.applyTurnSteers(turnID, steers); err != nil {
		return nil, err
	}
	var input []store.ContentPart
	for _, steer := range steers {
		var message []store.ContentPart
		if err := json.Unmarshal(steer.event.Parts, &message); err != nil {
			return nil, err
		}
		input = append(input, message...)
	}
	return input, nil
}

func (e *Engine) localOutputDelta(id, turnID string, parts *turnPartAccumulator, part provider.PartType, text string) error {
	parts.AppendDelta(part, text)
	if err := e.commitTurnParts(turnID, parts, false); err != nil {
		return err
	}
	e.hub.Publish(event.Event{SessionID: id, TurnID: turnID, Kind: event.TurnDelta, Part: string(part), Delta: text})
	return nil
}
