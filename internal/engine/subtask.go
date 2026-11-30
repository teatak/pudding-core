package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

const collaborationConcurrency = 3

func (e *Engine) executeSubtask(ctx context.Context, sessionID, turnID string, mode store.AgentMode, call tool.Call) tool.Result {
	fail := func(err error) tool.Result {
		return tool.Result{CallID: call.CallID, Name: call.Name, Content: err.Error()}
	}
	if !tool.IsSubtaskTool(call.Name) {
		return fail(errors.New("unknown subsession tool"))
	}
	owner, err := e.store.ParentSessionID(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	if owner != "" {
		return fail(store.ErrInvalidSessionRelation)
	}
	if !e.pluginToolCallable(ctx, sessionID, plugin.BuiltinSubsessionID, mode) {
		return e.pluginToolUnavailableResult(ctx, sessionID, call, plugin.BuiltinSubsessionID)
	}
	var dispatchArgs childDispatch
	var sendArgs struct {
		SessionID      string `json:"session_id"`
		Prompt         string `json:"prompt"`
		ResetContext   bool   `json:"reset_context"`
		ExpectedTurnID string `json:"expected_turn_id"`
	}
	var resetArgs struct {
		SessionID      string `json:"session_id"`
		ExpectedTurnID string `json:"expected_turn_id"`
	}
	var listArgs struct {
		IncludeArchived bool   `json:"include_archived"`
		ModelProvider   string `json:"model_provider"`
	}
	var archiveArgs struct {
		SessionID string `json:"session_id"`
	}
	var emptyArgs struct{}
	var input any = &emptyArgs
	switch call.Name {
	case tool.SubtaskList:
		input = &listArgs
	case tool.SubtaskDispatch:
		input = &dispatchArgs
	case tool.SubtaskSend:
		input = &sendArgs
	case tool.SubtaskReset:
		input = &resetArgs
	case tool.SubtaskArchive, tool.SubtaskRestore:
		input = &archiveArgs
	}
	decoder := json.NewDecoder(strings.NewReader(string(call.Args)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(input); err != nil {
		return fail(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fail(errors.New("subsession tool expects one JSON object"))
	}
	var payload any
	switch call.Name {
	case tool.SubtaskList:
		if listArgs.ModelProvider != "" {
			choices, err := e.childModelChoices(ctx, sessionID, listArgs.ModelProvider)
			if err != nil {
				return fail(err)
			}
			if listArgs.ModelProvider == "*" {
				payload = map[string]any{"providers": choices}
			} else {
				payload = map[string]any{"provider": listArgs.ModelProvider, "models": choices}
			}
			break
		}
		children, err := e.ListChildSessions(ctx, sessionID)
		if err != nil {
			return fail(err)
		}
		items := make([]collaborationListItem, 0, len(children))
		archived := 0
		for _, child := range children {
			if child.ArchivedAt != nil {
				archived++
				if !listArgs.IncludeArchived {
					continue
				}
			}
			items = append(items, collaborationListItem{
				SessionID: child.Session.ID, Title: child.Session.Title, TaskTitle: child.TaskTitle,
				Status: child.Status, LatestTurnID: child.LatestTurnID, Summary: child.Summary,
				PendingApprovals: child.PendingApprovals, BackgroundProcessCount: child.Session.BackgroundProcessCount,
				PendingUserInputs: child.PendingUserInputs, ArchivedAt: child.ArchivedAt, CanArchive: child.CanArchive,
				ResultCollected: child.ResultCollected, CanReset: e.subagentCanReset(child),
			})
		}
		payload = map[string]any{"children": items, "total_count": len(children), "archived_count": archived,
			"total_limit": store.SubagentTotalLimit, "concurrency_limit": collaborationConcurrency,
			"fresh_context_limit": store.SubtaskDispatchLimit}
		if lifecycle, ok := e.store.(store.SubagentLifecycleStore); ok {
			used, err := lifecycle.SubagentFreshContextCount(ctx, sessionID, turnID)
			if err != nil {
				return fail(err)
			}
			payload.(map[string]any)["fresh_context_used"] = used
			payload.(map[string]any)["fresh_context_remaining"] = max(0, store.SubtaskDispatchLimit-used)
		}
	case tool.SubtaskDispatch:
		if strings.TrimSpace(dispatchArgs.Title) == "" || utf8.RuneCountInString(dispatchArgs.Title) > 100 || strings.TrimSpace(dispatchArgs.Prompt) == "" {
			return fail(ErrEmptyInput)
		}
		child, err := e.dispatchChild(ctx, sessionID, turnID, call.CallID, dispatchArgs, mode)
		if err != nil {
			return fail(err)
		}
		payload = child
	case tool.SubtaskSend:
		if strings.TrimSpace(sendArgs.SessionID) == "" || strings.TrimSpace(sendArgs.Prompt) == "" {
			return fail(ErrEmptyInput)
		}
		if sendArgs.ResetContext {
			result, err := e.resetSubagent(ctx, sessionID, turnID, call.CallID, sendArgs.SessionID, sendArgs.ExpectedTurnID, &sendArgs.Prompt, mode)
			if err != nil {
				return fail(err)
			}
			payload = result
		} else {
			if sendArgs.ExpectedTurnID != "" {
				return fail(errors.New("expected_turn_id requires reset_context=true"))
			}
			result, err := e.sendChild(ctx, sessionID, turnID, sendArgs.SessionID, "collaboration_"+turnID+"_"+call.CallID, sendArgs.Prompt)
			if err != nil {
				return fail(err)
			}
			payload = result
		}
	case tool.SubtaskReset:
		result, err := e.resetSubagent(ctx, sessionID, turnID, call.CallID, resetArgs.SessionID, resetArgs.ExpectedTurnID, nil, mode)
		if err != nil {
			return fail(err)
		}
		payload = result
	case tool.SubtaskArchive, tool.SubtaskRestore:
		childID := strings.TrimSpace(archiveArgs.SessionID)
		if childID == "" {
			return fail(ErrEmptyInput)
		}
		if err := e.SetSubtaskArchived(ctx, sessionID, childID, call.Name == tool.SubtaskArchive); err != nil {
			return fail(err)
		}
		payload = map[string]any{"updated": true, "session_id": childID}
	case tool.SubtaskWait:
		if err := e.waitForChildren(ctx, sessionID); err != nil {
			return fail(err)
		}
		payload = map[string]bool{"settled": true}
	case tool.SubtaskStop:
		if err := e.StopCollaboration(ctx, sessionID); err != nil {
			return fail(err)
		}
		payload = map[string]any{"stopped": true}
	default:
		return fail(errors.New("unknown subsession tool"))
	}
	content, _ := json.Marshal(payload)
	return tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: string(content)}
}

func (e *Engine) dispatchChild(ctx context.Context, parentID, turnID, callID string, args childDispatch, mode store.AgentMode) (*store.Session, error) {
	if err := e.validateChildSelection(ctx, parentID, args); err != nil {
		return nil, err
	}
	e.collaborationMu.Lock()
	// Serialize admission with stop and recheck the global plugin gate at admission.
	if err := ctx.Err(); err != nil {
		e.collaborationMu.Unlock()
		return nil, err
	}
	if !e.pluginToolCallable(ctx, parentID, plugin.BuiltinSubsessionID, mode) {
		e.collaborationMu.Unlock()
		return nil, errors.New("collaboration plugin is unavailable")
	}
	parent, err := e.store.GetSession(ctx, parentID)
	if err != nil {
		e.collaborationMu.Unlock()
		return nil, err
	}
	child := &store.Session{ID: store.NewID("session"), Title: strings.TrimSpace(args.Title), Provider: parent.Provider, Model: parent.Model, ReasoningEffort: parent.ReasoningEffort, ReasoningModelKey: parent.ReasoningModelKey, ProjectID: parent.ProjectID, ActiveMode: parent.ActiveMode, ModeLease: parent.ModeLease}
	if running := parentTurnModel(ctx); running != nil {
		child.Provider, child.Model = running.providerName, running.model
	}
	if args.Provider != "" {
		if child.Provider != args.Provider || child.Model != args.Model {
			child.ReasoningModelKey, child.ReasoningEffort = "", ""
		}
		child.Provider, child.Model = args.Provider, args.Model
	} else if child.Provider == acp.Provider {
		if err := e.useDefaultAPIForDelegation(ctx, child); err != nil {
			e.collaborationMu.Unlock()
			return nil, err
		}
	}
	// Capability grants scoped only to this parent turn do not transfer.
	for _, id := range parent.LoadedPluginIDs {
		if id != plugin.BuiltinSubsessionID {
			child.LoadedPluginIDs = append(child.LoadedPluginIDs, id)
		}
	}
	resolved, err := e.childModel(ctx, parentID, child)
	if err != nil {
		e.collaborationMu.Unlock()
		return nil, err
	}
	child.Provider, child.Model = resolved.providerName, resolved.model
	result, err := e.store.DispatchChild(ctx, store.DispatchChildInput{ParentSessionID: parentID, ParentTurnID: turnID, CallID: callID, Child: child, Input: store.QueueInputInput{SessionID: child.ID, ClientMessageID: "dispatch_" + turnID + "_" + callID, Text: args.Prompt, Provider: resolved.providerName, Model: resolved.model, Mode: resolved.mode, ModelConfig: resolved.configJSON}})
	if err == nil && !result.Duplicate {
		e.rememberQueuedRuntime(child.ID, "dispatch_"+turnID+"_"+callID, plugin.RuntimeIDFromContext(ctx))
	}
	e.collaborationMu.Unlock()
	if err != nil {
		return nil, err
	}
	e.TryDrainQueued(result.Session.ID)
	return result.Session, nil
}

// Stop affects current work, while the plugin enablement controls future capability.
func (e *Engine) StopCollaboration(ctx context.Context, parentID string) error {
	e.collaborationMu.Lock()
	defer e.collaborationMu.Unlock()
	_, err := e.store.StopCollaboration(ctx, parentID)
	if err != nil {
		return err
	}
	children, err := e.store.ListChildSessions(ctx, parentID)
	if err != nil {
		return err
	}
	for _, child := range children {
		e.cancelOne(child.ID)
		for _, process := range e.BackgroundProcesses(child.ID) {
			if process.Running {
				if _, err := e.StopBackgroundProcess(child.ID, process.ProcessID); err != nil {
					slog.Warn("stop child process", "sessionID", child.ID, "err", err)
				}
			}
		}
	}
	return nil
}

func (e *Engine) childrenBusy(ctx context.Context, parentID string) (bool, error) {
	children, err := e.store.ListChildSessions(ctx, parentID)
	if err != nil {
		return false, err
	}
	for _, child := range children {
		if child.Running {
			return true, nil
		}
		queued, err := e.store.HasQueuedInputs(ctx, child.ID)
		if err != nil {
			return false, err
		}
		if queued {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) waitForChildren(ctx context.Context, parentID string) error {
	ch, unsubscribe := e.hub.Subscribe(parentID)
	defer func() { unsubscribe() }()
	// Snapshots periodically repair a missed wakeup.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		busy, err := e.childrenBusy(ctx, parentID)
		if err != nil {
			return err
		}
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-ch:
			if !ok {
				// The hub closes a full subscriber; subscribe again for later wakeups.
				ch, unsubscribe = e.hub.Subscribe(parentID)
			}
		case <-ticker.C:
		}
	}
}

func (e *Engine) collectChildResults(ctx context.Context, parentID string) (bool, error) {
	messages, err := e.store.CollectChildResults(ctx, parentID)
	if err != nil {
		return false, err
	}
	return len(messages) > 0, nil
}

// Called after clearing a turn. Scheduling is based on queued_inputs/turns, never
// a parallel job status map. Result collection itself runs only at model-safe
// boundaries, so a child's completion cannot split a tool call/result pair.
func (e *Engine) childTurnFinished(sessionID string, status store.TurnStatus) {
	ctx := context.Background()
	parentID, err := e.store.ParentSessionID(ctx, sessionID)
	if err != nil {
		return
	}
	if parentID == "" {
		if status == store.TurnCompleted {
			e.wakeForChildResults(sessionID)
		}
		return
	}
	children, err := e.store.ListChildSessions(ctx, parentID)
	if err != nil {
		return
	}
	for _, child := range children {
		e.TryDrainQueued(child.ID)
	}
	// A cancellation must never automatically restart the main conversation.
	if status != store.TurnCancelled {
		e.wakeForChildResults(parentID)
	}
}

func (e *Engine) wakeForChildResults(parentID string) {
	if e.auxCtx.Err() != nil {
		return
	}
	ctx := context.Background()
	page, err := e.store.ListTurnsPage(ctx, parentID, "", 1)
	if err != nil || len(page.Turns) == 0 || page.Turns[len(page.Turns)-1].Status != store.TurnCompleted {
		return
	}
	// Callbacks share a wake until this result is collected. A child that
	// finishes afterwards must be able to wake the parent independently.
	childTurnID, err := e.store.NextUncollectedChildTurnID(ctx, parentID)
	if err != nil || childTurnID == "" {
		return
	}
	previous := page.Turns[len(page.Turns)-1]
	origin, _, err := e.store.LookupSubmission(ctx, parentID, previous.ClientMessageID)
	if err != nil {
		slog.Warn("read parent turn for child results", "err", err)
		return
	}
	if origin != nil && len(origin.ModelConfig) > 0 {
		var cfg provider.ModelConfig
		if err := json.Unmarshal(origin.ModelConfig, &cfg); err != nil {
			slog.Warn("read parent model for child results", "err", err)
			return
		}
		ctx = WithRequestSource(ctx, childOrigin(cfg))
	}
	_, err = e.Submit(ctx, SubmitInput{collaborationWake: origin, SessionID: parentID, ClientMessageID: "collaboration_wake_" + childTurnID + "_", Kind: "system", Text: "Child conversations have updated results. Review the latest canonical child results and continue the user's task. Do not repeat completed actions."})
	if err != nil && !errors.Is(err, ErrTurnRunning) && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, errAntigravityInteractiveOnly) {
		slog.Warn("wake parent for child results", "sessionID", parentID, "err", err)
	}
}

func (e *Engine) childSlotAvailable(ctx context.Context, sessionID string) (bool, error) {
	parentID, err := e.store.ParentSessionID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if parentID == "" {
		return true, nil
	}
	children, err := e.store.ListChildSessions(ctx, parentID)
	if err != nil {
		return false, err
	}
	running := 0
	for _, child := range children {
		if child.Running {
			if child.ID == sessionID {
				return true, nil
			}
			running++
		}
	}
	return running < collaborationConcurrency, nil
}

func collaborationContextError(err error) string { return fmt.Sprintf("collaboration: %v", err) }

func (e *Engine) sendChild(ctx context.Context, parentID, parentTurnID, childID, clientID, text string) (*SubmitResult, error) {
	if strings.TrimSpace(text) == "" {
		return nil, ErrEmptyInput
	}
	owner, err := e.store.ParentSessionID(ctx, childID)
	if err != nil {
		return nil, err
	}
	if owner != parentID {
		return nil, store.ErrInvalidSessionRelation
	}
	child, err := e.store.GetSession(ctx, childID)
	if err != nil {
		return nil, err
	}
	resolved, err := e.childModel(ctx, parentID, child)
	if err != nil {
		return nil, err
	}
	result, err := e.store.QueueChildInput(ctx, parentID, parentTurnID, store.QueueInputInput{SessionID: childID, ClientMessageID: clientID, Text: text, Provider: resolved.providerName, Model: resolved.model, Mode: resolved.mode, ModelConfig: resolved.configJSON})
	if err != nil {
		return nil, err
	}
	if result.ExistingTurn != nil {
		return &SubmitResult{TurnID: result.ExistingTurn.ID, Duplicate: true}, nil
	}
	e.rememberQueuedRuntime(childID, clientID, plugin.RuntimeIDFromContext(ctx))
	e.TryDrainQueued(childID)
	return &SubmitResult{Queued: true, Duplicate: result.Duplicate, ClientMessageID: clientID, Status: string(result.Input.Status)}, nil
}
