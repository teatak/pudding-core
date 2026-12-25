// Package engine 实现 per-session turn 状态机,是 messages 的唯一写入方
// (docs/archive/plans/phase-1-plan.md 第 6 节)。turn lifecycle 事件全部由本包生成,
// provider 只供模型流。
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/contextbuilder"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/modeloutput"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/sessionworkspace"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/turnfiles"
)

const toolCallTimeout = 60 * time.Second
const streamEventCoalesceInterval = 30 * time.Millisecond

var (
	// ErrTurnRunning:第一阶段同一 session 不允许并发 turn,API 映射 409。
	ErrTurnRunning = store.ErrTurnRunning
	// ErrNoRunningTurn:cancel 时没有进行中的 turn,API 映射 409。
	ErrNoRunningTurn = errors.New("engine: no running turn")
	// ErrTurnNotActive:引导的 expected turn 已经结束或不是当前 turn。
	ErrTurnNotActive = errors.New("engine: turn is not active")
	ErrEmptyInput    = errors.New("engine: empty text or clientMessageID")
	// ErrNoModel:会话未解析出可用 provider/model,且当前没有可 fallback 的配置。
	// API 映射 400 "no_model"。
	ErrNoModel             = errors.New("engine: no model configured for session")
	ErrProviderConfig      = errors.New("engine: provider config unavailable")
	ErrCompactRunning      = errors.New("engine: compact already running")
	ErrCompactEmpty        = errors.New("engine: not enough history to compact")
	ErrCompactNotReduced   = errors.New("engine: compact summary does not reduce context")
	ErrCompactIncomplete   = errors.New("engine: compact summary did not finish normally")
	ErrCompactSummaryEmpty = errors.New("engine: compact summary is empty")
	ErrContextBudget       = errors.New("engine: required context exceeds the model input budget")
)

// Resolver 把 provider profile 名解析为 client 实例;
// 生产实现是 provider/registry,--mock 与测试用 registry.Static。
type Resolver interface {
	Resolve(ctx context.Context, name string) (provider.Client, error)
}

type ConfigSource interface {
	ListAgents() ([]config.AgentProfile, error)
	Settings(ctx context.Context) (map[string]string, error)
	ListProviderProfiles(ctx context.Context) ([]*store.ProviderProfile, error)
	GetProviderProfile(ctx context.Context, name string) (*store.ProviderProfile, error)
}

type PluginSource interface {
	ListDefinitions(ctx context.Context) ([]*plugin.Definition, error)
	ReadSkill(ctx context.Context, pluginID, skillID string) (*plugin.SkillDetail, error)
}

type pluginEndpointResolver interface {
	ResolveEndpoint(ctx context.Context, sessionID, endpointName, connectionRef string) (*plugin.EndpointBinding, error)
}

type emptyConfig struct{}

func (emptyConfig) ListAgents() ([]config.AgentProfile, error) { return nil, nil }

func (emptyConfig) Settings(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}

func (emptyConfig) ListProviderProfiles(context.Context) ([]*store.ProviderProfile, error) {
	return nil, nil
}

func (emptyConfig) GetProviderProfile(context.Context, string) (*store.ProviderProfile, error) {
	return nil, store.ErrNotFound
}

type Engine struct {
	codexAccounts       *codexaccount.Service
	localMu             sync.Mutex
	localAgents         map[acpRuntimeKey]*localAgentRuntime
	codexRuntimes       map[string]*codexSessionRuntime
	localAgentPaths     []string
	acpCapabilities     map[string]acpCapabilitySnapshot // guarded by localMu
	localQuota          localAgentQuotaCache
	agyText             agyTextPool
	agyCleanupWake      chan struct{}
	localHostEndpoint   string
	localHosts          map[string]*localAgentHost
	widgetRuns          widgetRuns
	scheduleMu          sync.Mutex
	scheduleStart       sync.Once
	scheduledRuntimeIDs map[string]string
	store               store.Store
	config              ConfigSource
	hub                 *event.Hub
	resolver            Resolver
	builder             *contextbuilder.Builder
	tools               tool.Runner
	plugins             PluginSource
	turnFiles           *turnfiles.Tracker

	promptSource   contextbuilder.PromptSource
	skills         contextbuilder.SkillSource
	attachmentHome string

	// Stop cancels background work and closes turn admission. Each running
	// turn has its own cancel function and persists its result independently.
	auxCtx    context.Context
	auxCancel context.CancelFunc

	collaborationMu           sync.Mutex
	resourceMu                sync.Mutex
	workspaceWrites           workspaceWriteLocks
	resourceLocks             map[string]chan struct{}
	mu                        sync.Mutex
	running                   map[string]*activeTurn // sessionID → 当前 turn
	approvals                 map[string]*pendingApproval
	commandReuseDiagnostics   map[string]*commandReuseDiagnostics
	commandDiagnosticsEnabled bool                             // guarded by mu; developer opt-in, never authorization
	commandGrants             map[string]*commandApprovalState // session-scoped, process-lifetime command leases
	inputRequests             map[string]*pendingUserInput
	inputAnswerMu             sync.Mutex // serialize answer deduplication across steer/submit boundaries
	sessionProjectAccess      map[string]*projectAccessState
	turnProjectAccess         map[string]ProjectAccessGrant // turnID → 本轮临时目录授权
	queuedRuntimeIDs          map[string]string             // queued input → originating UI runtime
	wg                        sync.WaitGroup
	compacting                map[string]bool // guarded by mu; independent session compactions
	toolCloseOnce             sync.Once
}

type activeTurn struct {
	toolApprovals map[string]*event.ToolApproval // guarded by Engine.mu, consumed on tool completion
	agentProvider string
	external      *externalTurn
	turnID        string
	cancel        context.CancelFunc
	done          chan struct{}

	mu              sync.Mutex
	handoff         handoffState
	acceptingSteers bool
	pendingSteers   []pendingSteer
	steerNotify     chan struct{}
	checkLocalSteer func() error
	pauseExecutor   context.CancelFunc
}

type pendingSteer struct {
	messageID string
	event     *event.Event
}

func newActiveTurn(turnID string, cancel context.CancelFunc) *activeTurn {
	return &activeTurn{turnID: turnID, cancel: cancel, done: make(chan struct{}), acceptingSteers: true, steerNotify: make(chan struct{}, 1)}
}

func (t *activeTurn) notifySteer() {
	// A local host tool can be waiting for approval while the transport is
	// processing output. Interrupt both directly after persisting the steer.
	if t.pauseExecutor != nil {
		t.acceptingSteers = false
		t.pauseExecutor()
		return
	}
	select {
	case t.steerNotify <- struct{}{}:
	default:
	}
}

func (t *activeTurn) consumeSteers() []pendingSteer {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.takeSteersLocked()
}

func (t *activeTurn) takeSteersLocked() []pendingSteer {
	if len(t.pendingSteers) == 0 {
		return nil
	}
	// Updated user instructions start a fresh scope. A takeover or denial
	// still applies for the rest of the turn.
	t.handoff.attempts = 0
	out := t.pendingSteers
	t.pendingSteers = nil
	return out
}

func (t *activeTurn) consumeSteersOrSeal() []pendingSteer {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.pendingSteers) == 0 {
		t.acceptingSteers = false
	}
	return t.takeSteersLocked()
}

func (t *activeTurn) stopAcceptingSteers() {
	t.mu.Lock()
	t.acceptingSteers = false
	t.pauseExecutor = nil
	t.mu.Unlock()
}

type Option func(*Engine)

func WithCodexAccounts(service *codexaccount.Service) Option {
	return func(e *Engine) { e.codexAccounts = service }
}

func WithTools(runner tool.Runner) Option {
	return func(e *Engine) {
		e.tools = runner
	}
}

func WithPlugins(source PluginSource) Option {
	return func(e *Engine) {
		e.plugins = source
		if service, ok := source.(*plugin.Service); ok {
			if storage, ok := e.store.(plugin.SessionConnectionStore); ok {
				service.WithSessionConnections(storage)
			}
		}
		e.rebuildBuilder()
	}
}

func WithSkills(source contextbuilder.SkillSource) Option {
	return func(e *Engine) {
		e.skills = source
		e.rebuildBuilder()
	}
}

func WithPromptSource(source contextbuilder.PromptSource) Option {
	return func(e *Engine) {
		e.promptSource = source
		e.rebuildBuilder()
	}
}

func WithAttachmentHome(home string) Option {
	return func(e *Engine) {
		e.attachmentHome = strings.TrimSpace(home)
		e.rebuildBuilder()
	}
}

func (e *Engine) rebuildBuilder() {
	e.builder = contextbuilder.New(e.store, e.promptSource,
		contextbuilder.WithAttachmentHome(e.attachmentHome),
		contextbuilder.WithSkillSources(e.plugins, e.skills),
		contextbuilder.WithCoolingSettings(e.config),
		contextbuilder.WithDeferredProjectContext(),
	)
}

func New(s store.Store, hub *event.Hub, resolver Resolver, cfg ConfigSource, opts ...Option) *Engine {
	s.SetEventPublisher(hub.Publish)
	if cfg == nil {
		cfg = emptyConfig{}
	}
	auxCtx, auxCancel := context.WithCancel(context.Background())
	e := &Engine{
		scheduledRuntimeIDs:     make(map[string]string),
		store:                   s,
		config:                  cfg,
		hub:                     hub,
		resolver:                resolver,
		auxCtx:                  auxCtx,
		auxCancel:               auxCancel,
		agyCleanupWake:          make(chan struct{}, 1),
		running:                 make(map[string]*activeTurn),
		approvals:               make(map[string]*pendingApproval),
		commandGrants:           make(map[string]*commandApprovalState),
		commandReuseDiagnostics: make(map[string]*commandReuseDiagnostics),
		sessionProjectAccess:    make(map[string]*projectAccessState),
		turnProjectAccess:       make(map[string]ProjectAccessGrant),
		queuedRuntimeIDs:        make(map[string]string),
		compacting:              make(map[string]bool),
		turnFiles:               turnfiles.New(),
	}
	e.rebuildBuilder()
	for _, opt := range opts {
		opt(e)
	}
	if err := e.ReloadCommandApprovalDiagnostics(context.Background()); err != nil {
		slog.Warn("engine: load developer diagnostics setting failed", "err", err)
	}
	return e
}

// Stop interrupts ongoing work. Wait joins the turns after final persistence.
func (e *Engine) Stop() {
	e.auxCancel()
	e.mu.Lock()
	for _, active := range e.running {
		active.cancel()
	}
	e.mu.Unlock()
	var closing sync.WaitGroup
	closing.Go(e.agyText.stop)
	closing.Go(func() { e.closeLocalAgents("") })
	e.widgetRuns.Lock()
	for _, run := range e.widgetRuns.entries {
		e.cancelWidgetRunLocked(run)
	}
	e.widgetRuns.entries = nil
	e.widgetRuns.Unlock()
	e.toolCloseOnce.Do(func() {
		if closer, ok := e.tools.(tool.ResourceCloser); ok {
			if err := closer.Close(); err != nil {
				slog.Warn("engine: close tool resources failed", "err", err)
			}
		}
	})
	closing.Wait()
}

func (e *Engine) ReleaseSessionResources(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	e.closeLocalAgents(sessionID)
	e.RevokeCommandApprovals(sessionID)
	e.mu.Lock()
	delete(e.scheduledRuntimeIDs, sessionID)
	for key := range e.queuedRuntimeIDs {
		if strings.HasPrefix(key, sessionID+"\x00") {
			delete(e.queuedRuntimeIDs, key)
		}
	}
	e.mu.Unlock()
	if cleaner, ok := e.tools.(tool.SessionResourceCleaner); ok {
		cleaner.CloseSession(sessionID)
	}
}

func (e *Engine) CommandProcesses(sessionID string, scope tool.CommandProcessScope) []tool.BackgroundProcessSnapshot {
	if controller, ok := e.tools.(tool.BackgroundProcessController); ok {
		return controller.ListCommandProcesses(strings.TrimSpace(sessionID), scope)
	}
	return []tool.BackgroundProcessSnapshot{}
}

func (e *Engine) RunningCommandCount(sessionID string, scope tool.CommandProcessScope) int {
	if controller, ok := e.tools.(tool.BackgroundProcessController); ok {
		return controller.RunningCommandCount(strings.TrimSpace(sessionID), scope)
	}
	return 0
}

func (e *Engine) ReadBackgroundProcess(sessionID, processID string, offset int64, maxBytes, tailBytes int) (tool.BackgroundProcessLogSnapshot, error) {
	controller, ok := e.tools.(tool.BackgroundProcessController)
	if !ok {
		return tool.BackgroundProcessLogSnapshot{}, tool.ErrBackgroundProcessNotFound
	}
	return controller.ReadBackgroundProcess(strings.TrimSpace(sessionID), strings.TrimSpace(processID), offset, maxBytes, tailBytes)
}

func (e *Engine) StopBackgroundProcess(sessionID, processID string) (tool.BackgroundProcessSnapshot, error) {
	controller, ok := e.tools.(tool.BackgroundProcessController)
	if !ok {
		return tool.BackgroundProcessSnapshot{}, tool.ErrBackgroundProcessNotFound
	}
	return controller.StopBackgroundProcess(strings.TrimSpace(sessionID), strings.TrimSpace(processID))
}

type SubmitInput struct {
	collaborationWake *store.Turn
	retryOfTurnID     string
	SessionID         string
	ClientMessageID   string
	Text              string
	Parts             []store.ContentPart
	Kind              string
	ReasoningEffort   string
}

type SubmitResult struct {
	// Duplicate:同一 clientMessageID 重复提交,返回已有 turn,不触发新 turn。
	Duplicate       bool   `json:"duplicate,omitempty"`
	Queued          bool   `json:"queued,omitempty"`
	TurnID          string `json:"turnID,omitempty"`
	UserMessageID   string `json:"userMessageID,omitempty"`
	Status          string `json:"status,omitempty"`
	ClientMessageID string `json:"clientMessageID,omitempty"`
}

type SteerInput struct {
	SessionID       string
	TurnID          string
	ClientMessageID string
	Text            string
	Parts           []store.ContentPart
}

type SteerResult struct {
	Duplicate     bool   `json:"duplicate,omitempty"`
	TurnID        string `json:"turnID"`
	UserMessageID string `json:"userMessageID"`
}

type SessionUsageInfo struct {
	SessionID                       string    `json:"sessionID"`
	ContextSource                   string    `json:"contextSource"`
	ContextWindow                   int       `json:"contextWindow"`
	ContextUsedTokens               *int      `json:"contextUsedTokens"`
	ContextUsageRatio               *float64  `json:"contextUsageRatio,omitempty"`
	ContextEstimatedTokens          int       `json:"contextEstimatedTokens"`
	ContextRawEstimatedTokens       int       `json:"contextRawEstimatedTokens"`
	InputCalibrationFactor          float64   `json:"inputCalibrationFactor"`
	InputCalibrationSamples         int       `json:"inputCalibrationSamples"`
	MessageEstimatedTokens          int       `json:"messageEstimatedTokens"`
	PromptOverheadEstimatedTokens   int       `json:"promptOverheadEstimatedTokens"`
	SystemPromptEstimatedTokens     int       `json:"systemPromptEstimatedTokens"`
	ToolsSchemaEstimatedTokens      int       `json:"toolsSchemaEstimatedTokens"`
	AutoCompactThresholdTokens      int       `json:"autoCompactThresholdTokens"`
	RequestCount                    int       `json:"requestCount"`
	LastUsageScope                  string    `json:"lastUsageScope,omitempty"`
	LastPromptTokens                int       `json:"lastPromptTokens"`
	LastInputUncachedTokens         int       `json:"lastInputUncachedTokens"`
	LastInputCachedTokens           int       `json:"lastInputCachedTokens"`
	LastCacheCreationTokens         int       `json:"lastCacheCreationTokens"`
	LastOutputContentTokens         int       `json:"lastOutputContentTokens"`
	LastOutputReasoningTokens       int       `json:"lastOutputReasoningTokens"`
	LastOutputTokens                int       `json:"lastOutputTokens"`
	CumulativeInputUncachedTokens   int       `json:"cumulativeInputUncachedTokens"`
	CumulativeInputCachedTokens     int       `json:"cumulativeInputCachedTokens"`
	CumulativeCacheCreationTokens   int       `json:"cumulativeCacheCreationTokens"`
	CumulativeOutputContentTokens   int       `json:"cumulativeOutputContentTokens"`
	CumulativeOutputReasoningTokens int       `json:"cumulativeOutputReasoningTokens"`
	CumulativeInputTokens           int       `json:"cumulativeInputTokens"`
	CumulativeOutputTokens          int       `json:"cumulativeOutputTokens"`
	CumulativeTotalTokens           int       `json:"cumulativeTotalTokens"`
	UpdatedAt                       time.Time `json:"updatedAt,omitempty"`

	// A completed conversation turn with reported usage. Nil means its cost is unknown.
	LastTurnUsage     *store.TurnTokenUsage `json:"lastTurnUsage"`
	LastTurnRoleUsage []store.TurnRoleUsage `json:"lastTurnRoleUsage,omitempty"`
}

func (e *Engine) AudioInputSupported(ctx context.Context, sessionID string) (bool, error) {
	sess, err := e.store.GetSession(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return false, err
	}
	resolved, err := e.resolveModel(ctx, sess)
	if err != nil {
		return false, err
	}
	if resolved.config.Capabilities != nil {
		return resolved.config.Capabilities.Audio, nil
	}
	if isACPProvider(resolved.providerName) {
		catalog, err := e.agentCatalog(ctx, resolved.providerName, "")
		if err != nil {
			return false, err
		}
		return catalog.Audio, nil
	}
	return false, nil
}

type resolvedModel struct {
	execution      *executionSnapshot
	localAccountID string
	providerName   string
	providerBrand  string
	protocol       string
	model          string
	mode           store.AgentMode
	config         provider.ModelConfig
	configJSON     json.RawMessage
}

func (e *Engine) Submit(ctx context.Context, in SubmitInput) (*SubmitResult, error) {
	if err := e.auxCtx.Err(); err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(in.Kind)
	if in.ClientMessageID == "" {
		return nil, ErrEmptyInput
	}
	switch kind {
	case "", "user":
		in.Parts = store.UserInputParts(in.Text, in.Parts)
		in.Text = store.TextFromParts(in.Parts)
		if len(in.Parts) == 0 {
			return nil, ErrEmptyInput
		}
	case "system":
		if strings.TrimSpace(in.Text) == "" || len(in.Parts) > 0 {
			return nil, ErrEmptyInput
		}
	default:
		return nil, ErrEmptyInput
	}
	sess, err := e.store.GetSession(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	parentID, err := e.store.ParentSessionID(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	resolved, err := e.resolveSessionModel(ctx, sess, parentID != "")
	if err != nil {
		return nil, err
	}
	resolved.mode = initialMode(sess)
	if needsHandoff(sess, resolved, in.ReasoningEffort) && parentID == "" && (kind != "system" || in.retryOfTurnID != "") {
		if err := e.configureExecution(ctx, sess, resolved); err != nil {
			return nil, err
		}
	}
	var client provider.Client
	if acp.IsProvider(resolved.providerName) {
		out, err := e.preflightLocal(ctx, &in, sess, resolved, parentID)
		if err != nil || out != nil {
			return out, err
		}
	} else {
		source, _ := ctx.Value(requestSourceKey{}).(string)
		if (isInteractiveAgentSource(source) || isTaskAgentSource(source)) && (kind != "system" || in.retryOfTurnID != "" || in.collaborationWake != nil) {
			resolved.config.ConversationSource = source

			if err := resolved.refreshConfigJSON(); err != nil {
				return nil, err
			}
		}
		if err := resolved.applyReasoningEffort(activeReasoningEffort(in.ReasoningEffort, sess, resolved)); err != nil {
			return nil, err
		}
		if err := resolved.normalizeReasoningOptions(); err != nil {
			return nil, err
		}
		client, err = e.resolver.Resolve(ctx, resolved.providerName)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrProviderConfig, err)
		}
	}
	if in.collaborationWake != nil && len(in.collaborationWake.ModelConfig) > 0 {
		var origin provider.ModelConfig
		if err := json.Unmarshal(in.collaborationWake.ModelConfig, &origin); err != nil {
			return nil, err
		}
		// Keep the remote origin even if the user switched models before
		// the result arrived. A result wake is not an interactive request.
		if originalSource := remoteConversationOrigin(origin); originalSource != "" {
			resolved.config.ConversationSource = originalSource
			if err := resolved.refreshConfigJSON(); err != nil {
				return nil, err
			}
		}
	}
	if resolved.execution != nil {
		if err := resolved.refreshConfigJSON(); err != nil {
			return nil, err
		}
	}
	switch kind {
	case "", "user":
	case "system":
		return e.submitSystem(ctx, in, resolved, client)
	}

	if parentID != "" {
		out, err := e.queueSubmit(ctx, in, resolved)
		if err == nil {
			e.TryDrainQueued(in.SessionID)
		}
		return out, err
	}
	queued, err := e.store.HasQueuedInputs(ctx, in.SessionID)
	if err != nil {
		return nil, err
	}
	if queued {
		return e.queueSubmit(ctx, in, resolved)
	}

	// Keep canonical admission and runtime registration indivisible to Cancel
	// and WaitSession. Store commit publishes started without blocking under mu.
	e.mu.Lock()
	if err := e.auxCtx.Err(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	res, err := e.store.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       in.SessionID,
		TurnID:          store.NewID("turn"),
		UserMessageID:   store.NewID("msg"),
		ClientMessageID: in.ClientMessageID,
		UserText:        in.Text,
		UserParts:       in.Parts,
		Provider:        resolved.providerName,
		Model:           resolved.model,
		Mode:            resolved.mode,
		ModelConfig:     resolved.configJSON,
	})
	if errors.Is(err, store.ErrTurnRunning) {
		e.mu.Unlock()
		return e.queueSubmit(ctx, in, resolved)
	}
	if err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if res.Duplicate {
		e.mu.Unlock()
		out := &SubmitResult{Duplicate: true, TurnID: res.Turn.ID}
		if res.UserMessage != nil {
			out.UserMessageID = res.UserMessage.ID
		}
		return out, nil
	}
	// BeginTurn 提交即发布 started；持有 e.mu 直到 cancel 注册完成，收到
	// started 的取消请求会等锁而不会错拿 no_running_turn。turn 生命周期
	// 长于 HTTP 请求，由 Cancel 或 Stop 中断。
	turnCtx, active := e.registerModelTurnLocked(in.SessionID, res.Turn.ID, resolved.providerName, plugin.RuntimeIDFromContext(ctx))
	e.mu.Unlock()

	go e.runTurn(turnCtx, in.SessionID, res.Turn.ID, resolved, client, active)

	return &SubmitResult{TurnID: res.Turn.ID, UserMessageID: res.UserMessage.ID}, nil
}

func (e *Engine) submitSystem(ctx context.Context, in SubmitInput, resolved *resolvedModel, client provider.Client) (*SubmitResult, error) {
	e.collaborationMu.Lock()
	defer e.collaborationMu.Unlock()
	if available, err := e.childSlotAvailable(ctx, in.SessionID); err != nil {
		return nil, err
	} else if !available {
		return nil, ErrTurnRunning
	}

	// Retry validates queue ownership atomically, after idempotency, in the store.
	if in.retryOfTurnID == "" {
		queued, err := e.store.HasQueuedInputs(ctx, in.SessionID)
		if err != nil {
			return nil, err
		}
		if queued {
			return nil, ErrTurnRunning
		}
	}
	e.mu.Lock()
	if err := e.auxCtx.Err(); err != nil {
		e.mu.Unlock()
		return nil, err
	}
	res, err := e.store.BeginSystemTurn(ctx, store.BeginSystemTurnInput{
		RetryOfTurnID:   in.retryOfTurnID,
		SessionID:       in.SessionID,
		TurnID:          store.NewID("turn"),
		SystemMessageID: store.NewID("msg"),
		ClientMessageID: in.ClientMessageID,
		Text:            in.Text,
		Provider:        resolved.providerName,
		Model:           resolved.model,
		Mode:            resolved.mode,
		ModelConfig:     resolved.configJSON,
	})
	if errors.Is(err, store.ErrTurnRunning) {
		e.mu.Unlock()
		return nil, ErrTurnRunning
	}
	if err != nil {
		e.mu.Unlock()
		return nil, err
	}
	if res.Duplicate {
		e.mu.Unlock()
		return &SubmitResult{Duplicate: true, TurnID: res.Turn.ID}, nil
	}
	turnCtx, active := e.registerModelTurnLocked(in.SessionID, res.Turn.ID, resolved.providerName, plugin.RuntimeIDFromContext(ctx))
	e.mu.Unlock()

	// For API models ConversationSource records the original paired request.
	// Keep the automatic result source separate from that original authority.
	if ctx.Value(requestSourceKey{}) == assistantResultSource {
		turnCtx = WithRequestSource(turnCtx, assistantResultSource)
	}
	go e.runTurn(turnCtx, in.SessionID, res.Turn.ID, resolved, client, active)

	return &SubmitResult{TurnID: res.Turn.ID}, nil
}

func (e *Engine) SessionUsage(ctx context.Context, sessionID string) (*SessionUsageInfo, error) {
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	resolved, err := e.resolveModel(ctx, sess)
	if err != nil {
		return nil, err
	}
	if acp.IsProvider(resolved.providerName) {
		return e.localUsage(ctx, sessionID, resolved.providerName, resolved.localAccountID)
	}
	mode := initialMode(sess)
	req, err := e.buildRoleRequest(ctx, sessionID, resolved, mode, needsHandoff(sess, resolved, ""))
	if err != nil {
		return nil, err
	}
	if err := e.appendDirectoryAccess(ctx, sessionID, "", mode, &req); err != nil {
		return nil, err
	}
	req, err = e.builder.ResolveSkillReferences(ctx, sessionID, string(mode), req)
	if err != nil {
		return nil, err
	}
	estimate, err := contextbuilder.EstimateRequest(req, resolved.protocol)
	if err != nil {
		return nil, err
	}
	stat, err := e.store.SessionUsage(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	calibrationFactor, calibrationApplied := sessionInputCalibrationFactor(stat, resolved.providerName, resolved.model)
	messageEstimatedTokens := calibratedTokenEstimate(estimate.MessageTokens, calibrationFactor)
	systemPromptEstimatedTokens := calibratedTokenEstimate(estimate.SystemTokens, calibrationFactor)
	toolsSchemaEstimatedTokens := calibratedTokenEstimate(estimate.ToolsTokens, calibrationFactor)
	contextEstimatedTokens := messageEstimatedTokens + systemPromptEstimatedTokens + toolsSchemaEstimatedTokens
	contextWindow := resolved.config.ContextWindow
	threshold := 0
	if contextWindow > 0 {
		percent := e.autoCompactThresholdPercent(ctx)
		if percent > 0 {
			threshold = compactTrigger(resolved.config, percent)
		}
	}
	out := recordedSessionUsage(stat)
	out.ContextSource = "estimate"
	out.ContextWindow = contextWindow
	// The latest matching request is a measured snapshot, distinct from the
	// next request estimate. All-zero counters also occur when usage is absent.
	used := stat.LastInputTokens() + stat.LastOutputTokens()
	if !stat.ContextUsageInvalidated && stat.LastProvider == resolved.providerName && stat.LastModel == resolved.model && used > 0 {
		out.ContextUsedTokens = &used
	}
	out.ContextEstimatedTokens = contextEstimatedTokens
	out.ContextRawEstimatedTokens = estimate.Total()
	out.InputCalibrationFactor = calibrationFactor
	out.InputCalibrationSamples = boolInt(calibrationApplied)
	out.MessageEstimatedTokens = messageEstimatedTokens
	out.PromptOverheadEstimatedTokens = systemPromptEstimatedTokens + toolsSchemaEstimatedTokens
	out.SystemPromptEstimatedTokens = systemPromptEstimatedTokens
	out.ToolsSchemaEstimatedTokens = toolsSchemaEstimatedTokens
	out.AutoCompactThresholdTokens = threshold
	return out, nil
}

func recordedSessionUsage(stat *store.SessionUsageStat) *SessionUsageInfo {
	// The latest usage can come from a different provider than the selected model.
	scope := "request"
	if stat.LastProvider == "" {
		scope = ""
	} else if acp.IsProvider(stat.LastProvider) && stat.LastProvider != codexaccount.Provider {
		scope = "turn"
	}
	return &SessionUsageInfo{
		LastTurnUsage:                   stat.LastTurnUsage,
		LastTurnRoleUsage:               stat.LastTurnRoleUsage,
		SessionID:                       stat.SessionID,
		RequestCount:                    stat.RequestCount,
		LastUsageScope:                  scope,
		LastPromptTokens:                stat.LastInputTokens(),
		LastInputUncachedTokens:         stat.LastInputUncachedTokens,
		LastInputCachedTokens:           stat.LastInputCachedTokens,
		LastCacheCreationTokens:         stat.LastCacheCreationTokens,
		LastOutputContentTokens:         stat.LastOutputContentTokens,
		LastOutputReasoningTokens:       stat.LastOutputReasoningTokens,
		LastOutputTokens:                stat.LastOutputTokens(),
		CumulativeInputUncachedTokens:   stat.CumulativeInputUncachedTokens,
		CumulativeInputCachedTokens:     stat.CumulativeInputCachedTokens,
		CumulativeCacheCreationTokens:   stat.CumulativeCacheCreationTokens,
		CumulativeOutputContentTokens:   stat.CumulativeOutputContentTokens,
		CumulativeOutputReasoningTokens: stat.CumulativeOutputReasoningTokens,
		CumulativeInputTokens:           stat.CumulativeInputTokens(),
		CumulativeOutputTokens:          stat.CumulativeOutputTokens(),
		CumulativeTotalTokens:           stat.CumulativeTotalTokens(),
		UpdatedAt:                       stat.UpdatedAt,
	}
}

func calibratedTokenEstimate(raw int, factor float64) int {
	if raw <= 0 {
		return 0
	}
	if factor <= 0 {
		factor = 1
	}
	return int(math.Ceil(float64(raw) * factor))
}

func sessionInputCalibrationFactor(stat *store.SessionUsageStat, providerName, model string) (float64, bool) {
	if stat == nil || stat.LastEstimatedInputTokens <= 0 || stat.LastInputTokens() <= 0 ||
		stat.LastProvider != strings.TrimSpace(providerName) || stat.LastModel != strings.TrimSpace(model) {
		return 1, false
	}
	return float64(stat.LastInputTokens()) / float64(stat.LastEstimatedInputTokens), true
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func (e *Engine) queueSubmit(ctx context.Context, in SubmitInput, resolved *resolvedModel) (*SubmitResult, error) {
	res, err := e.store.QueueInput(ctx, store.QueueInputInput{
		SessionID:       in.SessionID,
		ClientMessageID: in.ClientMessageID,
		Text:            strings.TrimSpace(in.Text),
		Parts:           in.Parts,
		Provider:        resolved.providerName,
		Model:           resolved.model,
		Mode:            resolved.mode,
		ModelConfig:     resolved.configJSON,
	})
	if err != nil {
		return nil, err
	}
	if res.ExistingTurn != nil {
		return &SubmitResult{Duplicate: true, TurnID: res.ExistingTurn.ID}, nil
	}
	e.rememberQueuedRuntime(in.SessionID, in.ClientMessageID, plugin.RuntimeIDFromContext(ctx))
	out := &SubmitResult{Queued: true, ClientMessageID: in.ClientMessageID, Status: string(store.QueuedInputQueued)}
	if res.Duplicate {
		out.Duplicate = true
	}
	if res.Input != nil {
		out.Status = string(res.Input.Status)
	}
	return out, nil
}

func queuedRuntimeKey(sessionID, clientMessageID string) string {
	return strings.TrimSpace(sessionID) + "\x00" + strings.TrimSpace(clientMessageID)
}

func (e *Engine) rememberQueuedRuntime(sessionID, clientMessageID, runtimeID string) {
	key := queuedRuntimeKey(sessionID, clientMessageID)
	if key == "\x00" {
		return
	}
	e.mu.Lock()
	if runtimeID = strings.TrimSpace(runtimeID); runtimeID != "" {
		e.queuedRuntimeIDs[key] = runtimeID
	} else {
		delete(e.queuedRuntimeIDs, key)
	}
	e.mu.Unlock()
}

func (e *Engine) takeQueuedRuntime(sessionID, clientMessageID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.takeQueuedRuntimeLocked(sessionID, clientMessageID)
}

func (e *Engine) takeQueuedRuntimeLocked(sessionID, clientMessageID string) string {
	key := queuedRuntimeKey(sessionID, clientMessageID)
	runtimeID := e.queuedRuntimeIDs[key]
	delete(e.queuedRuntimeIDs, key)
	return runtimeID
}

func (e *Engine) resolveModel(ctx context.Context, sess *store.Session) (*resolvedModel, error) {
	return e.resolveSessionModel(ctx, sess, false)
}

func (e *Engine) resolveSessionModel(ctx context.Context, sess *store.Session, child bool) (result *resolvedModel, resolveErr error) {
	if acp.IsProvider(sess.Provider) {
		adapter, err := e.agentAdapter(sess.Provider)
		if err != nil {
			return nil, err
		}
		if sess.Model == "" {
			return nil, fmt.Errorf("%w: unsupported local agent/model", ErrLocalAgent)
		}
		cfg := provider.ModelConfig{}
		var account string
		if adapter.account != nil {
			id, err := adapter.account(e, sess.CodexAccountID, false)
			if err != nil {
				return nil, err
			}
			account = id
		}
		state, err := e.store.GetLocalAgentState(ctx, sess.ID, sess.Provider, account)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if state != nil {
			cfg.Capabilities = &provider.ModelCapabilities{Image: state.Image, Audio: state.Audio}
			cfg.ContextWindow = state.ContextSize
		} else if adapter.acpAgent != nil {
			cfg.Capabilities = e.cachedACPCapabilities(*adapter.acpAgent)
		}
		resolved, err := resolvedModelFromParts(sess.Provider, adapter.brand, adapter.protocol, sess.Model, cfg)
		if err != nil {
			return nil, err
		}
		resolved.localAccountID = account
		return resolved, nil
	}

	settings, err := e.config.Settings(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil && resolveErr == nil {
			result.config.ToolOutputTextEnabled = settings[config.SettingToolOutputTextEnabled] != "false"
			resolveErr = result.refreshConfigJSON()
		}
	}()
	// provider / model 在提交时刻解析并随 turn 快照,改配置不影响进行中的 turn。
	// 普通会话允许回退，已派发的子会话保留选定模型。
	providerName := strings.TrimSpace(sess.Provider)
	model := strings.TrimSpace(sess.Model)
	if providerName == "" || model == "" {
		return e.fallbackModel(ctx, sess)
	}

	p, err := e.config.GetProviderProfile(ctx, providerName)
	if err == nil {
		if entry, ok := p.ModelByID(model); ok && (!entry.Unavailable || !hasExecutionModel(sess)) {
			return resolvedModelFromParts(providerName, p.Brand, p.Protocol, model, modelConfigFromEntry(entry))
		}
	}
	if hasExecutionModel(sess) {
		// fallbackModel also rewrites the saved selection. Never replace either
		// side of an explicitly configured pair, even while estimating usage.
		return nil, fmt.Errorf("%w: planning model %q unavailable for provider %q", ErrProviderConfig, model, providerName)
	}
	// Usage, compaction and other session-wide callers also resolve saved children.
	// Only look up ownership when a configured model cannot be found.
	if !child {
		parentID, lookupErr := e.store.ParentSessionID(ctx, sess.ID)
		if lookupErr != nil && !errors.Is(lookupErr, store.ErrNotFound) {
			return nil, lookupErr
		}
		child = parentID != ""
	}
	if child {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: subagent model %q for provider %q is unavailable", ErrProviderConfig, model, providerName)
	}
	if err != nil {
		if fallback, fallbackErr := e.fallbackModel(ctx, sess); fallbackErr == nil {
			return fallback, nil
		} else if !errors.Is(fallbackErr, ErrNoModel) {
			return nil, fallbackErr
		}
		return resolvedModelFromParts(providerName, "", "", model, provider.ModelConfig{})
	}
	if len(p.Models) > 0 {
		return e.fallbackModel(ctx, sess)
	}
	return resolvedModelFromParts(providerName, p.Brand, p.Protocol, model, provider.ModelConfig{})
}

func (e *Engine) fallbackModel(ctx context.Context, sess *store.Session) (*resolvedModel, error) {
	profiles, err := e.config.ListProviderProfiles(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range profiles {
		if p == nil || len(p.Models) == 0 {
			continue
		}
		providerName := strings.TrimSpace(p.ProfileID())
		model := strings.TrimSpace(p.Models[0].ID)
		if providerName == "" || model == "" {
			continue
		}
		cfg := modelConfigFromEntry(p.Models[0])
		cfgJSON, err := json.Marshal(cfg)
		if err != nil {
			return nil, err
		}
		if sess != nil && (strings.TrimSpace(sess.Provider) != providerName || strings.TrimSpace(sess.Model) != model) {
			_, _ = e.store.UpdateSession(ctx, sess.ID, store.SessionUpdate{Provider: &providerName, Model: &model})
		}
		return &resolvedModel{
			providerName:  providerName,
			providerBrand: p.Brand,
			protocol:      p.Protocol,
			model:         model,
			config:        cfg,
			configJSON:    cfgJSON,
		}, nil
	}
	return nil, ErrNoModel
}

func resolvedModelFromParts(providerName, brand, protocol, model string, cfg provider.ModelConfig) (*resolvedModel, error) {
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return &resolvedModel{
		providerName:  providerName,
		providerBrand: brand,
		protocol:      protocol,
		model:         model,
		config:        cfg,
		configJSON:    cfgJSON,
	}, nil
}

func activeReasoningEffort(requestValue string, sess *store.Session, resolved *resolvedModel) string {
	if effort := strings.TrimSpace(requestValue); effort != "" {
		return effort
	}
	if sess == nil || resolved == nil {
		return ""
	}
	if strings.TrimSpace(sess.ReasoningModelKey) != resolved.modelKey() {
		return ""
	}
	return strings.TrimSpace(sess.ReasoningEffort)
}

func (r *resolvedModel) modelKey() string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.providerName) + ":" + strings.TrimSpace(r.model)
}

func (r *resolvedModel) applyReasoningEffort(value string) error {
	effort := strings.TrimSpace(value)
	if effort == "" || effort == "auto" {
		return nil
	}
	target := r.reasoningTarget()
	switch target {
	case "anthropic":
		if !validStandardReasoningEffort(effort) {
			return nil
		}
		if r.config.ProviderOptions == nil {
			r.config.ProviderOptions = &provider.ModelProviderOptions{}
		}
		if r.config.ProviderOptions.Anthropic == nil {
			r.config.ProviderOptions.Anthropic = map[string]any{}
		}
		outputConfig, _ := r.config.ProviderOptions.Anthropic["output_config"].(map[string]any)
		outputConfig = cloneOptions(outputConfig)
		if outputConfig == nil {
			outputConfig = map[string]any{}
		}
		outputConfig["effort"] = effort
		r.config.ProviderOptions.Anthropic["output_config"] = outputConfig
	case "google":
		if !validStandardReasoningEffort(effort) {
			return nil
		}
		if r.config.ProviderOptions == nil {
			r.config.ProviderOptions = &provider.ModelProviderOptions{}
		}
		if r.config.ProviderOptions.Google == nil {
			r.config.ProviderOptions.Google = map[string]any{}
		}
		existingThinking, _ := r.config.ProviderOptions.Google["thinking"].(map[string]any)
		thinking := map[string]any{}
		for k, v := range existingThinking {
			thinking[k] = v
		}
		thinking["include_thoughts"] = true
		thinking["level"] = effort
		r.config.ProviderOptions.Google["thinking"] = thinking
	case "openai":
		if !validOpenAIReasoningEffort(effort) {
			return nil
		}
		if r.config.ProviderOptions == nil {
			r.config.ProviderOptions = &provider.ModelProviderOptions{}
		}
		if r.config.ProviderOptions.OpenAI == nil {
			r.config.ProviderOptions.OpenAI = map[string]any{}
		}
		r.config.ProviderOptions.OpenAI["reasoning_effort"] = effort
	default:
		return nil
	}
	cfgJSON, err := json.Marshal(r.config)
	if err != nil {
		return err
	}
	r.configJSON = cfgJSON
	return nil
}

func (r *resolvedModel) reasoningTarget() string {
	switch strings.TrimSpace(r.protocol) {
	case "google":
		return "google"
	case "openai-compatible", "openai-responses":
		return "openai"
	case "anthropic":
		return "anthropic"
	}
	if r.config.ProviderOptions != nil {
		if r.config.ProviderOptions.Google != nil {
			return "google"
		}
		if r.config.ProviderOptions.OpenAI != nil {
			return "openai"
		}
		if r.config.ProviderOptions.Anthropic != nil {
			return "anthropic"
		}
	}
	return ""
}

func (r *resolvedModel) normalizeReasoningOptions() error {
	if r == nil || r.config.ProviderOptions == nil {
		return nil
	}
	switch r.reasoningTarget() {
	case "openai":
		opts := r.config.ProviderOptions.OpenAI
		if opts == nil {
			return nil
		}
		effort, _ := provider.StringOption(opts, "reasoning_effort")
		if effort == "" {
			return nil
		}
		if !validOpenAIReasoningEffort(effort) {
			delete(opts, "reasoning_effort")
		}
	case "anthropic":
		opts := r.config.ProviderOptions.Anthropic
		if opts == nil {
			return nil
		}
		outputConfig, _ := opts["output_config"].(map[string]any)
		effort, _ := provider.StringOption(outputConfig, "effort")
		if effort == "" {
			return nil
		}
		if !validStandardReasoningEffort(effort) {
			delete(outputConfig, "effort")
		}
	default:
		return nil
	}
	return r.refreshConfigJSON()
}

func (r *resolvedModel) refreshConfigJSON() error {
	if r.execution != nil {
		r.execution.Config.ConversationSource = r.config.ConversationSource
	}
	cfgJSON, err := json.Marshal(turnModelConfig{ModelConfig: r.config, Execution: r.execution})
	if err != nil {
		return err
	}
	r.configJSON = cfgJSON
	return nil
}

func validStandardReasoningEffort(effort string) bool {
	switch strings.TrimSpace(effort) {
	case "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

func validOpenAIReasoningEffort(effort string) bool {
	if validStandardReasoningEffort(effort) {
		return true
	}
	switch strings.TrimSpace(effort) {
	case "none", "minimal":
		return true
	default:
		return false
	}
}

func initialMode(sess *store.Session) store.AgentMode {
	if sess != nil && sess.ModeLease == store.ModeLeaseSession {
		mode := store.NormalizeAgentMode(sess.ActiveMode)
		if store.ValidAgentMode(mode) {
			return mode
		}
	}
	return store.ModeChat
}

func modelConfigFromEntry(m store.ProviderModel) provider.ModelConfig {
	cfg := provider.ModelConfig{
		ContextWindow: m.ContextWindow,
	}
	if m.Capabilities != nil {
		cfg.Capabilities = &provider.ModelCapabilities{
			Image: m.Capabilities.Image,
			Audio: m.Capabilities.Audio,
			Tools: m.Capabilities.Tools,
		}
	}
	if m.Limits != nil {
		cfg.Limits = &provider.ModelLimits{
			MaxOutputTokens: m.Limits.MaxOutputTokens,
		}
	}
	if m.ProviderOptions != nil {
		cfg.ProviderOptions = &provider.ModelProviderOptions{
			OpenAI:    cloneOptions(m.ProviderOptions.OpenAI),
			Google:    cloneOptions(m.ProviderOptions.Google),
			Anthropic: cloneOptions(m.ProviderOptions.Anthropic),
		}
	}
	return cfg
}

func cloneOptions(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Recover 把上次进程退出时残留的 running turn 收尾为 failed,在 daemon
// 启动、开始服务之前调用一次。delta 不落库,半截输出已随进程丢失,只能
// 如实标记失败;落库的 turn.failed 事件让重连客户端续传后 refetch 对齐。
func (e *Engine) Recover(ctx context.Context) error {
	turns, err := e.store.RunningTurns(ctx)
	if err != nil {
		return err
	}
	for _, t := range turns {
		_, err := e.store.FinishTurn(ctx, store.FinishTurnInput{
			TurnID: t.ID,
			Status: store.TurnFailed,
			Error:  "interrupted by daemon restart",
		})
		if err != nil {
			return fmt.Errorf("recover turn %s: %w", t.ID, err)
		}
	}
	if len(turns) > 0 {
		slog.Info("engine: recovered interrupted turns", "count", len(turns))
	}
	sessions, err := e.store.QueuedSessions(ctx)
	if err != nil {
		return err
	}
	for _, sessionID := range sessions {
		e.TryDrainQueued(sessionID)
	}
	e.wakeForAssistantTasks()
	return nil
}

// Cancel 中断 session 当前 turn;收尾(落库 + final 事件)由 runTurn 完成。
func (e *Engine) Cancel(sessionID string) error {
	owner, err := e.store.ParentSessionID(context.Background(), sessionID)
	if err != nil {
		return err
	}
	if owner == "" {
		if err := e.StopCollaboration(context.Background(), sessionID); err != nil {
			return err
		}
	}
	return e.cancelOne(sessionID)
}

func (e *Engine) cancelOne(sessionID string) error {
	e.mu.Lock()
	active := e.running[sessionID]
	e.mu.Unlock()
	if active == nil {
		return ErrNoRunningTurn
	}
	active.stopAcceptingSteers()
	active.cancel()
	return nil
}

func (e *Engine) Steer(ctx context.Context, in SteerInput) (*SteerResult, error) {
	return e.steer(ctx, in, false)
}

// lockSteerTarget returns the turn with active.mu held through persistence.
// Snapshot host interactions under e.mu before taking the turn lock. Native
// interactions are checked by the active ACP client.
func (e *Engine) lockSteerTarget(ctx context.Context, sessionID, turnID string, waitingAnswer bool) (*activeTurn, error) {
	e.mu.Lock()
	active := e.running[sessionID]
	blocked := active != nil && standardACPProvider(active.agentProvider) && !waitingAnswer && e.waitingForInteractionLocked(sessionID, turnID)
	e.mu.Unlock()
	if active == nil || active.turnID != turnID {
		return nil, ErrTurnNotActive
	}
	if active.agentProvider != "" && !IsDesktopRequest(ctx) {
		if err := e.CheckLocalAgentConversation(ctx, sessionID); err != nil {
			return nil, err
		}
	}
	active.mu.Lock()
	// A waiting host tool already has a return channel for its answer.
	if !active.acceptingSteers && !(waitingAnswer && active.agentProvider != "") {
		active.mu.Unlock()
		return nil, ErrTurnNotActive
	}
	if active.checkLocalSteer != nil {
		if blocked {
			active.mu.Unlock()
			return nil, acp.ErrSteerBlocked
		}
		if err := active.checkLocalSteer(); err != nil {
			active.mu.Unlock()
			return nil, err
		}
	}
	return active, nil
}

func (e *Engine) waitingForInteractionLocked(sessionID, turnID string) bool {
	for _, approval := range e.approvals {
		if approval.req.SessionID == sessionID && approval.req.TurnID == turnID {
			return true
		}
	}
	for _, request := range e.inputRequests {
		if request.SessionID == sessionID && request.TurnID == turnID {
			settleUserInputWait(request, time.Now())
			if request.Status == "waiting" {
				return true
			}
		}
	}
	return false
}

func (e *Engine) steer(ctx context.Context, in SteerInput, waitingAnswer bool) (*SteerResult, error) {
	in.SessionID = strings.TrimSpace(in.SessionID)
	in.TurnID = strings.TrimSpace(in.TurnID)
	in.ClientMessageID = strings.TrimSpace(in.ClientMessageID)
	in.Parts = store.UserInputParts(in.Text, in.Parts)
	if in.SessionID == "" || in.TurnID == "" || in.ClientMessageID == "" || len(in.Parts) == 0 {
		return nil, ErrEmptyInput
	}
	active, err := e.lockSteerTarget(ctx, in.SessionID, in.TurnID, waitingAnswer)
	if err != nil {
		return nil, err
	}
	res, err := e.store.AppendTurnSteer(ctx, store.AppendTurnSteerInput{
		SessionID:       in.SessionID,
		TurnID:          in.TurnID,
		UserMessageID:   store.NewID("msg"),
		ClientMessageID: in.ClientMessageID,
		UserText:        in.Text,
		UserParts:       in.Parts,
	})
	if errors.Is(err, store.ErrNotFound) {
		active.mu.Unlock()
		return nil, ErrTurnNotActive
	}
	if err != nil {
		active.mu.Unlock()
		return nil, err
	}
	if !res.Duplicate {
		active.pendingSteers = append(active.pendingSteers, pendingSteer{
			messageID: res.UserMessage.ID,
			event:     res.Event,
		})
		if active.acceptingSteers {
			active.notifySteer()
		}
	}
	active.mu.Unlock()

	return &SteerResult{
		Duplicate:     res.Duplicate,
		TurnID:        in.TurnID,
		UserMessageID: res.UserMessage.ID,
	}, nil
}

func (e *Engine) SteerQueuedInput(ctx context.Context, sessionID, turnID, clientMessageID string) (*SteerResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	turnID = strings.TrimSpace(turnID)
	clientMessageID = strings.TrimSpace(clientMessageID)
	if sessionID == "" || turnID == "" || clientMessageID == "" {
		return nil, ErrEmptyInput
	}
	active, err := e.lockSteerTarget(ctx, sessionID, turnID, false)
	if err != nil {
		return nil, err
	}
	res, err := e.store.SteerQueuedInput(ctx, store.SteerQueuedInputInput{
		SessionID:       sessionID,
		TurnID:          turnID,
		ClientMessageID: clientMessageID,
		UserMessageID:   store.NewID("msg"),
	})
	if errors.Is(err, store.ErrNotFound) {
		active.mu.Unlock()
		return nil, ErrTurnNotActive
	}
	if err != nil {
		active.mu.Unlock()
		return nil, err
	}
	if !res.Duplicate {
		active.pendingSteers = append(active.pendingSteers, pendingSteer{
			messageID: res.UserMessage.ID,
			event:     res.SteeredEvent,
		})
		active.notifySteer()
	}
	active.mu.Unlock()

	e.takeQueuedRuntime(sessionID, clientMessageID)
	return &SteerResult{
		Duplicate:     res.Duplicate,
		TurnID:        turnID,
		UserMessageID: res.UserMessage.ID,
	}, nil
}

// Wait 等待所有进行中的 turn 收尾,服务优雅退出。
func (e *Engine) Wait() { e.wg.Wait() }

// Register before releasing mu so Stop cannot pass a committed turn before
// Wait accounts for it, including provider resolution after queue promotion.
func (e *Engine) registerModelTurnLocked(sessionID, turnID, providerName, runtimeID string) (context.Context, *activeTurn) {
	ctx, cancel := context.WithCancel(plugin.WithRuntimeID(context.Background(), runtimeID))
	active := newActiveTurn(turnID, cancel)
	if acp.IsProvider(providerName) {
		active.agentProvider = providerName
		active.stopAcceptingSteers()
	}
	e.running[sessionID] = active
	e.wg.Add(1)
	return ctx, active
}

// WaitSession waits for this session's current foreground tool work and
// canonical turn finalization. Callers must close admission before using it
// as a resource cleanup barrier; it does not wait for later turns or other
// sessions. Cancellation alone does not join a synchronous tool invocation.
func (e *Engine) WaitSession(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	active := e.running[sessionID]
	e.mu.Unlock()
	if active == nil {
		return ctx.Err()
	}
	select {
	case <-active.done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) runTurn(ctx context.Context, sessionID, turnID string, resolved *resolvedModel, client provider.Client, active *activeTurn) {
	defer e.wg.Done()
	ctx = context.WithValue(ctx, parentTurnModelKey{}, resolved)
	if resolved.execution != nil {
		flow := &orchestration{active: active, model: resolved.execution, shared: resolved.sharesExecutionContext()}
		if flow.shared {
			flow.client = client
		}
		ctx = context.WithValue(ctx, orchestrationKey{}, flow)
		defer func() {
			if flow.executor != nil && !flow.shared {
				flow.executor.closeExecutor(e)
			}
		}()
	}

	var parts turnPartAccumulator
	var status store.TurnStatus
	var errMsg string
	var mode store.AgentMode
	// Create a private working directory only for an admitted turn. Rejected
	// or deduplicated dispatches must not leave a directory for a phantom child.
	local := resolved.config.LocalAgent
	if local == nil && resolved.execution != nil {
		local = resolved.execution.Config.LocalAgent
	}
	if local != nil && local.CWD == e.localWorkspace(sessionID) {
		if err := e.prepareLocalWorkspace(ctx, sessionID, turnID, resolved.mode); err != nil {
			e.finishTurn(sessionID, turnID, resolved.mode, store.TurnFailed, err.Error(), nil)
			return
		}
	}
	if acp.IsProvider(resolved.providerName) {
		status, errMsg, mode = e.runHostedTurn(ctx, hostedTurn{sessionID, turnID, resolved, &parts, active})
	} else {
		status, errMsg, mode = e.streamTurn(ctx, sessionID, turnID, resolved, client, &parts, active)
	}
	active.stopAcceptingSteers()
	interruptedOutputCommitted := false
	if steers := active.consumeSteers(); len(steers) > 0 {
		interruptedOutputCommitted = status != store.TurnCompleted && len(parts.UncommittedParts()) > 0
		if err := e.commitTurnPartsWithStatus(turnID, &parts, true, interruptedOutputCommitted, nil); err != nil {
			status = store.TurnFailed
			errMsg = fmt.Sprintf("append output before steer: %v", err)
		} else if err := e.applyTurnSteers(turnID, steers); err != nil {
			status = store.TurnFailed
			errMsg = fmt.Sprintf("apply steer before finish: %v", err)
		}
	}
	e.finishTurnWithInterrupted(sessionID, turnID, mode, status, errMsg, parts.UncommittedParts(), interruptedOutputCommitted)
}

func (e *Engine) finishTurn(sessionID, turnID string, mode store.AgentMode, status store.TurnStatus, errMsg string, assistantParts []store.ContentPart) {
	e.finishTurnWithInterrupted(sessionID, turnID, mode, status, errMsg, assistantParts, false)
}

func (e *Engine) finishTurnWithInterrupted(
	sessionID, turnID string,
	mode store.AgentMode,
	status store.TurnStatus,
	errMsg string,
	assistantParts []store.ContentPart,
	interruptedOutputCommitted bool,
) {
	err := e.finishTurnState(sessionID, turnID, mode, status, errMsg, assistantParts, interruptedOutputCommitted)
	if err != nil {
		// session 在 turn 进行中被删除:turn 已随级联删除消失,收尾无处可写,
		// 静默(删除路径已 cancel 本 turn,见 api deleteSession)。
		if errors.Is(err, store.ErrNotFound) {
			slog.Debug("engine: finish turn skipped, session/turn gone", "turnID", turnID)
			return
		}
		slog.Error("engine: finish turn", "turnID", turnID, "err", err)
		return
	}

	if e.auxCtx.Err() != nil {
		return
	}
	e.TryDrainQueued(sessionID)
	e.childTurnFinished(sessionID, status)
	e.wakeForAssistantTasks()
	if status == store.TurnCompleted {
		e.scheduleAutoCompact(sessionID)
	}
}

// finishTurnState persists a turn and releases its execution resources. It does
// not start a provider request or schedule automatic context compaction.
func (e *Engine) finishTurnState(sessionID, turnID string, mode store.AgentMode, status store.TurnStatus, errMsg string, assistantParts []store.ContentPart, interruptedOutputCommitted bool) error {
	in := store.FinishTurnInput{TurnID: turnID, Status: status, Mode: mode, Error: errMsg}
	if runner, ok := e.tools.(interface {
		FinishForegroundCommands(string, string, string) error
	}); ok {
		reason := "turn_finished"
		if status == store.TurnCancelled {
			reason = "cancelled"
		}
		if err := runner.FinishForegroundCommands(sessionID, turnID, reason); err != nil {
			slog.Warn("engine: finish foreground commands failed", "turnID", turnID, "err", err)
		}
	}
	if e.turnFiles != nil {
		changes, err := e.turnFiles.Finish(turnID)
		if err != nil {
			slog.Warn("engine: collect turn file changes failed", "turnID", turnID, "err", err)
		} else {
			in.FileChanges = changes
		}
	}
	if len(assistantParts) > 0 {
		in.AssistantParts = assistantParts
	}
	if status != store.TurnCompleted && (len(assistantParts) > 0 || interruptedOutputCommitted) {
		// 半截输出保留为 canonical message 并标记 interrupted
		// (docs/technology-decisions.md 第 14 节的当前倾向)。
		in.Interrupted = true
	}
	// Clear the registered turn before another admission can observe the
	// finished canonical state and replace its completion signal.
	e.mu.Lock()
	_, err := e.store.FinishTurn(context.Background(), in)
	e.clearRunningLocked(sessionID, turnID)
	e.mu.Unlock()
	return err
}

func (e *Engine) clearRunning(sessionID, turnID string) {
	e.mu.Lock()
	e.clearRunningLocked(sessionID, turnID)
	e.mu.Unlock()
}

func (e *Engine) clearRunningLocked(sessionID, turnID string) {
	if active := e.running[sessionID]; active != nil && active.turnID == turnID {
		delete(e.running, sessionID)
		for id, request := range e.inputRequests {
			if request.SessionID == sessionID && request.TurnID == turnID {
				delete(e.inputRequests, id)
			}
		}
		close(active.done)
	}
	if _, exists := e.turnProjectAccess[turnID]; exists {
		delete(e.turnProjectAccess, turnID)
		e.hub.Publish(event.Event{Kind: event.SessionDirectoriesChanged, SessionID: sessionID})
	}
}

func (e *Engine) TryDrainQueued(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || e.auxCtx.Err() != nil {
		return
	}
	e.collaborationMu.Lock()
	res, active, turnCtx := e.promoteQueuedForRun(sessionID)
	e.collaborationMu.Unlock()
	if res == nil {
		return
	}

	// runTurn takes over this registration on success.
	fail := func(detail string) {
		defer e.wg.Done()
		if e.auxCtx.Err() != nil {
			e.finishTurn(sessionID, res.Turn.ID, res.Turn.Mode, store.TurnCancelled, "", nil)
			return
		}
		e.finishTurn(sessionID, res.Turn.ID, res.Turn.Mode, store.TurnFailed, detail, nil)
	}
	var snapshot turnModelConfig
	if len(res.Input.ModelConfig) > 0 {
		if err := json.Unmarshal(res.Input.ModelConfig, &snapshot); err != nil {
			fail(fmt.Sprintf("model config: %v", err))
			return
		}
	}
	cfg := snapshot.ModelConfig
	if acp.IsProvider(res.Input.Provider) {
		adapter, err := e.agentAdapter(res.Input.Provider)
		if err != nil {
			fail(err.Error())
			return
		}
		resolved := &resolvedModel{providerName: res.Input.Provider, model: res.Input.Model, mode: res.Input.Mode, protocol: adapter.protocol, config: cfg, configJSON: res.Input.ModelConfig, execution: snapshot.Execution}
		go e.runTurn(turnCtx, sessionID, res.Turn.ID, resolved, nil, active)
		return
	}
	client, err := e.resolver.Resolve(turnCtx, res.Input.Provider)
	if err != nil {
		fail(fmt.Sprintf("%v: %v", ErrProviderConfig, err))
		return
	}
	profile, err := e.config.GetProviderProfile(turnCtx, res.Input.Provider)
	if err != nil {
		fail(fmt.Sprintf("%v: %v", ErrProviderConfig, err))
		return
	}
	resolved := &resolvedModel{
		execution:     snapshot.Execution,
		providerName:  res.Input.Provider,
		providerBrand: profile.Brand,
		protocol:      profile.Protocol,
		model:         res.Input.Model,
		config:        cfg,
		configJSON:    append(json.RawMessage(nil), res.Input.ModelConfig...),
		mode:          res.Input.Mode,
	}
	if resolved.mode == "" {
		resolved.mode = store.ModeChat
	} else {
		resolved.mode = store.NormalizeAgentMode(resolved.mode)
		if resolved.mode == "" {
			resolved.mode = store.ModeChat
		}
	}
	go e.runTurn(turnCtx, sessionID, res.Turn.ID, resolved, client, active)
}

func (e *Engine) streamTurn(ctx context.Context, sessionID, turnID string, resolved *resolvedModel, client provider.Client, parts *turnPartAccumulator, active *activeTurn) (store.TurnStatus, string, store.AgentMode) {
	currentMode := resolved.mode
	currentMode = store.NormalizeAgentMode(currentMode)
	if currentMode == "" {
		currentMode = store.ModeChat
	}
	// A store call or child wait interrupted by this turn's cancellation is a
	// cancel, not a failure.
	failed := func(detail string) (store.TurnStatus, string, store.AgentMode) {
		if ctx.Err() != nil {
			return store.TurnCancelled, "", currentMode
		}
		return store.TurnFailed, detail, currentMode
	}
	if _, err := e.collectWorkResults(ctx, sessionID); err != nil {
		return failed(collaborationContextError(err))
	}
	baseReq, err := e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
	if err != nil {
		return failed(fmt.Sprintf("build context: %v", err))
	}

	var repeatedFailures repeatedToolFailures
	var continuations []provider.Continuation
	flow := currentOrchestration(ctx)
	providerCallIndex := 0
	coolingChecked := false
	for {
		// Inputs can arrive while the preceding context compaction is running.
		// Apply them before rebuilding or issuing another provider request.
		if steers := active.consumeSteers(); len(steers) > 0 {
			repeatedFailures.reset()
			if err := e.commitTurnParts(turnID, parts, true); err != nil {
				return store.TurnFailed, fmt.Sprintf("append output before context check: %v", err), currentMode
			}
			if err := e.applyTurnSteers(turnID, steers); err != nil {
				return store.TurnFailed, fmt.Sprintf("apply steer before context check: %v", err), currentMode
			}
			parts.Reset()
			continuations = nil
			baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
			if err != nil {
				return failed(fmt.Sprintf("build context: %v", err))
			}
		}
		req := baseReq
		if reminder := repeatedFailures.reminder(); reminder != "" {
			req.System += "\n\n" + reminder
		}
		// Leases can be granted or revoked between tool calls without changing
		// mode or canonical history. Refresh from execution authority each time.
		if err := e.appendDirectoryAccess(ctx, sessionID, turnID, currentMode, &req); err != nil {
			return failed(fmt.Sprintf("build temporary access context: %v", err))
		}
		req.Messages = requestMessagesWithTurnParts(baseReq.Messages, parts.Parts(), continuations, sessionID, turnID, e.attachmentHome, resolved.config, tool.HasDefinition(req.Tools, tool.HistoryGetMessage))
		req, err = e.builder.ResolveSkillReferences(ctx, sessionID, string(currentMode), req)
		if err != nil {
			return store.TurnFailed, fmt.Sprintf("resolve skill references: %v", err), currentMode
		}
		allowCooling := !coolingChecked
		coolingChecked = true
		compacted, compactErr := e.prepareContextRequest(ctx, sessionID, turnID, resolved, currentMode, &req, allowCooling)
		if errors.Is(compactErr, store.ErrHistoryChanged) {
			// Rebuild from the committed snapshot just like a successful
			// context change; keeping the accumulator would duplicate it.
			compacted, compactErr = true, nil
		}
		if compactErr != nil {
			if ctx.Err() != nil {
				return store.TurnCancelled, "", currentMode
			}
			return store.TurnFailed, fmt.Sprintf("prepare context: %v", compactErr), currentMode
		}
		if compacted {
			// All prior parts were committed before this safe boundary. Rebuild
			// from canonical history so removed prefixes and native continuations
			// cannot be reintroduced by the current-turn accumulator.
			parts.Reset()
			continuations = nil
			baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
			if err != nil {
				return store.TurnFailed, fmt.Sprintf("build compacted context: %v", err), currentMode
			}
			continue
		}
		requestLogger := slog.With("requestKind", "tool_loop", "sessionID", sessionID, "turnID", turnID,
			"provider", resolved.providerName, "model", resolved.model, "providerCallIndex", providerCallIndex)
		outputStart := len(parts.parts)
		parts.BeginProviderCall(providerCallIndex)
		providerCallIndex++
		estimate, err := contextbuilder.EstimateRequest(req, resolved.protocol)
		if err != nil {
			return failed(fmt.Sprintf("estimate context: %v", err))
		}
		estimatedInputTokens := estimate.Total()
		// Scope diagnostics to this tool-loop request. Compaction and titling
		// retain their own contexts, without inheriting this call's attribution.
		requestCtx := provider.WithRequestLogger(ctx, requestLogger)
		ch, err := client.Stream(requestCtx, req)
		if err != nil {
			if e.auxCtx.Err() != nil && ctx.Err() != nil {
				return store.TurnCancelled, "", currentMode
			}
			requestLogger.WarnContext(ctx, "engine: tool-loop provider request failed", providerErrorLogAttrs(err)...)
			return store.TurnFailed, fmt.Sprintf("provider: %v", err), currentMode
		}
		finish, status, errMsg, continuation := e.consumeStream(
			ctx,
			sessionID,
			turnID,
			resolved.providerName,
			resolved.model,
			estimatedInputTokens,
			ch,
			parts,
			requestLogger,
		)
		if status != store.TurnRunning {
			return status, errMsg, currentMode
		}
		if continuation != nil {
			continuations = append(continuations, *continuation)
		}
		providerState := storeProviderState(resolved, continuation)
		// UI suggestions and topic markers are terminal side effects. Persist their results
		// for the next user request, but do not spend a model request acknowledging it.
		// Reasoning, whitespace, or text from an earlier provider call is not an answer.
		if finish == provider.FinishToolCalls && parts.providerText &&
			onlyTurnMetadataCalls(parts.PendingToolCalls(), baseReq.Tools) {
			if err := e.commitTurnPartsWithProviderState(turnID, parts, providerState); err != nil {
				return store.TurnFailed, fmt.Sprintf("append output: %v", err), currentMode
			}
			status, msg, _, _ := e.executePendingTools(ctx, sessionID, turnID, currentMode, baseReq.Tools, parts)
			if status != store.TurnRunning {
				return status, msg, currentMode
			}
			providerState = nil // Already persisted with the native tool call.
			finish = provider.FinishStop
		}
		if finish == provider.FinishLength {
			// Let turn finalization save the partial output with Interrupted=true,
			// just as it does for a provider OutputLimitError.
			return failed("output_limit_exceeded: Model output was interrupted by the output limit. Saved output and completed tool results were kept. Retry to continue from them.")
		}
		if finish == "" || finish == provider.FinishStop {
			if err := e.commitTurnPartsWithProviderState(turnID, parts, providerState); err != nil {
				return store.TurnFailed, fmt.Sprintf("append output: %v", err), currentMode
			}
			if err := e.waitForChildren(ctx, sessionID); err != nil {
				return failed(collaborationContextError(err))
			}
			if collected, err := e.collectWorkResults(ctx, sessionID); err != nil {
				return failed(collaborationContextError(err))
			} else if collected {
				repeatedFailures.reset()
				parts.Reset()
				continuations = nil
				baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
				if err != nil {
					return failed(fmt.Sprintf("build context: %v", err))
				}
				continue
			}
			if steers := active.consumeSteersOrSeal(); len(steers) > 0 {
				repeatedFailures.reset()
				if err := e.applyTurnSteers(turnID, steers); err != nil {
					return store.TurnFailed, fmt.Sprintf("apply steer: %v", err), currentMode
				}
				parts.Reset()
				continuations = nil
				baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
				if err != nil {
					return failed(fmt.Sprintf("build context: %v", err))
				}
				continue
			}
			return store.TurnCompleted, "", currentMode
		}
		if finish != provider.FinishToolCalls {
			return store.TurnFailed, fmt.Sprintf("unsupported finish reason: %s", finish), currentMode
		}
		if len(baseReq.Tools) == 0 {
			return store.TurnFailed, "provider requested tool calls but no tools are available", currentMode
		}
		if err := e.commitTurnPartsWithProviderState(turnID, parts, providerState); err != nil {
			return store.TurnFailed, fmt.Sprintf("append output: %v", err), currentMode
		}
		calls := parts.PendingToolCalls()
		resultOffset := len(parts.parts)
		sharedPlan := flow != nil && flow.shared && len(calls) == 1 && calls[0].Name == handoffExecutionTool
		if sharedPlan {
			call := calls[0]
			call.SessionID, call.TurnID = sessionID, turnID
			flow.startSharedPlan(req, call, parts.PartsRange(outputStart, resultOffset), continuation, e.attachmentHome)
		}
		status, msg, nextMode, changed := e.executePendingTools(ctx, sessionID, turnID, currentMode, baseReq.Tools, parts)
		if status != store.TurnRunning {
			return status, msg, currentMode
		}
		repeated := repeatedFailures.observe(calls, parts.parts[resultOffset:])
		if changed {
			currentMode = nextMode
		}
		if steers := active.consumeSteers(); len(steers) > 0 {
			repeatedFailures.reset()
			if err := e.commitTurnParts(turnID, parts, true); err != nil {
				return store.TurnFailed, fmt.Sprintf("append output: %v", err), currentMode
			}
			if err := e.applyTurnSteers(turnID, steers); err != nil {
				return store.TurnFailed, fmt.Sprintf("apply steer: %v", err), currentMode
			}
			parts.Reset()
			continuations = nil
			baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
			if err != nil {
				return failed(fmt.Sprintf("build context: %v", err))
			}
			continue
		}
		if collected, err := e.collectWorkResults(ctx, sessionID); err != nil {
			return failed(collaborationContextError(err))
		} else if collected {
			repeatedFailures.reset()
			parts.Reset()
			continuations = nil
			baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
			if err != nil {
				return failed(fmt.Sprintf("build context: %v", err))
			}
			continue
		}
		if repeated {
			return failed("repeated_tool_failure: The tool calls failed four times without progress. Inspect the saved results and change the approach before retrying.")
		}
		if changed {
			messages := baseReq.Messages
			if sharedPlan {
				// The shared prefix already contains the planner's output, the
				// plan and all execution steps. Start a fresh accumulator for review.
				messages = flow.sharedReview(parts.parts[resultOffset])
				parts.Reset()
				continuations = nil
			}
			baseReq, err = e.buildProviderRequest(ctx, sessionID, resolved, currentMode)
			if err != nil {
				return failed(fmt.Sprintf("build context: %v", err))
			}
			baseReq.Messages = messages
		}
	}
}

func (e *Engine) applyTurnSteers(turnID string, steers []pendingSteer) error {
	messageIDs := make([]string, 0, len(steers))
	events := make([]*event.Event, 0, len(steers))
	for _, steer := range steers {
		messageIDs = append(messageIDs, steer.messageID)
		events = append(events, steer.event)
	}
	if err := e.store.ApplyTurnSteers(context.Background(), store.ApplyTurnSteersInput{
		TurnID:     turnID,
		MessageIDs: messageIDs,
		Events:     events,
	}); err != nil {
		return err
	}
	return nil
}

func storeProviderState(resolved *resolvedModel, continuation *provider.Continuation) *store.ProviderState {
	if resolved == nil || continuation == nil {
		return nil
	}
	state := &store.ProviderState{
		Provider: strings.TrimSpace(resolved.providerName),
		Model:    strings.TrimSpace(resolved.model),
		Kind:     strings.TrimSpace(continuation.Kind),
		Data:     append(json.RawMessage(nil), continuation.Data...),
	}
	if !store.ValidProviderState(state) {
		return nil
	}
	return state
}

func (e *Engine) commitTurnParts(turnID string, parts *turnPartAccumulator, includeLast bool) error {
	return e.commitTurnPartsWithStatus(turnID, parts, includeLast, false, nil)
}

func (e *Engine) commitTurnPartsWithProviderState(turnID string, parts *turnPartAccumulator, state *store.ProviderState) error {
	return e.commitTurnPartsWithStatus(turnID, parts, true, false, state)
}

func (e *Engine) commitTurnPartsWithStatus(
	turnID string,
	parts *turnPartAccumulator,
	includeLast, interrupted bool,
	state *store.ProviderState,
) error {
	upto := len(parts.parts)
	if !includeLast && upto > parts.committedParts {
		upto--
	}
	if upto <= parts.committedParts && !store.ValidProviderState(state) {
		return nil
	}
	commitParts := parts.PartsRange(parts.committedParts, upto)
	if _, err := e.store.AppendTurnOutput(context.Background(), store.AppendTurnOutputInput{
		Execution:     parts.execution != nil,
		TurnID:        turnID,
		Parts:         commitParts,
		ProviderState: store.CloneProviderState(state),
		Interrupted:   interrupted,
	}); err != nil {
		return err
	}
	parts.committedParts = upto
	return nil
}

func (e *Engine) buildProviderRequest(ctx context.Context, sessionID string, resolved *resolvedModel, mode store.AgentMode) (provider.Request, error) {
	return e.buildRoleRequest(ctx, sessionID, resolved, mode, resolved.execution != nil)
}

func (e *Engine) buildRoleRequest(ctx context.Context, sessionID string, resolved *resolvedModel, mode store.AgentMode, planning bool) (provider.Request, error) {
	var defs []provider.ToolDef
	if modelSupportsTools(resolved.config) {
		var err error
		defs, err = e.toolDefinitions(ctx, sessionID, mode)
		if err != nil {
			return provider.Request{}, err
		}
	}
	if planning {
		defs = planningTools(ctx, defs)
	}
	req, err := e.builder.BuildForProviderWithTools(
		ctx,
		sessionID,
		resolved.providerName,
		resolved.model,
		string(mode),
		defs,
		resolved.config,
	)
	if err != nil {
		return provider.Request{}, err
	}
	req.Config = resolved.config
	req.Tools = defs
	if planning {
		req.System += currentOrchestration(ctx).state().leadInstruction()
	}
	return req, nil
}

func (e *Engine) toolDefinitions(ctx context.Context, sessionID string, mode store.AgentMode) ([]provider.ToolDef, error) {
	return e.sessionToolDefinitions(ctx, sessionID, mode, false)
}

// Previewing capture for a voice call does not load or activate the plugin.
// A requested shot will still have to load it and pass ordinary authorization.
func (e *Engine) sessionToolDefinitions(ctx context.Context, sessionID string, mode store.AgentMode, previewCapture bool) ([]provider.ToolDef, error) {
	if e.plugins == nil {
		var defs []provider.ToolDef
		if e.tools != nil {
			runnerDefs, err := e.tools.Definitions(ctx, sessionID)
			if err != nil {
				return nil, fmt.Errorf("list tools: %w", err)
			}
			defs = runnerDefs
		}
		defs, err := e.scheduledToolDefinitions(ctx, sessionID, defs)
		if err != nil {
			return nil, err
		}
		defs, err = e.assistantToolDefinitions(ctx, sessionID, defs)
		if err != nil {
			return nil, err
		}
		return tool.CoreDefinitionsForMode(mode, defs), nil
	}
	pluginStates, err := e.sessionPluginStates(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if previewCapture {
		state := pluginStates[plugin.BuiltinCaptureID]
		state.loaded = true
		pluginStates[plugin.BuiltinCaptureID] = state
	}
	callableIDs := callablePluginIDs(pluginStates, mode)
	var defs []provider.ToolDef
	if e.tools != nil {
		var runnerDefs []provider.ToolDef
		if scoped, ok := e.tools.(tool.PluginScopedDefinitionRunner); ok {
			runnerDefs, err = scoped.DefinitionsForPlugins(ctx, sessionID, callableIDs)
		} else {
			runnerDefs, err = e.tools.Definitions(ctx, sessionID)
		}
		if err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		defs = runnerDefs
	}
	defs, err = e.scheduledToolDefinitions(ctx, sessionID, defs)
	if err != nil {
		return nil, err
	}
	defs, err = e.assistantToolDefinitions(ctx, sessionID, defs)
	if err != nil {
		return nil, err
	}
	runnerDefs := defs
	defs = tool.StudioDefinitions()
	for _, def := range runnerDefs {
		if !tool.IsSubtaskTool(def.Name) && !tool.IsStudioTool(def.Name) {
			defs = append(defs, def)
		}
	}
	if owner, err := e.store.ParentSessionID(ctx, sessionID); err != nil {
		return nil, err
	} else if owner == "" {
		defs = append(defs, tool.SubtaskDefinitions()...)
	}
	coreDefs := make([]provider.ToolDef, 0, len(defs))
	pluginDefs := make([]provider.ToolDef, 0)
	for _, def := range defs {
		pluginID, pluginTool := tool.BuiltinPluginIDForTool(def.Name)
		if pluginTool {
			if pluginDefinitionCallable(pluginStates[pluginID], mode) && tool.ToolDefAllowedForMode(mode, def) {
				pluginDefs = append(pluginDefs, def)
			}
			continue
		}
		if def.PluginID != "" {
			if pluginDefinitionCallable(pluginStates[def.PluginID], mode) && tool.ToolDefAllowedForMode(mode, def) {
				pluginDefs = append(pluginDefs, def)
			}
			continue
		}
		if tool.IsPluginAPITool(def.Name) {
			if pluginAPIToolCallable(def.Name, pluginStates, mode) && tool.ToolDefAllowedForMode(mode, def) {
				pluginDefs = append(pluginDefs, def)
			}
			continue
		}
		coreDefs = append(coreDefs, def)
	}
	out := tool.CoreDefinitionsForMode(mode, coreDefs)
	out = append(out, tool.PluginLoadDefinition())
	if loadedIDs := loadedSessionPluginIDs(pluginStates); len(loadedIDs) > 0 {
		out = append(out, tool.PluginUnloadDefinition(loadedIDs))
	}
	sort.Slice(pluginDefs, func(i, j int) bool { return pluginDefs[i].Name < pluginDefs[j].Name })
	out = append(out, pluginDefs...)
	return out, nil
}

func callablePluginIDs(states map[string]sessionPluginState, mode store.AgentMode) []string {
	ids := make([]string, 0, len(states))
	for id, state := range states {
		if pluginDefinitionCallable(state, mode) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func loadedSessionPluginIDs(states map[string]sessionPluginState) []string {
	ids := make([]string, 0, len(states))
	for id, state := range states {
		if state.loaded {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func pluginDefinitionCallable(state sessionPluginState, mode store.AgentMode) bool {
	return state.definition != nil && state.definition.Enabled && state.loaded && store.AgentModeRank(mode) >= store.AgentModeRank(requiredPluginMode(state.definition))
}

func pluginAPIToolCallable(name string, states map[string]sessionPluginState, mode store.AgentMode) bool {
	kind := tool.PluginAPIEndpointKind(name)
	for _, state := range states {
		if !pluginDefinitionCallable(state, mode) {
			continue
		}
		for _, endpoint := range state.definition.Endpoints {
			if endpoint.Kind == kind {
				return true
			}
		}
	}
	return false
}

type sessionPluginState struct {
	definition *plugin.Definition
	loaded     bool
}

func (e *Engine) sessionPluginStates(ctx context.Context, sessionID string) (map[string]sessionPluginState, error) {
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	definitions, err := e.plugins.ListDefinitions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list plugins: %w", err)
	}
	loaded := make(map[string]bool, len(sess.LoadedPluginIDs))
	for _, id := range sess.LoadedPluginIDs {
		loaded[id] = true
	}
	out := make(map[string]sessionPluginState, len(definitions))
	for _, definition := range definitions {
		if definition == nil || strings.TrimSpace(definition.ID) == "" {
			continue
		}
		out[definition.ID] = sessionPluginState{definition: definition, loaded: loaded[definition.ID]}
	}
	return out, nil
}

func requiredPluginMode(definition *plugin.Definition) store.AgentMode {
	if definition == nil {
		return store.ModeWork
	}
	mode := store.NormalizeAgentMode(store.AgentMode(definition.RequiredMode))
	if !store.ValidAgentMode(mode) {
		return store.ModeWork
	}
	return mode
}

func modelSupportsTools(cfg provider.ModelConfig) bool {
	return cfg.Capabilities == nil || cfg.Capabilities.Tools
}

func (e *Engine) consumeStream(
	ctx context.Context,
	sessionID, turnID, providerName, model string,
	estimatedInputTokens int,
	ch <-chan provider.Chunk,
	parts *turnPartAccumulator,
	logger *slog.Logger,
) (finish provider.FinishReason, status store.TurnStatus, errMsg string, continuation *provider.Continuation) {
	coalescer := newStreamEventCoalescer(e.hub)
	defer coalescer.Flush()
	var usage provider.UsageInfo
	usageSeen := false
	terminal := "missing_terminal"
	var streamErr error
	defer func() {
		if usageSeen || terminal == "done" {
			// A completed request with no report still counts as a request.
			usageTurnID := ""
			if usageSeen {
				usageTurnID = turnID
			}
			e.recordUsage(context.WithoutCancel(ctx), sessionID, usageTurnID, providerName, model, estimatedInputTokens, usage, 1)
		}
		attrs := []any{
			"terminal", terminal, "finishReason", finish,
			"usageSeen", usageSeen, "estimatedInputTokens", estimatedInputTokens,
			"inputUncachedTokens", usage.InputUncachedTokens, "inputCachedTokens", usage.InputCachedTokens,
			"cacheCreationTokens", usage.CacheCreationTokens, "outputContentTokens", usage.OutputContentTokens,
			"outputReasoningTokens", usage.OutputReasoningTokens,
		}
		if streamErr != nil {
			attrs = append(attrs, providerErrorLogAttrs(streamErr)...)
		}
		logger.InfoContext(ctx, "engine: tool-loop provider stream finished", attrs...)
		logProviderToolArguments(ctx, logger, parts)
	}()

	for {
		select {
		case <-ctx.Done():
			terminal, streamErr = "cancelled", ctx.Err()
			return "", store.TurnCancelled, "", nil
		case <-coalescer.C():
			coalescer.Flush()
		case chunk, ok := <-ch:
			if !ok {
				// provider 违反契约提前关 channel:cancel 中的截断仍按 cancelled 收尾,
				// 避免用户主动停止被记成 failed。
				if ctx.Err() != nil {
					terminal, streamErr = "cancelled", ctx.Err()
					return "", store.TurnCancelled, "", nil
				}
				return "", store.TurnFailed, "provider stream ended without terminal chunk", nil
			}
			if chunk.Continuation != nil {
				cp := *chunk.Continuation
				cp.Data = append(json.RawMessage(nil), chunk.Continuation.Data...)
				continuation = &cp
			}
			switch {
			case chunk.Err != nil:
				terminal, streamErr = "provider_error", chunk.Err
				if errors.Is(chunk.Err, context.Canceled) {
					terminal = "cancelled"
					return "", store.TurnCancelled, "", nil
				}
				errText := chunk.Err.Error()
				var outputLimit *provider.OutputLimitError
				if errors.As(chunk.Err, &outputLimit) {
					errText = "output_limit_exceeded: " + errText
				}
				return "", store.TurnFailed, errText, nil
			case chunk.Usage != nil:
				mergeUsageInfo(&usage, *chunk.Usage)
				usageSeen = true
			case chunk.Done:
				terminal = "done"
				return chunk.Finish, store.TurnRunning, "", continuation
			case chunk.Tool != nil:
				callID, name, argsDelta := parts.AppendTool(*chunk.Tool)
				if err := e.commitTurnParts(turnID, parts, false); err != nil {
					terminal, streamErr = "persistence_error", err
					return "", store.TurnFailed, fmt.Sprintf("append output: %v", err), nil
				}
				coalescer.Push(event.Event{
					SessionID: sessionID,
					Kind:      event.TurnTool,
					TurnID:    turnID,
					CallID:    callID,
					Name:      name,
					Phase:     "streaming_args",
					ArgsDelta: argsDelta,
				})
			case chunk.Delta != "":
				part := chunk.Part
				if part == "" {
					part = provider.PartText
				}
				if parts.execution != nil {
					// Only tool calls cross the executor boundary, including review.
					continue
				}
				if part != provider.PartText && part != provider.PartThought {
					continue
				}
				parts.AppendDelta(part, chunk.Delta)
				if err := e.commitTurnParts(turnID, parts, false); err != nil {
					terminal, streamErr = "persistence_error", err
					return "", store.TurnFailed, fmt.Sprintf("append output: %v", err), nil
				}
				coalescer.Push(event.Event{
					SessionID: sessionID,
					Kind:      event.TurnDelta,
					TurnID:    turnID,
					Part:      string(part),
					Delta:     chunk.Delta,
				})
			}
		}
	}
}

func mergeUsageInfo(dst *provider.UsageInfo, src provider.UsageInfo) {
	if src.Cost != nil {
		dst.Cost = src.Cost
	}
	if src.InputUncachedTokens != 0 {
		dst.InputUncachedTokens = src.InputUncachedTokens
	}
	if src.InputCachedTokens != 0 {
		dst.InputCachedTokens = src.InputCachedTokens
	}
	if src.CacheCreationTokens != 0 {
		dst.CacheCreationTokens = src.CacheCreationTokens
	}
	if src.OutputContentTokens != 0 {
		dst.OutputContentTokens = src.OutputContentTokens
	}
	if src.OutputReasoningTokens != 0 {
		dst.OutputReasoningTokens = src.OutputReasoningTokens
	}
}

func (e *Engine) recordUsage(
	ctx context.Context,
	sessionID, turnID, providerName, model string,
	estimatedInputTokens int,
	usage provider.UsageInfo,
	requestCount int,
) {
	if usage.Empty() && requestCount <= 0 {
		return
	}
	execution := activeExecution(ctx)
	if execution != nil && estimatedInputTokens > 0 {
		if actual := usage.InputUncachedTokens + usage.InputCachedTokens + usage.CacheCreationTokens; actual > 0 {
			execution.inputFactor = float64(actual) / float64(estimatedInputTokens)
		}
	}
	in := usageRecord(turnID, providerName, model, usage, requestCount)
	in.AccountingOnly = execution != nil && !execution.shared
	in.TurnRole = turnUsageRole(ctx)
	in.EstimatedInputTokens = estimatedInputTokens
	e.recordUsageInput(ctx, sessionID, in)
}

func turnUsageRole(ctx context.Context) store.TurnUsageRole {
	if currentOrchestration(ctx) == nil {
		return ""
	}
	if activeExecution(ctx) != nil {
		return store.TurnUsageExecutor
	}
	return store.TurnUsagePlanner
}

func usageRecord(turnID, providerName, model string, usage provider.UsageInfo, requestCount int) store.UsageRecordInput {
	return store.UsageRecordInput{
		TurnID:                turnID,
		Provider:              providerName,
		Model:                 model,
		RequestCount:          requestCount,
		InputUncachedTokens:   usage.InputUncachedTokens,
		InputCachedTokens:     usage.InputCachedTokens,
		CacheCreationTokens:   usage.CacheCreationTokens,
		OutputContentTokens:   usage.OutputContentTokens,
		OutputReasoningTokens: usage.OutputReasoningTokens,
	}
}

// Summaries and approval reviews use isolated contexts. Charge the session
// and turn without replacing the live prompt size or its calibration.
func (e *Engine) recordIsolatedUsage(ctx context.Context, sessionID, turnID string, model *resolvedModel, role store.TurnUsageRole, usage provider.UsageInfo) {
	in := usageRecord(turnID, model.providerName, model.model, usage, 1)
	in.AccountingOnly = true
	in.TurnRole = role
	e.recordUsageInput(context.WithoutCancel(ctx), sessionID, in)
}

func (e *Engine) recordUsageInput(ctx context.Context, sessionID string, in store.UsageRecordInput) {
	in.OccurredAt = time.Now()
	if _, err := e.store.RecordUsage(ctx, in); err != nil {
		slog.Warn("engine: record usage failed", "err", err)
	}
	if _, err := e.store.RecordSessionUsage(ctx, sessionID, in); err != nil {
		slog.Warn("engine: record session usage failed", "sessionID", sessionID, "err", err)
	}
}

type streamEventCoalescer struct {
	hub      *event.Hub
	pending  []event.Event
	timer    *time.Timer
	timerC   <-chan time.Time
	draining bool
}

func newStreamEventCoalescer(hub *event.Hub) *streamEventCoalescer {
	return &streamEventCoalescer{hub: hub}
}

func (c *streamEventCoalescer) C() <-chan time.Time {
	return c.timerC
}

func (c *streamEventCoalescer) Push(ev event.Event) {
	if len(c.pending) > 0 {
		last := c.pending[len(c.pending)-1]
		if merged, ok := mergeStreamEvents(last, ev); ok {
			c.pending[len(c.pending)-1] = merged
			c.schedule()
			return
		}
	}
	c.pending = append(c.pending, ev)
	c.schedule()
}

func (c *streamEventCoalescer) Flush() {
	c.stopTimer()
	if c.draining || len(c.pending) == 0 {
		return
	}
	c.draining = true
	events := c.pending
	c.pending = nil
	for _, ev := range events {
		c.hub.Publish(ev)
	}
	c.draining = false
}

func (c *streamEventCoalescer) schedule() {
	if c.timerC != nil {
		return
	}
	c.timer = time.NewTimer(streamEventCoalesceInterval)
	c.timerC = c.timer.C
}

func (c *streamEventCoalescer) stopTimer() {
	if c.timer == nil {
		return
	}
	if !c.timer.Stop() {
		select {
		case <-c.timer.C:
		default:
		}
	}
	c.timer = nil
	c.timerC = nil
}

func mergeStreamEvents(previous, next event.Event) (event.Event, bool) {
	if previous.Kind == event.TurnDelta &&
		next.Kind == event.TurnDelta &&
		previous.SessionID == next.SessionID &&
		previous.TurnID == next.TurnID &&
		previous.Part == next.Part {
		previous.Delta += next.Delta
		return previous, true
	}
	if previous.Kind == event.TurnTool &&
		next.Kind == event.TurnTool &&
		previous.SessionID == next.SessionID &&
		previous.TurnID == next.TurnID &&
		previous.CallID == next.CallID &&
		previous.Phase == "streaming_args" &&
		next.Phase == "streaming_args" {
		previous.ArgsDelta += next.ArgsDelta
		if previous.Name == "" {
			previous.Name = next.Name
		}
		return previous, true
	}
	return event.Event{}, false
}

func (e *Engine) executePendingTools(ctx context.Context, sessionID, turnID string, currentMode store.AgentMode, allowedTools []provider.ToolDef, parts *turnPartAccumulator) (store.TurnStatus, string, store.AgentMode, bool) {
	calls := parts.PendingToolCalls()
	flow := currentOrchestration(ctx)
	if len(calls) == 0 {
		return store.TurnFailed, "provider finished with tool_calls but emitted no complete tool call", currentMode, false
	}
	nextMode := currentMode
	modeChanged := false
	contextChanged := false
	before := flow.state()
	// Both transfers must stand alone. Reject the entire batch before any edit.
	mixedTransfer := flow != nil && len(calls) > 1 && slices.ContainsFunc(calls, func(c tool.Call) bool {
		return c.Name == handoffExecutionTool || c.Name == submitReviewTool
	})
	for index := 0; index < len(calls); {
		if ctx.Err() != nil {
			return store.TurnCancelled, "", nextMode, modeChanged
		}
		end := index
		for !mixedTransfer && end < len(calls) && end-index < maxParallelFileReads && parallelFileRead(calls[end], allowedTools) {
			end++
		}
		if end-index > 1 {
			if err := e.executeFileReads(ctx, sessionID, turnID, nextMode, allowedTools, parts, calls[index:end]); err != nil {
				return store.TurnFailed, fmt.Sprintf("append output: %v", err), nextMode, modeChanged
			}
			index = end
			continue
		}
		call := calls[index]
		index++
		call.SessionID = sessionID
		call.TurnID = turnID
		e.hub.Publish(event.Event{
			SessionID: sessionID,
			Kind:      event.TurnTool,
			TurnID:    turnID,
			CallID:    call.CallID,
			Name:      call.Name,
			Phase:     "running",
		})
		previousMode := nextMode
		var result tool.Result
		updatedMode, changed := nextMode, false
		switch {
		case mixedTransfer:
			result = tool.Result{Content: "No calls in this batch ran. Submit the plan or review in a separate call after all other tools finish."}
		case before.denied && (call.Name == handoffExecutionTool || isPlannerAction(call.Name)):
			result = tool.Result{Content: approvalDeclined}
		case parts.execution == nil && call.Name == handoffExecutionTool && !before.canHandoff():
			result = tool.Result{Content: noMoreHandoffs}
		case flow != nil && !tool.HasDefinition(allowedTools, call.Name):
			result = toolNotAllowedResult(call, nextMode)
		case flow != nil && parts.execution == nil && call.Name == handoffExecutionTool:
			result = e.handoffPlan(ctx, flow, call)
		case parts.execution != nil && flow.stopReason() != "":
			result = tool.Result{Content: flow.stopReason()}
		default:
			result, updatedMode, changed = e.dispatchToolCall(ctx, nextMode, allowedTools, parts.execution, call)
		}
		nextMode = updatedMode
		modeChanged = modeChanged || nextMode != previousMode
		contextChanged = contextChanged || changed
		call.Name = tool.NormalizeLegacyContentTool(call.Name)
		// Keep completed results even when the request was cancelled during execution.
		if err := e.completeToolCall(sessionID, turnID, allowedTools, parts, call, result); err != nil {
			return store.TurnFailed, fmt.Sprintf("append output: %v", err), nextMode, modeChanged
		}
		if ctx.Err() != nil {
			return store.TurnCancelled, "", nextMode, modeChanged
		}
	}
	if ctx.Err() != nil {
		return store.TurnCancelled, "", nextMode, modeChanged
	}
	// Refresh both the planner's tools and instructions on each role change.
	leadChanged := flow != nil && parts.execution == nil && flow.state() != before
	return store.TurnRunning, "", nextMode, modeChanged || contextChanged || leadChanged
}

// dispatchToolCall authorizes and routes one call using the definitions advertised
// for this request. Both model turns and direct MCP turns use this path.
func (e *Engine) dispatchToolCall(ctx context.Context, mode store.AgentMode, allowedTools []provider.ToolDef, execution *executionReport, call tool.Call) (result tool.Result, nextMode store.AgentMode, contextChanged bool) {
	sessionID, turnID := call.SessionID, call.TurnID
	nextMode = mode
	// Preserve the stored call/result identity while authorizing and executing
	// legacy calls against the canonical tool definition.
	storedName := call.Name
	call.Name = tool.NormalizeLegacyContentTool(call.Name)
	if tool.IsRequestCapability(call.Name) {
		call.Name = tool.RequestCapability
		var requestedMode store.AgentMode
		var changed bool
		result, requestedMode, changed = e.requestCapabilityApproval(ctx, sessionID, turnID, call, nextMode)
		if changed {
			nextMode = requestedMode
			contextChanged = true
		}
	} else if call.Name == tool.PluginLoad {
		var changed bool
		result, changed, nextMode = e.loadPlugin(ctx, sessionID, call, nextMode)
		contextChanged = contextChanged || changed
	} else if call.Name == tool.PluginUnload {
		var changed bool
		result, changed = e.unloadPlugin(ctx, sessionID, call)
		contextChanged = contextChanged || changed
	} else if pluginID, pluginTool := tool.BuiltinPluginIDForTool(call.Name); pluginTool && e.plugins != nil {
		if !tool.NameAllowedForMode(nextMode, call.Name) {
			result = toolNotAllowedResult(call, nextMode)
		} else if !tool.HasDefinition(allowedTools, call.Name) || !e.pluginToolCallable(ctx, sessionID, pluginID, nextMode) {
			result = e.pluginToolUnavailableResult(ctx, sessionID, call, pluginID)
		} else if rejected := e.checkPageAuthoringCall(ctx, sessionID, turnID, storedName, call); rejected != nil {
			result = *rejected
		} else {
			result = e.executeAllowedTool(ctx, sessionID, turnID, nextMode, call)
		}
	} else if definition, ok := providerToolDefinition(allowedTools, call.Name); ok && definition.PluginID != "" && e.plugins != nil {
		// The provider received this plugin tool in allowedTools after the plugin was
		// loaded, enabled, and mode-checked. Treat that request as the authority
		// for this model step instead of re-reading an ephemeral runtime plugin
		// registry immediately before execution.
		result = e.executeAllowedTool(ctx, sessionID, turnID, nextMode, call)
	} else if tool.IsPluginAPITool(call.Name) && e.plugins != nil {
		pluginID, resolved := e.pluginEndpointTarget(ctx, sessionID, call)
		switch {
		case resolved && !e.pluginToolCallable(ctx, sessionID, pluginID, nextMode):
			result = e.pluginToolUnavailableResult(ctx, sessionID, call, pluginID)
		case !tool.HasDefinition(allowedTools, call.Name):
			result = pluginAPINotLoadedResult(call)
		default:
			result = e.executeAllowedTool(ctx, sessionID, turnID, nextMode, call)
			result.EndpointPluginID = pluginID
		}
	} else if !tool.HasDefinition(allowedTools, call.Name) {
		result = e.unadvertisedToolResult(ctx, sessionID, nextMode, call)
	} else if call.Name == submitReviewTool && execution != nil {
		result = execution.submitReview(call.Args)
	} else {
		result = e.executeAllowedTool(ctx, sessionID, turnID, nextMode, call)
	}
	// Rebuild the profile before the next model step in this same turn.
	contextChanged = contextChanged || (tool.IsAssistantTool(call.Name) && result.Ok)
	if storedName != call.Name || result.Name == "" {
		result.Name = storedName
	}
	return result, nextMode, contextChanged
}

func (e *Engine) executeAllowedTool(ctx context.Context, sessionID, turnID string, mode store.AgentMode, call tool.Call) tool.Result {
	if flow := currentOrchestration(ctx); flow != nil && activeExecution(ctx) == nil && isPlannerAction(call.Name) {
		if reason := flow.beginPlannerAction(call); reason != "" {
			return tool.Result{CallID: call.CallID, Name: call.Name, Content: reason}
		}
	}
	if tool.IsSessionTool(call.Name) {
		return e.executeSessionCollaboration(ctx, sessionID, turnID, mode, call)
	}
	if tool.IsAssistantTaskTool(call.Name) {
		return e.executeAssistantTask(ctx, sessionID, turnID, call)
	}
	call.Name = tool.NormalizeLegacyContentTool(call.Name)
	if call.Name == tool.AssistantRename {
		return e.executeAssistantRename(ctx, sessionID, call)
	}
	if call.Name == tool.AssistantUserName {
		return e.executeAssistantName(ctx, sessionID, call, true)
	}
	if call.Name == tool.AssistantMemory {
		return e.executeAssistantMemory(ctx, sessionID, turnID, call)
	}
	if tool.IsStudioTool(call.Name) {
		return e.executeStudio(ctx, sessionID, turnID, call)
	}
	if tool.IsScheduledTaskTool(call.Name) {
		return e.executeScheduledTask(ctx, sessionID, turnID, call)
	}
	if tool.IsSubtaskTool(call.Name) {
		return e.executeSubtask(ctx, sessionID, turnID, mode, call)
	}
	if e.tools == nil {
		return tool.Result{CallID: call.CallID, Name: call.Name, Ok: false, Content: "tool runner unavailable"}
	}
	projectDirs, err := e.projectRootDirsForToolCall(ctx, sessionID, turnID, mode)
	if err != nil {
		return tool.Result{CallID: call.CallID, Name: call.Name, Ok: false, Content: fmt.Sprintf("prepare code workspace: %v", err)}
	}
	call.ProjectDirs = projectDirs
	call.Mode = store.NormalizeAgentMode(mode)
	call.CommandSandbox = tool.CommandSandboxEnforce
	var result tool.Result
	var commandState *commandApprovalState
	var commandAccess *tool.CommandProjectAccess
	var autoReason string
	risk, classified, err := e.classifyToolCall(sessionID, &call)
	if err != nil {
		return tool.Result{CallID: call.CallID, Name: call.Name, Ok: false, Content: err.Error()}
	}
	if classified {
		policy, err := e.sessionToolPolicy(ctx, sessionID)
		if err != nil {
			return tool.ApprovalDetailsFailure(call, err)
		}
		project := policy.project
		call.CommandSandbox = commandSandboxMode(policy.mode)
		if call.Name == tool.CommandRun {
			if call.CommandSandbox == tool.CommandSandboxEnforce {
				commandAccess, call, err = tool.PrepareCommandProjectAccess(call, risk, e.attachmentHome)
			}
			if err != nil {
				return tool.ApprovalDetailsFailure(call, err)
			}
		}
		var approvalDetails map[string]any
		var approvalDetailsErr error
		if tool.RequiresApprovalDetails(call.Name) {
			if source, ok := e.tools.(tool.ApprovalDetailsProvider); ok {
				approvalDetails, approvalDetailsErr = source.ApprovalDetails(ctx, call)
			} else {
				approvalDetailsErr = errors.New("tool approval details unavailable")
			}
		}
		if commandAccess != nil {
			if approvalDetails == nil {
				approvalDetails = make(map[string]any)
			}
			approvalDetails["additionalProjectDirs"] = commandAccess.Dirs
			approvalDetails["directoryScope"] = "call"
		}
		risk = refineToolRisk(&call, policy.mode, risk, approvalDetails)
		call.ScratchPatch = call.Name == tool.FilePatch && approvalDetails["scope"] == "temp"
		required, err := e.toolCallApprovalRequired(ctx, sessionID, policy.mode, risk, approvalDetails)
		if commandAccess != nil {
			required = true
			call.CommandSandbox = tool.CommandSandboxEnforce
		} else if required && policy.mode == store.ApprovalAuto && risk.AutoHostQuery {
			required = false
			call.CommandSandbox = tool.CommandSandboxHostQuery
		}
		call.CommandStateKey = commandSandboxStateKey(project, sessionID)
		if call.Name == tool.CommandRun && project != nil {
			call.CommandProjectRoots = project.RootDirs
		}
		if call.Name == tool.CommandRun && err == nil && required {
			commandState = e.commandApprovalState(sessionID, policy, projectDirs)
		}
		if approvalDetailsErr != nil {
			result = tool.ApprovalDetailsFailure(call, approvalDetailsErr)
		} else if err != nil {
			result = tool.Result{CallID: call.CallID, Name: call.Name, Ok: false, Content: fmt.Sprintf("approval policy: %v", err)}
		} else if call.Name == tool.CommandRun && call.CommandSandbox == tool.CommandSandboxEnforce && commandAccess == nil {
			if boundaryFailure, failed := tool.CommandBoundaryFailure(call, risk); failed {
				result = boundaryFailure
				e.recordApprovalDecision(sessionID, approvalDiagnostic{"pudding", "command", "sandbox_boundary"}, "blocked", time.Time{})
			}
		}
		commandGrantKey := ""
		reuseMissReason := "unsupported_invocation"
		if result.CallID == "" && result.Name == "" && required && call.Name == tool.CommandRun {
			e.mu.Lock()
			call.CommandDiagnostics = e.commandDiagnosticsEnabled
			e.mu.Unlock()
			if grant := tool.CommandSessionGrantForCall(call); grant != nil {
				call.CommandGrant = grant
				commandGrantKey = commandSandboxStateKey(project, sessionID) + ":" + grant.Key
				e.mu.Lock()
				approvedAccess, granted := commandState.grants[commandGrantKey]
				granted = granted && e.commandGrants[sessionID] == commandState
				if granted && approvedAccess != nil && approvedAccess.Validate() != nil {
					delete(commandState.grants, commandGrantKey)
					delete(commandState.identities, commandGrantKey)
					reuseMissReason = "directory_changed"
					granted = false
				}
				if granted && e.commandDiagnosticsEnabled {
					commandState.reused++
				} else if reuseMissReason != "directory_changed" {
					reuseMissReason = e.commandReuseMissReasonLocked(sessionID, commandState, grant.Identity())
				}
				e.mu.Unlock()
				if granted {
					required = false
					if grant.Execution == tool.CommandExecutionHost {
						call.CommandSandbox = tool.CommandSandboxBypass
					}
				} else {
					if approvalDetails == nil {
						approvalDetails = make(map[string]any)
					}
					approvalDetails["sessionGrant"] = grant
				}
			}
		}
		if !required && call.Name == tool.CommandRun {
			switch {
			case call.CommandGrant != nil:
				autoReason = "session_grant"
			case call.CommandSandbox == tool.CommandSandboxHostQuery:
				autoReason = "host_process_query"
			case policy.mode == store.ApprovalFull:
				autoReason = "full_access"
			default:
				autoReason = "sandbox_low_risk"
			}
		}
		if result.CallID == "" && result.Name == "" && required {
			if call.Name == tool.CommandRun {
				if approvalDetails == nil {
					approvalDetails = make(map[string]any)
				}
				approvalDetails["sessionGrantMissReason"] = reuseMissReason
			}
			var approved bool
			result, approved = e.requestToolCallApproval(ctx, sessionID, turnID, call, risk, policy, approvalDetails, commandGrantKey, commandState, commandAccess)
			if approved && call.Name == tool.CommandRun && call.CommandSandbox == tool.CommandSandboxEnforce {
				execution, _ := tool.RequestedCommandExecution(call.Args)
				if execution == tool.CommandExecutionHost {
					call.CommandSandbox = tool.CommandSandboxBypass
				}
			}
		}
		if call.Name == tool.FileCopy && result.CallID == "" && result.Name == "" {
			call.FileCopyGrant = tool.FileCopyPlanFromDetails(approvalDetails)
		}
	}
	if result.CallID == "" && result.Name == "" {
		if flow := activeExecution(ctx); flow != nil {
			if reason := flow.stopReason(); reason != "" {
				return approvalToolResult(call, false, map[string]any{"ok": false, "reason": reason})
			}
		}
		if commandState != nil && !e.commandApprovalStillCurrent(ctx, sessionID, turnID, mode, commandState) {
			return approvalToolResult(call, false, map[string]any{"ok": false, "reason": "approval_context_changed", "detail": "Command permissions or project changed; submit the command again."})
		}
		if commandAccess != nil {
			if err := commandAccess.Validate(); err != nil {
				return approvalToolResult(call, false, map[string]any{"ok": false, "reason": "approval_context_changed", "detail": err.Error()})
			}
		}
		if autoReason != "" {
			e.recordAutoApproval(sessionID, "pudding", "command", autoReason)
		}
		result = e.callTrackedTool(ctx, sessionID, turnID, mode, call)
	}
	return result
}

func commandSandboxStateKey(project *store.Project, sessionID string) string {
	if project != nil {
		return "project:" + project.ID
	}
	return "session:" + sessionID
}

func (e *Engine) loadPlugin(ctx context.Context, sessionID string, call tool.Call, mode store.AgentMode) (tool.Result, bool, store.AgentMode) {
	if e.plugins == nil {
		return pluginLoadFailure(call, "plugin_service_unavailable", "Plugin loading is unavailable", nil), false, mode
	}
	request, err := tool.DecodePluginLoadRequest(call.Args)
	if err != nil {
		return pluginLoadFailure(call, "invalid_arguments", err.Error(), nil), false, mode
	}
	if request.PluginID == plugin.BuiltinSubagentID {
		owner, err := e.store.ParentSessionID(ctx, sessionID)
		if err != nil || owner != "" {
			return pluginLoadFailure(call, "child_delegation_unavailable", "Child conversations cannot delegate further work", nil), false, mode
		}
	}
	definitions, err := e.plugins.ListDefinitions(ctx)
	if err != nil {
		return pluginLoadFailure(call, "plugin_state_unavailable", err.Error(), nil), false, mode
	}
	var definition *plugin.Definition
	for _, candidate := range definitions {
		if candidate != nil && candidate.ID == request.PluginID {
			definition = candidate
			break
		}
	}
	if definition == nil {
		return pluginLoadFailure(call, "plugin_unavailable", "the plugin is not available in the current runtime", map[string]any{"pluginID": request.PluginID}), false, mode
	}
	if !definition.Enabled {
		return pluginLoadFailure(call, "plugin_disabled", "the plugin is disabled", map[string]any{"pluginID": request.PluginID}), false, mode
	}
	requiredMode := requiredPluginMode(definition)
	if store.AgentModeRank(mode) < store.AgentModeRank(requiredMode) {
		approvalCall := call
		approvalCall.Args = mustJSON(tool.CapabilityRequest{
			TargetMode: requiredMode,
			Reason:     fmt.Sprintf("Load %s plugin", definition.Name),
		})
		result, approvedMode, approved := e.requestCapabilityApproval(ctx, sessionID, call.TurnID, approvalCall, mode)
		if !approved {
			return result, false, mode
		}
		// Re-read plugin state after approval before loading or binding an account.
		return e.loadPlugin(ctx, sessionID, call, approvedMode)
	}

	skillID := request.SkillID
	if skillID == "" {
		skillID = defaultPluginSkillID(definition)
	}
	var detail *plugin.SkillDetail
	if skillID != "" {
		detail, err = e.plugins.ReadSkill(ctx, request.PluginID, skillID)
		if err != nil {
			reason := "plugin_skill_read_failed"
			switch {
			case errors.Is(err, plugin.ErrInvalidID):
				reason = "invalid_plugin_id"
			case errors.Is(err, plugin.ErrNotFound):
				reason = "plugin_skill_not_found"
			case errors.Is(err, plugin.ErrDisabled):
				reason = "plugin_disabled"
			}
			return pluginLoadFailure(call, reason, err.Error(), map[string]any{"pluginID": request.PluginID, "skillID": skillID}), false, mode
		}
	}
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return pluginLoadFailure(call, "plugin_state_unavailable", err.Error(), map[string]any{"pluginID": request.PluginID}), false, mode
	}
	alreadyLoaded := false
	for _, loadedID := range sess.LoadedPluginIDs {
		if loadedID == request.PluginID {
			alreadyLoaded = true
			break
		}
	}
	if request.ConnectionID != "" {
		source, ok := e.plugins.(interface {
			SetSessionConnection(context.Context, string, string, string) (*plugin.SessionConnectionView, error)
		})
		if !ok {
			return pluginLoadFailure(call, "connection_selection_unavailable", "Plugin connection selection is unavailable", map[string]any{"pluginID": request.PluginID}), false, mode
		}
		if _, err := source.SetSessionConnection(ctx, sessionID, request.PluginID, request.ConnectionID); err != nil {
			return pluginLoadFailure(call, "connection_selection_failed", err.Error(), map[string]any{"pluginID": request.PluginID}), false, mode
		}
	}
	if !alreadyLoaded {
		loaded := store.NormalizePluginIDs(append(append([]string(nil), sess.LoadedPluginIDs...), request.PluginID))
		if _, err := e.store.UpdateSession(ctx, sessionID, store.SessionUpdate{LoadedPluginIDs: &loaded}); err != nil {
			return pluginLoadFailure(call, "plugin_state_unavailable", err.Error(), map[string]any{"pluginID": request.PluginID}), false, mode
		}
	}
	payload := map[string]any{
		"ok":                 true,
		"pluginID":           request.PluginID,
		"instructionsLoaded": detail != nil,
		"newlyLoaded":        !alreadyLoaded,
		"alreadyLoaded":      alreadyLoaded,
		"message":            "the plugin is loaded; its tools are available on the next model step",
	}
	if source, ok := e.plugins.(interface {
		SessionConnection(context.Context, string, string) (*plugin.SessionConnectionView, error)
	}); ok {
		selection, err := source.SessionConnection(ctx, sessionID, request.PluginID)
		if err != nil {
			return pluginLoadFailure(call, "connection_state_unavailable", err.Error(), map[string]any{"pluginID": request.PluginID}), !alreadyLoaded || request.ConnectionID != "", mode
		}
		payload["connectionSelection"] = selection.Selection
		payload["connections"] = selection.Connections
		if selection.ConnectionID != "" {
			payload["connectionID"] = selection.ConnectionID
		}
		if selection.Selection == plugin.ConnectionSelectionUser && selection.Required {
			payload["connectionRequired"] = true
			payload["message"] = "Plugin loaded. Inspect connections and select the account matching the user's intent with builtin_plugin_load(plugin_id, connection_id). Ask in chat only if ambiguous. If no usable connection exists, explain that one must be connected or reauthorized."
		}
	}
	summaryKind := tool.SummaryReturnedFields
	summaryCount := len(payload)
	if detail != nil {
		resolvedSkillID := strings.TrimSpace(detail.ID)
		if resolvedSkillID == "" {
			resolvedSkillID = skillID
		}
		payload["skillID"] = resolvedSkillID
		payload["name"] = detail.Name
		payload["description"] = detail.Description
		payload["path"] = detail.Path
		payload["reference"] = tool.SkillReference{Kind: tool.PluginSkillReference, PluginID: request.PluginID, SkillID: resolvedSkillID}
		summaryKind = tool.SummaryReadChars
		summaryCount = len(detail.Content)
	}
	content, _ := json.Marshal(payload)
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           true,
		Content:      string(content),
		SummaryKind:  summaryKind,
		SummaryCount: summaryCount,
	}, !alreadyLoaded || request.ConnectionID != "", mode
}

func (e *Engine) unloadPlugin(ctx context.Context, sessionID string, call tool.Call) (tool.Result, bool) {
	if e.plugins == nil {
		return pluginLoadFailure(call, "plugin_service_unavailable", "Plugin unloading is unavailable", nil), false
	}
	request, err := tool.DecodePluginUnloadRequest(call.Args)
	if err != nil {
		return pluginLoadFailure(call, "invalid_arguments", err.Error(), nil), false
	}
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return pluginLoadFailure(call, "plugin_state_unavailable", err.Error(), map[string]any{"pluginID": request.PluginID}), false
	}
	loaded := make([]string, 0, len(sess.LoadedPluginIDs))
	newlyUnloaded := false
	for _, loadedID := range sess.LoadedPluginIDs {
		if loadedID == request.PluginID {
			newlyUnloaded = true
			continue
		}
		loaded = append(loaded, loadedID)
	}
	if newlyUnloaded {
		if _, err := e.store.UpdateSession(ctx, sessionID, store.SessionUpdate{LoadedPluginIDs: &loaded}); err != nil {
			return pluginLoadFailure(call, "plugin_state_unavailable", err.Error(), map[string]any{"pluginID": request.PluginID}), false
		}
	}
	payload := map[string]any{
		"ok":               true,
		"pluginID":         request.PluginID,
		"newlyUnloaded":    newlyUnloaded,
		"alreadyUnloaded":  !newlyUnloaded,
		"connectionsKept":  true,
		"installationKept": true,
		"message":          "the plugin is unloaded for this session; its installation and connections are unchanged",
	}
	content, _ := json.Marshal(payload)
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           true,
		Content:      string(content),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}, newlyUnloaded
}

func defaultPluginSkillID(definition *plugin.Definition) string {
	if definition == nil {
		return ""
	}
	if skillID := strings.TrimSpace(definition.DefaultSkillID); skillID != "" {
		return skillID
	}
	for _, skill := range definition.Skills {
		if id := strings.TrimSpace(skill.ID); id != "" {
			return id
		}
		if name := strings.TrimSpace(skill.Name); name != "" {
			return name
		}
		if path := strings.TrimSpace(skill.Path); path != "" {
			return path
		}
	}
	return ""
}

func pluginLoadFailure(call tool.Call, reason, message string, extra map[string]any) tool.Result {
	payload := map[string]any{"ok": false, "reason": reason, "message": message}
	for key, value := range extra {
		payload[key] = value
	}
	content, _ := json.Marshal(payload)
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           false,
		Content:      string(content),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}
}

func (e *Engine) callTool(ctx context.Context, sessionID, turnID string, call tool.Call) tool.Result {
	if call.Name == tool.RequestUserInput {
		return e.requestUserInput(ctx, call)
	}
	toolCtx, cancel, timed := toolContext(ctx, call.Name)
	toolCtx = tool.WithProgressSink(toolCtx, func(progress tool.Progress) {
		e.hub.Publish(event.Event{
			SessionID: sessionID,
			Kind:      event.TurnTool,
			TurnID:    turnID,
			CallID:    call.CallID,
			Name:      call.Name,
			Phase:     "output",
			Stream:    progress.Stream,
			Content:   progress.Content,
		})
	})
	result := e.tools.Call(toolCtx, call)
	cancel()
	if timed && toolCtx.Err() != nil && result.Content == "" {
		return tool.Result{
			CallID:  call.CallID,
			Name:    call.Name,
			Ok:      false,
			Content: "tool timed out",
		}
	}
	return result
}

func (e *Engine) callTrackedTool(ctx context.Context, sessionID, turnID string, mode store.AgentMode, call tool.Call) tool.Result {
	release, err := e.acquireToolResources(ctx, call)
	if err != nil {
		return tool.Result{CallID: call.CallID, Name: call.Name, Content: err.Error()}
	}
	defer e.releaseToolResources(ctx, call, release)

	tracked := false
	if mode == store.ModeCode && e.turnFiles != nil && len(call.ProjectDirs) > 0 {
		ctx = tool.WithMutationTrackingSink(ctx, func(targets []string) {
			if tracked {
				return
			}
			if err := e.turnFiles.BeginCall(turnID, call.CallID, call.ProjectDirs, targets); err != nil {
				slog.Warn("engine: capture dynamic tool file baseline failed", "turnID", turnID, "callID", call.CallID, "tool", call.Name, "err", err)
				return
			}
			tracked = true
		})
		if mutation, ok := tool.MutationTrackingForCall(call); ok {
			if err := e.turnFiles.BeginCallWithOrigin(turnID, call.CallID, call.ProjectDirs, mutation.Targets, mutation.Origin, mutation.ExactFiles...); err != nil {
				slog.Warn("engine: capture tool file baseline failed", "turnID", turnID, "callID", call.CallID, "tool", call.Name, "err", err)
			} else {
				tracked = true
			}
		}
	}
	endTrackedCall := func() {
		if err := e.turnFiles.EndCall(turnID, call.CallID); err != nil {
			slog.Warn("engine: capture tool file result failed", "turnID", turnID, "callID", call.CallID, "tool", call.Name, "err", err)
		}
	}
	if tracked && call.Name == tool.CommandRun {
		ctx = tool.WithCommandCompletion(ctx, endTrackedCall)
	}
	result := e.callTool(ctx, sessionID, turnID, call)
	var state struct {
		Yielded bool `json:"yielded"`
	}
	if call.Name == tool.CommandRun {
		_ = json.Unmarshal([]byte(result.Content), &state)
	}
	if tracked && !state.Yielded {
		endTrackedCall()
	}
	return result
}

func toolContext(ctx context.Context, name string) (context.Context, context.CancelFunc, bool) {
	if name == tool.CommandRun || name == tool.CommandSession {
		return ctx, func() {}, false
	}
	toolCtx, cancel := context.WithTimeout(ctx, toolCallTimeout)
	return toolCtx, cancel, true
}

func eventAttachmentsFromStore(attachments []store.Attachment) []event.Attachment {
	attachments = store.NormalizeAttachments(attachments)
	if len(attachments) == 0 {
		return nil
	}
	out := make([]event.Attachment, 0, len(attachments))
	for _, item := range attachments {
		out = append(out, event.Attachment{
			ID:              item.ID,
			Name:            item.Name,
			AttachmentKey:   item.AttachmentKey,
			URL:             item.URL,
			MIME:            item.MIME,
			Size:            item.Size,
			Origin:          item.Origin,
			SourcePath:      item.SourcePath,
			CreatedAt:       item.CreatedAt,
			AudioTranscript: item.AudioTranscript,
		})
	}
	return out
}

func (e *Engine) projectRootDirsForToolCall(ctx context.Context, sessionID, turnID string, mode store.AgentMode) ([]string, error) {
	policy := sessionworkspace.ScratchExisting
	if store.NormalizeAgentMode(mode) == store.ModeCode {
		policy = sessionworkspace.ScratchEnsure
	}
	workspace, err := e.SessionWorkspace(ctx, sessionID, turnID, policy)
	if err != nil {
		return nil, err
	}
	return workspace.RootDirs, nil
}

// Use the runtime definition to explain a rejected call. Only the advertised
// tool list can authorize execution.
func (e *Engine) unadvertisedToolResult(ctx context.Context, sessionID string, mode store.AgentMode, call tool.Call) tool.Result {
	if e.tools == nil {
		return unknownToolResult(call)
	}
	defs, err := e.tools.Definitions(ctx, sessionID)
	if err != nil {
		return tool.Result{CallID: call.CallID, Name: call.Name, Ok: false, Content: fmt.Sprintf("list tools: %v", err)}
	}
	def, known := providerToolDefinition(defs, call.Name)
	if !known {
		return unknownToolResult(call)
	}
	if !tool.ToolDefAllowedForMode(mode, def) {
		return toolNotAllowedResult(call, mode)
	}
	if def.PluginID != "" && e.plugins != nil {
		return e.pluginToolUnavailableResult(ctx, sessionID, call, def.PluginID)
	}
	return toolUnavailableResult(call)
}

func (e *Engine) pluginToolUnavailableResult(ctx context.Context, sessionID string, call tool.Call, pluginID string) tool.Result {
	payload := map[string]any{
		"ok":       false,
		"pluginID": pluginID,
		"tool":     call.Name,
		"reason":   "plugin_not_loaded",
		"message":  "load the plugin with builtin_plugin_load before using its tools",
	}
	states, err := e.sessionPluginStates(ctx, sessionID)
	if err != nil {
		payload["reason"] = "plugin_state_unavailable"
		payload["message"] = err.Error()
	} else if state, ok := states[pluginID]; !ok {
		payload["reason"] = "plugin_unavailable"
		payload["message"] = "the plugin is unavailable in the current runtime"
	} else if !state.definition.Enabled {
		payload["reason"] = "plugin_disabled"
		payload["message"] = "the plugin is disabled"
	} else {
		if state.definition.DefaultSkillID != "" {
			payload["defaultSkillID"] = state.definition.DefaultSkillID
		}
		if state.loaded {
			payload["reason"] = "plugin_tool_unavailable"
			payload["message"] = "the plugin is loaded but this tool is not available in the current request"
		}
	}
	content, _ := json.Marshal(payload)
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           false,
		Content:      string(content),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}
}

func (e *Engine) pluginToolCallable(ctx context.Context, sessionID, pluginID string, mode store.AgentMode) bool {
	states, err := e.sessionPluginStates(ctx, sessionID)
	if err != nil {
		return false
	}
	state, ok := states[pluginID]
	return ok && state.definition.Enabled && state.loaded && store.AgentModeRank(mode) >= store.AgentModeRank(requiredPluginMode(state.definition))
}

func (e *Engine) pluginEndpointTarget(ctx context.Context, sessionID string, call tool.Call) (string, bool) {
	resolver, ok := e.plugins.(pluginEndpointResolver)
	if !ok {
		return "", false
	}
	var args struct {
		Endpoint   string `json:"endpoint"`
		Connection string `json:"connection"`
	}
	if len(call.Args) == 0 || json.Unmarshal(call.Args, &args) != nil || strings.TrimSpace(args.Endpoint) == "" {
		return "", false
	}
	binding, err := resolver.ResolveEndpoint(ctx, sessionID, args.Endpoint, args.Connection)
	if err == nil && binding != nil && strings.TrimSpace(binding.PluginID) != "" {
		return binding.PluginID, true
	}
	states, stateErr := e.sessionPluginStates(ctx, sessionID)
	if stateErr != nil {
		return "", false
	}
	matched := ""
	for pluginID, state := range states {
		if _, ok := state.definition.Endpoints[strings.TrimSpace(args.Endpoint)]; !ok {
			continue
		}
		if matched != "" && matched != pluginID {
			return "", false
		}
		matched = pluginID
	}
	return matched, matched != ""
}

func providerToolDefinition(defs []provider.ToolDef, name string) (provider.ToolDef, bool) {
	for _, definition := range defs {
		if definition.Name == name {
			return definition, true
		}
	}
	return provider.ToolDef{}, false
}

func pluginAPINotLoadedResult(call tool.Call) tool.Result {
	payload := map[string]any{
		"ok":      false,
		"reason":  "plugin_not_loaded",
		"tool":    call.Name,
		"message": "load the target plugin with builtin_plugin_load before using its API tools",
	}
	content, _ := json.Marshal(payload)
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           false,
		Content:      string(content),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}
}

func toolUnavailableResult(call tool.Call) tool.Result {
	payload := map[string]any{
		"ok":      false,
		"reason":  "tool_unavailable",
		"tool":    call.Name,
		"message": "tool is known but is not available in the current request",
	}
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"ok":false,"reason":"tool_unavailable"}`)
	}
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           false,
		Content:      string(b),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}
}

func unknownToolResult(call tool.Call) tool.Result {
	payload := map[string]any{
		"ok":      false,
		"reason":  "unknown_tool",
		"tool":    call.Name,
		"message": "tool is not defined; use one of the advertised tool names exactly",
	}
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"ok":false,"reason":"unknown_tool"}`)
	}
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           false,
		Content:      string(b),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}
}

func toolNotAllowedResult(call tool.Call, mode store.AgentMode) tool.Result {
	payload := map[string]any{
		"ok":          false,
		"reason":      "capability_required",
		"currentMode": store.NormalizeAgentMode(mode),
		"tool":        call.Name,
		"message":     "tool is not available in the current capability; call " + tool.RequestCapability + " first",
	}
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"ok":false,"reason":"capability_required"}`)
	}
	return tool.Result{
		CallID:       call.CallID,
		Name:         call.Name,
		Ok:           false,
		Content:      string(b),
		SummaryKind:  tool.SummaryReturnedFields,
		SummaryCount: len(payload),
	}
}

type turnPartAccumulator struct {
	execution      *executionReport // One per plan, shared across executor API steps.
	nativeCallIDs  map[string]string
	parts          []store.ContentPart
	committedParts int
	toolPartByKey  map[string]int
	toolKeyByIndex map[string]string
	toolArgs       map[string]*strings.Builder
	providerCall   int
	providerText   bool
}

func (a *turnPartAccumulator) Reset() {
	a.parts = nil
	a.committedParts = 0
	a.toolPartByKey = nil
	a.toolKeyByIndex = nil
	a.toolArgs = nil
	a.providerCall = 0
	a.providerText = false
}

func (a *turnPartAccumulator) BeginProviderCall(index int) {
	a.providerCall = index
	a.providerText = false
}

func (a *turnPartAccumulator) AppendDelta(part provider.PartType, delta string) {
	if delta == "" {
		return
	}
	partType := store.ContentPartText
	if part == provider.PartThought {
		partType = store.ContentPartThought
	}
	if partType == store.ContentPartText && strings.TrimSpace(delta) != "" {
		a.providerText = true
	}
	last := len(a.parts) - 1
	if last >= 0 && a.parts[last].Type == partType {
		a.parts[last].Text += delta
		return
	}
	a.parts = append(a.parts, store.ContentPart{Type: partType, Text: delta})
}

func (a *turnPartAccumulator) AppendTool(chunk provider.ToolCallChunk) (string, string, string) {
	if a.toolPartByKey == nil {
		a.toolPartByKey = make(map[string]int)
	}
	if a.toolKeyByIndex == nil {
		a.toolKeyByIndex = make(map[string]string)
	}
	if a.toolArgs == nil {
		a.toolArgs = make(map[string]*strings.Builder)
	}
	key := a.toolKey(chunk)
	a.toolKeyByIndex[a.toolIndexKey(chunk.Index)] = key
	partIndex, ok := a.toolPartByKey[key]
	if !ok {
		callID := chunk.CallID
		if a.nativeCallIDs != nil {
			// The executor API can reuse the planner's call IDs. Give every
			// tool one stable transcript ID, even before the native ID arrives.
			callID = store.NewID("call")
		} else if callID == "" {
			callID = a.syntheticToolCallID(chunk.Index)
		}
		a.parts = append(a.parts, store.ContentPart{
			Type:     store.ContentPartToolUse,
			CallID:   callID,
			Name:     chunk.Name,
			ToolKind: chunk.ToolKind,
		})
		partIndex = len(a.parts) - 1
		a.toolPartByKey[key] = partIndex
	}
	part := &a.parts[partIndex]
	if chunk.CallID != "" {
		if a.nativeCallIDs != nil {
			a.nativeCallIDs[part.CallID] = chunk.CallID
		} else {
			part.CallID = chunk.CallID
		}
	}
	if part.CallID == "" {
		part.CallID = a.syntheticToolCallID(chunk.Index)
	}
	if chunk.Name != "" {
		part.Name = chunk.Name
	}
	if chunk.ArgsDelta != "" {
		builder := a.toolArgs[key]
		if builder == nil {
			builder = &strings.Builder{}
			a.toolArgs[key] = builder
		}
		builder.WriteString(chunk.ArgsDelta)
	}
	return part.CallID, part.Name, chunk.ArgsDelta
}

// replaceNativeToolCall applies the same full snapshot to history and the active turn.
func (e *Engine) replaceNativeToolCall(turnID string, a *turnPartAccumulator, call tool.Call) error {
	key := "id:" + call.CallID
	part := &a.parts[a.toolPartByKey[key]]
	update := store.ContentPart{Type: store.ContentPartToolUse, CallID: call.CallID, Name: call.Name, ToolKind: call.ToolKind, Args: call.Args}
	if err := e.store.UpdateTurnToolCall(context.Background(), turnID, update); err != nil {
		return err
	}
	part.Name, part.ToolKind = update.Name, update.ToolKind
	builder := a.toolArgs[key]
	builder.Reset()
	builder.Write(update.Args)
	return nil
}

func (a *turnPartAccumulator) toolKey(chunk provider.ToolCallChunk) string {
	if key := a.toolKeyByIndex[a.toolIndexKey(chunk.Index)]; key != "" {
		return key
	}
	if chunk.CallID != "" {
		return "id:" + chunk.CallID
	}
	return "idx:" + a.toolIndexKey(chunk.Index)
}

func (a *turnPartAccumulator) toolIndexKey(index int) string {
	return fmt.Sprintf("%d:%d", a.providerCall, index)
}

func (a *turnPartAccumulator) syntheticToolCallID(index int) string {
	if a.providerCall == 0 {
		return fmt.Sprintf("tool_%d", index)
	}
	return fmt.Sprintf("tool_%d_%d", a.providerCall, index)
}

func (a *turnPartAccumulator) AppendToolResult(result tool.Result) {
	if result.CallID == "" && result.Content == "" {
		return
	}
	part := store.ContentPart{
		Type:         store.ContentPartToolResult,
		CallID:       result.CallID,
		Name:         result.Name,
		Ok:           result.Ok,
		Content:      result.Content,
		ModelOutput:  modeloutput.Clone(result.ModelOutput),
		MCPResult:    append(json.RawMessage(nil), result.MCPResult...),
		SummaryKind:  result.SummaryKind,
		SummaryCount: result.SummaryCount,
		Approval:     result.Approval,
		Attachments:  store.NormalizeAttachments(result.Attachments),
	}
	a.parts = append(a.parts, part)
	// Only real host operations count, never a submission or its native MCP wrapper.
	if a.execution != nil && result.Name != submitReviewTool && strings.HasPrefix(result.Name, "builtin_") {
		a.execution.Tools = append(a.execution.Tools, toolEvidence(part))
	}
}

func (a *turnPartAccumulator) AppendAttachments(attachments []store.Attachment) {
	for _, item := range store.NormalizeAttachments(attachments) {
		a.parts = append(a.parts, store.ContentPart{
			Type:                store.ContentPartAttachment,
			CallID:              item.ID,
			Name:                item.Name,
			AttachmentKey:       item.AttachmentKey,
			URL:                 item.URL,
			MIME:                item.MIME,
			Size:                item.Size,
			Origin:              item.Origin,
			SourcePath:          item.SourcePath,
			AttachmentCreatedAt: item.CreatedAt,
			AudioTranscript:     item.AudioTranscript,
		})
	}
}

func (a *turnPartAccumulator) PendingToolCalls() []tool.Call {
	results := make(map[string]bool)
	for _, part := range a.parts {
		if part.Type == store.ContentPartToolResult && part.CallID != "" {
			results[part.CallID] = true
		}
	}
	var calls []tool.Call
	for partIndex, part := range a.parts {
		if part.Type != store.ContentPartToolUse {
			continue
		}
		if part.CallID != "" && results[part.CallID] {
			continue
		}
		args := a.rawToolArgs(partIndex)
		calls = append(calls, tool.Call{
			CallID: part.CallID,
			Name:   part.Name,
			Args:   append(json.RawMessage(nil), args...),
		})
	}
	return calls
}

func (a *turnPartAccumulator) rawToolArgs(partIndex int) json.RawMessage {
	for key, idx := range a.toolPartByKey {
		if idx != partIndex {
			continue
		}
		if builder := a.toolArgs[key]; builder != nil {
			return json.RawMessage(builder.String())
		}
	}
	return nil
}

func (a *turnPartAccumulator) Parts() []store.ContentPart {
	return a.PartsRange(0, len(a.parts))
}

func (a *turnPartAccumulator) UncommittedParts() []store.ContentPart {
	return a.PartsRange(a.committedParts, len(a.parts))
}

func (a *turnPartAccumulator) PartsRange(start, end int) []store.ContentPart {
	if start < 0 {
		start = 0
	}
	if end > len(a.parts) {
		end = len(a.parts)
	}
	if start >= end {
		return nil
	}
	partOffset := start
	source := a.parts[start:end]
	out := store.CloneContentParts(source)
	for key, partIndex := range a.toolPartByKey {
		if partIndex < start || partIndex >= end {
			continue
		}
		raw := ""
		if builder := a.toolArgs[key]; builder != nil {
			raw = builder.String()
		}
		if raw == "" {
			continue
		}
		args := json.RawMessage(raw)
		if json.Valid(args) {
			out[partIndex-partOffset].Args = append(json.RawMessage(nil), args...)
		}
	}
	return store.NormalizeContentParts(out)
}

func requestMessagesWithTurnParts(
	base []provider.Message,
	parts []store.ContentPart,
	continuations []provider.Continuation,
	sessionID, turnID, attachmentHome string,
	cfg provider.ModelConfig,
	canReadResult bool,
) []provider.Message {
	out := cloneProviderMessages(base)
	if currentTurn := currentTurnProviderMessage(parts, continuations, sessionID, turnID, attachmentHome, cfg, canReadResult); currentTurn != nil {
		out = append(out, provider.SplitMessage(*currentTurn)...)
	}
	return out
}

func currentTurnProviderMessage(parts []store.ContentPart, continuations []provider.Continuation, sessionID, turnID, attachmentHome string, cfg provider.ModelConfig, canReadResult bool) *provider.Message {
	// Legacy content calls may arrive within this turn as well as saved history.
	// Rebuild their whole continuation chain from projected parts so opaque
	// provider state cannot reintroduce the old names. Keep stored parts intact.
	cloned := false
	for i, part := range parts {
		// Native replay would restore the unescaped assistant text. Rebuild
		// the chain from projected parts, as the historical builder does.
		if part.Type == store.ContentPartText && contextbuilder.EscapeSourceText(part.Text) != part.Text {
			continuations = nil
		}
		if part.Type != store.ContentPartToolUse && part.Type != store.ContentPartToolResult {
			continue
		}
		name := tool.NormalizeLegacyContentTool(part.Name)
		args := tool.CurrentSheetToolArgs(part.Name, part.Args)
		if name != part.Name || string(args) != string(part.Args) {
			if !cloned {
				parts = append([]store.ContentPart(nil), parts...)
				cloned = true
			}
			parts[i].Name = name
			parts[i].Args = args
			continuations = nil
		}
	}
	providerParts := providerPartsFromCurrentTurn(parts, sessionID, turnID, attachmentHome, cfg, canReadResult)
	for i := range providerParts {
		if providerParts[i].ImageKey != "" {
			providerParts[i].ImageTurnID = turnID
		}
	}
	if len(providerParts) == 0 {
		return nil
	}
	message := &provider.Message{
		Role:  provider.RoleAssistant,
		Text:  textFromProviderParts(providerParts),
		Parts: providerParts,
	}
	if len(continuations) > 0 {
		message.Continuations = make([]provider.Continuation, len(continuations))
		for i := range continuations {
			message.Continuations[i] = continuations[i]
			message.Continuations[i].Data = append(json.RawMessage(nil), continuations[i].Data...)
		}
	}
	return message
}

func providerPartsFromCurrentTurn(parts []store.ContentPart, sessionID, turnID, attachmentHome string, cfg provider.ModelConfig, canReadResult bool) []provider.Part {
	out := make([]provider.Part, 0, len(parts))
	var sourceCallID, sourceTool string
	for _, part := range parts {
		switch part.Type {
		case store.ContentPartText:
			if part.Text != "" {
				out = append(out, provider.Part{Type: provider.PartText, Text: part.Text})
			}
		case store.ContentPartThought:
			if part.Text != "" {
				out = append(out, provider.Part{Type: provider.PartThought, Text: part.Text})
			}
		case store.ContentPartToolUse:
			out = append(out, provider.Part{
				Type:   provider.PartToolUse,
				CallID: part.CallID,
				Name:   part.Name,
				Args:   append(json.RawMessage(nil), part.Args...),
			})
		case store.ContentPartToolResult:
			sourceCallID, sourceTool = part.CallID, part.Name
			out = append(out, provider.Part{
				Type:    provider.PartToolResult,
				CallID:  part.CallID,
				Name:    part.Name,
				Ok:      part.Ok,
				Content: tool.ModelResultContent(part.Name, part.Ok, part.Content, turnID, part.CallID, canReadResult, tool.OutputPresentation{Enabled: cfg.ToolOutputTextEnabled, Spec: part.ModelOutput, MCPResult: part.MCPResult}),
			})
		case store.ContentPartAttachment:
			attachmentParts := providerAttachmentParts(sessionID, part, attachmentHome, cfg)
			out = append(out, provider.AttributeToolAttachments(attachmentParts, sourceCallID, sourceTool, part.AttachmentCreatedAt)...)
		}
	}
	for i := range out {
		switch out[i].Type {
		case provider.PartText:
			out[i].Text = contextbuilder.EscapeSourceText(out[i].Text)
		case provider.PartToolResult:
			out[i].Content = contextbuilder.EscapeSourceText(out[i].Content)
		}
	}
	return out
}

func providerAttachmentParts(sessionID string, part store.ContentPart, attachmentHome string, cfg provider.ModelConfig) []provider.Part {
	if part.Origin == attachment.OriginASRAudio {
		return nil
	}
	if imagePart, ok := providerImagePartFromAttachment(sessionID, attachmentHome, part, cfg); ok {
		text := providerAttachmentFallbackText(part, "image")
		if imagePart.Width > 0 && imagePart.Height > 0 {
			text += fmt.Sprintf("\nModel image size: %dx%d pixels.", imagePart.Width, imagePart.Height)
		}
		return []provider.Part{
			{Type: provider.PartText, Text: text},
			imagePart,
		}
	}
	return []provider.Part{{Type: provider.PartText, Text: providerAttachmentFallbackText(part, "")}}
}

func providerImagePartFromAttachment(sessionID, attachmentHome string, part store.ContentPart, cfg provider.ModelConfig) (provider.Part, bool) {
	if cfg.Capabilities == nil || !cfg.Capabilities.Image {
		return provider.Part{}, false
	}
	if strings.TrimSpace(attachmentHome) == "" {
		return provider.Part{}, false
	}
	mime := strings.ToLower(strings.TrimSpace(part.MIME))
	if !strings.HasPrefix(mime, "image/") || mime == "image/svg+xml" {
		return provider.Part{}, false
	}
	service := attachment.NewService(attachmentHome)
	load := service.ModelImageForProvider
	if attachment.IsBrowserScreenshot(part.Name, part.Origin) {
		load = service.ScreenshotForProvider
	}
	modelImage, err := load(attachmentSessionIDForPart(sessionID, part), part.AttachmentKey, mime)
	if err != nil || len(modelImage.Data) == 0 {
		return provider.Part{}, false
	}
	return provider.Part{
		Type:     provider.PartImage,
		MIME:     modelImage.MIME,
		Data:     modelImage.Data,
		Width:    modelImage.Width,
		Height:   modelImage.Height,
		ImageKey: part.AttachmentKey,
	}, true
}

func attachmentSessionIDForPart(sessionID string, part store.ContentPart) string {
	if part.Origin == attachment.OriginTemp && strings.Contains(part.AttachmentKey, "/"+attachment.DraftSessionID+"/") {
		return attachment.DraftSessionID
	}
	return sessionID
}

func providerAttachmentFallbackText(part store.ContentPart, mediaKind string) string {
	var b strings.Builder
	b.WriteString("[Attachment]\n")
	if part.Name != "" {
		b.WriteString("Name: ")
		b.WriteString(part.Name)
		b.WriteByte('\n')
	}
	if part.MIME != "" {
		b.WriteString("MIME: ")
		b.WriteString(part.MIME)
		b.WriteByte('\n')
	}
	if part.Size > 0 {
		b.WriteString("Size bytes: ")
		b.WriteString(fmt.Sprintf("%d", part.Size))
		b.WriteByte('\n')
	}
	if part.AttachmentKey != "" {
		b.WriteString("attachmentKey: ")
		b.WriteString(part.AttachmentKey)
		b.WriteByte('\n')
	}
	if part.URL != "" {
		b.WriteString("displayURL (UI only): ")
		b.WriteString(part.URL)
		b.WriteByte('\n')
	}
	if part.SourcePath != "" {
		b.WriteString("Source path: ")
		b.WriteString(part.SourcePath)
		b.WriteByte('\n')
	}
	if mediaKind == "image" {
		b.WriteString("Image content: provided as an image part.\n")
	} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(part.MIME)), "image/") {
		b.WriteString("Image content: not provided because the current model does not support image inputs. Do not describe visual details from metadata alone.\n")
	}
	return strings.TrimSpace(b.String())
}

func textFromProviderParts(parts []provider.Part) string {
	var b strings.Builder
	for _, part := range parts {
		switch part.Type {
		case "", provider.PartText, provider.PartThought:
			b.WriteString(part.Text)
		case provider.PartToolResult:
			if b.Len() > 0 && part.Content != "" {
				b.WriteByte('\n')
			}
			b.WriteString(part.Content)
		}
	}
	return b.String()
}

func cloneProviderMessages(in []provider.Message) []provider.Message {
	if len(in) == 0 {
		return nil
	}
	out := make([]provider.Message, 0, len(in))
	for _, msg := range in {
		cp := msg
		if len(msg.Parts) > 0 {
			cp.Parts = make([]provider.Part, 0, len(msg.Parts))
			for _, part := range msg.Parts {
				pp := part
				if part.Args != nil {
					pp.Args = append(json.RawMessage(nil), part.Args...)
				}
				cp.Parts = append(cp.Parts, pp)
			}
		}
		if len(msg.Continuations) > 0 {
			cp.Continuations = make([]provider.Continuation, len(msg.Continuations))
			for i := range msg.Continuations {
				cp.Continuations[i] = msg.Continuations[i]
				cp.Continuations[i].Data = append(json.RawMessage(nil), msg.Continuations[i].Data...)
			}
		}
		out = append(out, cp)
	}
	return out
}

func (e *Engine) promoteQueuedForRun(sessionID string) (*store.PromoteQueuedInputResult, *activeTurn, context.Context) {
	if available, err := e.childSlotAvailable(context.Background(), sessionID); err != nil || !available {
		return nil, nil, nil
	}
	e.mu.Lock()
	if e.auxCtx.Err() != nil {
		e.mu.Unlock()
		return nil, nil, nil
	}
	res, err := e.store.PromoteNextQueuedInput(context.Background(), store.PromoteQueuedInputInput{
		SessionID:     sessionID,
		TurnID:        store.NewID("turn"),
		UserMessageID: store.NewID("msg"),
	})
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrQueueBlocked) || errors.Is(err, store.ErrTurnRunning) {
		e.mu.Unlock()
		return nil, nil, nil
	}
	if err != nil {
		e.mu.Unlock()
		slog.Error("engine: drain queued input", "sessionID", sessionID, "err", err)
		return nil, nil, nil
	}
	if res == nil || res.Turn == nil || res.Input == nil || res.StartedEvent == nil {
		e.mu.Unlock()
		return nil, nil, nil
	}

	runtimeID := e.takeQueuedRuntimeLocked(sessionID, res.Input.ClientMessageID)
	turnCtx, active := e.registerModelTurnLocked(sessionID, res.Turn.ID, res.Input.Provider, runtimeID)
	e.mu.Unlock()
	return res, active, turnCtx
}
