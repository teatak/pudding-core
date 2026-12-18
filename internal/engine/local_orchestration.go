package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// A hosted runtime knows its own protocol only. A nil input starts the normal
// conversation. Explicit input is a review or a complete execution plan.
type hostedRuntime interface {
	prompt(context.Context, *Engine, hostedTurn, []store.ContentPart) (store.TurnStatus, string, store.AgentMode)
	closeExecutor(*Engine)
}

type hostedTurn struct {
	sessionID, turnID string
	model             *resolvedModel
	parts             *turnPartAccumulator
	active            *activeTurn
}

type agentAdapter struct {
	acpAgent        *acp.Agent
	desktopOnly     bool
	brand, protocol string
	conversation    func(*Engine, string) hostedRuntime
	executor        func() hostedRuntime
	checkRole       func(string) error
	account         func(*Engine, bool) (string, error)
}

// Register each transport once. Neither the driver nor either role needs to
// know which transport handles the other side of the handoff.
var agentAdapters = map[string]agentAdapter{
	acp.Provider: {
		acpAgent: &acp.Antigravity,
		brand:    "Antigravity", protocol: "acp",
		conversation: func(e *Engine, id string) hostedRuntime { return e.localRuntime(id, acp.Provider) },
		executor:     func() hostedRuntime { return &localAgentRuntime{} },
		checkRole: func(model string) error {
			if !acp.SupportsReadOnlyProjects() || !regularAgyModel(model, "") {
				return fmt.Errorf("%w: Antigravity requires a standard model and a read-only project sandbox", ErrProviderConfig)
			}
			return nil
		},
	},
	codexaccount.Provider: {
		brand: "Codex", protocol: "codex-app-server",
		conversation: func(e *Engine, id string) hostedRuntime { return e.codexRuntime(id) },
		executor:     func() hostedRuntime { return &codexSessionRuntime{} },
		account:      (*Engine).codexAccountID,
	},
}

// Standard ACP does not guarantee a protected workspace or support for
// Pudding tool receipts. Only opt in CLIs verified with both requirements.
func supportsACPHandoff(id string) bool {
	return id == acp.QoderCNProvider && acp.SupportsReadOnlyProjects()
}

func qoderHandoff(ctx context.Context) bool {
	if flow := activeExecution(ctx); flow != nil {
		return flow.model.Provider == acp.QoderCNProvider
	}
	lead := parentTurnModel(ctx)
	return currentOrchestration(ctx) != nil && lead != nil && lead.providerName == acp.QoderCNProvider
}

func standardACPAdapter(agent *acp.Agent) agentAdapter {
	adapter := agentAdapter{
		acpAgent: agent, brand: agent.Name, protocol: "acp", desktopOnly: true,
		conversation: func(e *Engine, id string) hostedRuntime { return e.localRuntime(id, agent.Provider) },
	}
	if supportsACPHandoff(agent.Provider) {
		adapter.executor = func() hostedRuntime { return &localAgentRuntime{} }
	}
	return adapter
}

func currentOrchestration(ctx context.Context) *orchestration {
	o, _ := ctx.Value(orchestrationKey{}).(*orchestration)
	return o
}

func regularAgyModel(id, name string) bool {
	return !strings.Contains(strings.ToLower(id+" "+name), "orchestrator")
}

func confirmAgyModel(options []acp.ConfigOption, model string) error {
	for _, opt := range options {
		if opt.ID == "model" && opt.CurrentValue == model {
			for _, choice := range opt.Options {
				if choice.Value == model && regularAgyModel(model, choice.Name) {
					return nil
				}
			}
		}
	}
	return errors.New("Antigravity did not confirm a supported orchestration model")
}

func (e *Engine) hostedAdapter(ctx context.Context, s *store.Session, name, model string, executing bool) (agentAdapter, error) {
	adapter, err := e.agentAdapter(name)
	if err != nil {
		return agentAdapter{}, err
	}
	if e.localHostEndpoint == "" || s.ProjectID == "" {
		return agentAdapter{}, fmt.Errorf("%w: local orchestration requires a supported agent and a project with Pudding tools", ErrProviderConfig)
	}
	if !interactiveAgentRequest(ctx) || adapter.desktopOnly && !IsDesktopRequest(ctx) {
		return agentAdapter{}, ErrLocalAgentDesktop
	}
	if executing && adapter.executor == nil || !executing && adapter.desktopOnly && !supportsACPHandoff(name) {
		return agentAdapter{}, fmt.Errorf("%w: %s does not support the selected handoff role", ErrProviderConfig, adapter.brand)
	}
	if adapter.checkRole != nil {
		err = adapter.checkRole(model)
	}
	return adapter, err
}

func (e *Engine) localExecutionSnapshot(ctx context.Context, s *store.Session) (*executionSnapshot, error) {
	m := s.ExecutionModel
	adapter, err := e.hostedAdapter(ctx, s, m.Provider, m.Model, true)
	if err != nil {
		return nil, err
	}
	cwd, err := e.localCWD(ctx, s)
	if err != nil {
		return nil, err
	}
	source, _ := ctx.Value(requestSourceKey{}).(string)
	cfg := &provider.LocalAgentConfig{Source: source, CWD: cwd, ReasoningEffort: m.ReasoningEffort}
	if adapter.account != nil {
		cfg.AccountID, err = adapter.account(e, true)
		if err != nil {
			return nil, err
		}
	}
	return &executionSnapshot{Provider: m.Provider, Model: m.Model, Protocol: adapter.protocol, Config: provider.ModelConfig{LocalAgent: cfg}}, nil
}

// Called under the host's output mutex. Acknowledge receipt to MCP immediately,
// but keep the visible tool open until the execution result is known.
func (e *Engine) submitLocalPlan(o *orchestration, turn *LocalHostTurn, args json.RawMessage) (ExternalToolReply, error) {
	call := tool.Call{SessionID: turn.SessionID, TurnID: turn.TurnID, CallID: store.NewID("call"), Name: handoffExecutionTool, Args: args}
	plan, err := o.acceptPlan(call)
	if err != nil {
		return ExternalToolReply{}, err
	}
	turn.active.mu.Lock()
	if len(turn.active.pendingSteers) > 0 {
		turn.active.mu.Unlock()
		delete(o.plans, plan)
		return ExternalToolReply{}, errors.New("read the latest user guidance before submitting the plan")
	}
	turn.active.acceptingSteers = false
	turn.active.mu.Unlock()
	turn.parts.AppendTool(provider.ToolCallChunk{Index: len(turn.parts.parts), CallID: call.CallID, Name: call.Name, ArgsDelta: string(args)})
	if err := e.commitTurnParts(turn.TurnID, turn.parts, true); err != nil {
		return ExternalToolReply{}, err
	}
	o.plan, o.call = plan, call
	e.hub.Publish(event.Event{SessionID: turn.SessionID, TurnID: turn.TurnID, Kind: event.TurnTool, CallID: call.CallID, Name: call.Name, Phase: "running", ArgsText: string(args)})
	return ExternalToolReply{Mode: store.ModeCode, Result: tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: "Plan accepted. End this prompt now. Execution has not started. Wait for the next Pudding prompt."}}, nil
}

// A hosted planner cannot block its MCP request on another model. Wait until
// the native prompt and host tools have finished, then resume with the receipt.
func (e *Engine) runHostedTurn(ctx context.Context, t hostedTurn) (store.TurnStatus, string, store.AgentMode) {
	adapter, err := e.agentAdapter(t.model.providerName)
	if err != nil {
		return store.TurnFailed, err.Error(), t.model.mode
	}
	agent := adapter.conversation(e, t.sessionID)
	flow := currentOrchestration(ctx)
	if flow != nil && flow.shared {
		// Borrow the live runtime. Its owner remains the conversation.
		flow.executor = agent
	}
	var input []store.ContentPart
	for {
		status, detail, mode := agent.prompt(ctx, e, t, input)
		if flow == nil || flow.plan == "" {
			return status, detail, mode
		}
		plan, call := flow.plan, flow.call
		flow.plan, flow.call = "", tool.Call{}
		var result tool.Result
		if status != store.TurnCompleted || ctx.Err() != nil || mode != store.ModeCode {
			if status == store.TurnCompleted {
				status, detail = store.TurnFailed, "planner did not finish in code mode"
			}
			result = executionResult(ctx, executionReport{}, fmt.Errorf("execution not started: %s", detail))
		} else {
			result = e.runAcceptedPlan(ctx, flow, call, plan)
		}
		if err := e.completeToolCall(t.sessionID, t.turnID, nil, t.parts, call, result); err != nil {
			return store.TurnFailed, err.Error(), mode
		}
		if ctx.Err() != nil {
			return store.TurnCancelled, "", mode
		}
		if status != store.TurnCompleted {
			return status, detail, mode
		}
		more, err := e.takeLocalSteers(t.turnID, t.parts, t.active, false)
		if err != nil {
			return store.TurnFailed, err.Error(), mode
		}
		input = append(store.TextPart("Pudding execution receipt. Apply any new user guidance below.\n"+result.Content), more...)
	}
}

func (e *Engine) executeHostedPlan(ctx context.Context, o *orchestration, sid, tid, plan string, users []*store.Message) (executionReport, error) {
	m := o.model
	if o.executor == nil {
		adapter, err := e.agentAdapter(m.Provider)
		if err != nil {
			return executionReport{}, err
		}
		if adapter.executor == nil {
			return executionReport{}, ErrLocalAgent
		}
		o.executor = adapter.executor()
	}
	var input []store.ContentPart
	for _, msg := range users {
		input = append(input, msg.Parts...)
	}
	input = append(input, store.TextPart("Implementation plan from the planner\n\n"+plan)...)
	work := &resolvedModel{providerName: m.Provider, model: m.Model, config: m.Config, mode: store.ModeCode}
	var report executionReport
	parts := &turnPartAccumulator{execution: &report}
	status, detail, _ := o.executor.prompt(ctx, e, hostedTurn{sid, tid, work, parts, o.active}, input)
	// A steering interrupt ends the prompt, but the executor keeps its
	// thread. A revised plan should add only the new user guidance.
	if status == store.TurnCompleted || status == store.TurnCancelled {
		o.userCount += len(users)
	}
	if reason := o.stopReason(); reason != "" && ctx.Err() == nil {
		report.pause(reason)
		return report, nil
	}
	if status != store.TurnCompleted || ctx.Err() != nil {
		return report, fmt.Errorf("%s %s: %s", m.Provider, status, detail)
	}
	if report.Status == "" {
		return report, errMissingReview
	}
	return report, nil
}
