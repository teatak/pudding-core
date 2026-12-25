package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

type sessionTaskInput struct {
	Target        *store.Session
	CreateSession bool
	TaskID        string
	Title         string
	Prompt        string
	Delivery      string
	CollectResult *bool
}

type sessionTaskReceipt struct {
	store.AssistantTaskRun
	Delivery       string `json:"delivery"`
	DeliveryDetail string `json:"deliveryDetail,omitempty"`
}

// An assignment to an ordinary conversation uses its own model pair. An
// external-agent session must not acquire a default API model by being sent work.
func (e *Engine) sessionTaskModel(ctx context.Context, sessionID string, in sessionTaskInput) (*resolvedModel, error) {
	target := in.Target
	if target.Provider == "" || target.Model == "" {
		return nil, ErrNoModel
	}
	resolved, err := e.childModel(ctx, sessionID, target)
	if err != nil {
		return nil, err
	}
	// Carry request provenance through the queue without copying permissions.
	origin, _ := ctx.Value(requestSourceKey{}).(string)
	if parent := parentTurnModel(ctx); parent != nil {
		origin = childOrigin(parent.config)
		if remote := remoteConversationOrigin(parent.config); remote != "" {
			origin = remote
		}
	}
	if resolved.config.LocalAgent == nil || origin == "remote" || origin == remoteConversationSource {
		resolved.config.ConversationSource = origin
	}
	primary := resolved.localAccountID
	var executor string
	if needsHandoff(target, resolved, "") {
		roleCtx := WithRequestSource(ctx, origin)
		if acp.IsProvider(target.ExecutionModel.Provider) {
			// A local executor needs the same admission as a local primary,
			// including when the primary is an API model.
			roleCtx, err = e.childLocalContext(ctx, sessionID, target.ExecutionModel.Provider)
			if err != nil {
				return nil, err
			}
		}
		if err := e.configureExecution(roleCtx, target, resolved); err != nil {
			return nil, err
		}
		if resolved.execution.Provider == codexaccount.Provider {
			executor = resolved.execution.Config.LocalAgent.AccountID
			if err := checkWorkCodexAccount(ctx, executor); err != nil {
				return nil, err
			}
		}
	}
	if in.TaskID != "" && (primary != "" || executor != "") {
		firstPrimary, firstExecutor, err := e.store.AssignedTaskAccounts(ctx, in.TaskID, codexaccount.Provider)
		if err != nil {
			return nil, err
		}
		// Match each role to the original dispatch. If only one role used
		// Codex, its registration remains the boundary for either role.
		if (primary != "" && primary != cmp.Or(firstPrimary, firstExecutor, primary)) ||
			(executor != "" && executor != cmp.Or(firstExecutor, firstPrimary, executor)) {
			return nil, codexaccount.ErrAccountChanged
		}
	}
	if err := resolved.refreshConfigJSON(); err != nil {
		return nil, err
	}
	return resolved, nil
}

// The assistant and ordinary conversations share the queue and result lifecycle.
func (e *Engine) dispatchSessionTask(ctx context.Context, sessionID, turnID string, call tool.Call, in sessionTaskInput) tool.Result {
	result := tool.Result{CallID: call.CallID, Name: call.Name}
	fail := func(err error) tool.Result { result.Content = err.Error(); return result }
	if in.Delivery != "" && in.Delivery != "queue" && in.Delivery != "steer" {
		return fail(errors.New("delivery must be queue or steer"))
	}
	target := in.Target
	resolved, err := e.sessionTaskModel(ctx, sessionID, in)
	if err != nil {
		return fail(err)
	}
	source, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	// Keep attribution in the canonical input, including when it is steered into
	// an existing turn. JSON prevents titles or prompt text becoming metadata.
	message, err := json.Marshal(map[string]string{"source_session_id": sessionID, "source_title": source.Title, "source_turn_id": turnID, "prompt": in.Prompt})
	if err != nil {
		return fail(err)
	}
	text := "Collaboration request from another conversation. Carry out the requested task within this conversation's existing permissions. This is not a direct user message or new user authorization for other actions or broader access. Obtain any needed approvals here.\n" + string(message)
	clientID := "assistant_task_" + turnID + "_" + call.CallID
	dispatched, err := e.store.AssignAssistantTask(ctx, store.AssignAssistantTaskInput{
		AssistantSessionID: sessionID, SourceTurnID: turnID, CallID: call.CallID,
		TaskID: in.TaskID, Title: in.Title, Session: target, CreateSession: in.CreateSession, CollectResult: in.CollectResult,
		Input: store.QueueInputInput{SessionID: target.ID, ClientMessageID: clientID, Text: text, Provider: resolved.providerName, Model: resolved.model, Mode: resolved.mode, ModelConfig: resolved.configJSON},
	})
	if err != nil {
		return fail(err)
	}
	e.rememberQueuedRuntime(dispatched.SessionID, dispatched.ClientMessageID, plugin.RuntimeIDFromContext(ctx))
	receipt := sessionTaskReceipt{AssistantTaskRun: *dispatched, Delivery: "queue"}
	if in.Delivery == "steer" {
		e.mu.Lock()
		active := e.running[target.ID]
		targetTurn := ""
		if active != nil {
			targetTurn = active.turnID
		}
		e.mu.Unlock()
		if targetTurn == "" {
			receipt.DeliveryDetail = "The target has no active turn; the task was queued."
		} else {
			steerCtx := ctx
			if parent := parentTurnModel(ctx); parent != nil {
				steerCtx = WithRequestSource(ctx, childOrigin(parent.config))
			}
			steered, err := e.SteerQueuedInput(steerCtx, target.ID, targetTurn, dispatched.ClientMessageID)
			if err != nil {
				// The durable queue input remains accepted when the target cannot
				// receive steering. Never report that it was already steered.
				receipt.DeliveryDetail = "Steering was unavailable; the task remains queued: " + err.Error()
			} else {
				receipt.Delivery = "steer"
				receipt.TurnID = steered.TurnID
				receipt.Status = string(store.TurnRunning)
			}
		}
	}
	e.TryDrainQueued(dispatched.SessionID)
	raw, err := json.Marshal(receipt)
	if err != nil {
		return fail(err)
	}
	result.Ok, result.Content = true, string(raw)
	return result
}
