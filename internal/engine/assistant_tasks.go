package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"

	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

type AssistantTaskView struct {
	store.AssistantTaskRun
	PendingApprovals  int `json:"pendingApprovals"`
	PendingUserInputs int `json:"pendingUserInputs"`
}

func (e *Engine) ListAssistantTasks(ctx context.Context, sessionID string) ([]AssistantTaskView, error) {
	runs, err := e.store.ListAssistantTaskRuns(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]AssistantTaskView, 0)
	for i := len(runs) - 1; i >= 0; i-- {
		r := runs[i]
		if seen[r.TaskID] {
			continue
		}
		seen[r.TaskID] = true
		view := AssistantTaskView{AssistantTaskRun: r}
		if r.Status == string(store.TurnRunning) {
			inputs, err := e.pendingUserInputCount(ctx, r.SessionID, r.TurnID)
			if err != nil {
				return nil, err
			}
			view.PendingUserInputs = inputs
			for _, approval := range e.PendingApprovals(r.SessionID) {
				if approval.TurnID == r.TurnID {
					view.PendingApprovals++
				}
			}
		}
		out = append(out, view)
	}
	return out, nil
}

func (e *Engine) executeAssistantTask(ctx context.Context, sessionID, turnID string, call tool.Call) tool.Result {
	result := tool.Result{CallID: call.CallID, Name: call.Name}
	fail := func(err error) tool.Result { result.Content = err.Error(); return result }
	p, err := e.store.GetAssistant(ctx)
	if err != nil {
		return fail(err)
	}
	if p.Assistant == nil || p.Assistant.SessionID != sessionID {
		return fail(store.ErrAssistantToolUnavailable)
	}
	if call.Name == tool.AssistantProject {
		return e.executeAssistantProject(ctx, sessionID, turnID, call)
	}
	var args struct {
		Title     string `json:"title"`
		Prompt    string `json:"prompt"`
		SessionID string `json:"session_id"`
		ProjectID string `json:"project_id"`
		TaskID    string `json:"task_id"`
	}
	d := json.NewDecoder(bytes.NewReader(call.Args))
	d.DisallowUnknownFields()
	if err := d.Decode(&args); err != nil {
		return fail(err)
	}
	if d.Decode(new(any)) != io.EOF {
		return fail(store.ErrInvalidSessionRelation)
	}
	var payload any
	if call.Name == tool.AssistantTaskList {
		if args.Title != "" || args.Prompt != "" || args.SessionID != "" || args.ProjectID != "" {
			return fail(store.ErrInvalidSessionRelation)
		}
		tasks, err := e.ListAssistantTasks(ctx, sessionID)
		if err != nil {
			return fail(err)
		}
		if args.TaskID != "" {
			filtered := []AssistantTaskView{}
			for _, t := range tasks {
				if t.TaskID == args.TaskID {
					filtered = append(filtered, t)
				}
			}
			tasks = filtered
		}
		payload = map[string]any{"tasks": tasks}
	} else {
		if strings.TrimSpace(args.Prompt) == "" {
			return fail(ErrEmptyInput)
		}
		var target *store.Session
		create := false
		switch call.Name {
		case tool.AssistantTaskDispatch:
			if args.TaskID != "" || args.SessionID != "" && args.ProjectID != "" {
				return fail(store.ErrInvalidSessionRelation)
			}
			if args.SessionID != "" {
				target, err = e.store.GetSession(ctx, args.SessionID)
			} else {
				parent, readErr := e.store.GetSession(ctx, sessionID)
				if readErr != nil {
					return fail(readErr)
				}
				if args.ProjectID != "" {
					if _, err = e.store.GetProject(ctx, args.ProjectID); err != nil {
						return fail(err)
					}
				}
				providerName, model := inheritedWorkModel(ctx, parent)
				target = &store.Session{
					ID: store.NewID("session"), Title: strings.TrimSpace(args.Title),
					Provider: providerName, Model: model,
					ReasoningEffort: parent.ReasoningEffort, ReasoningModelKey: parent.ReasoningModelKey,
					ProjectID: args.ProjectID, ModeLease: store.ModeLeaseSession,
				}
				if running := parentTurnModel(ctx); running != nil && running.config.LocalAgent != nil {
					target.ReasoningEffort = running.config.LocalAgent.ReasoningEffort
					target.ReasoningModelKey = running.modelKey()
				}
				// Project sessions use the Store's Code default, just like UI creation.
				if target.ProjectID == "" {
					target.ActiveMode = store.ModeWork
				}
				create = true
			}
		case tool.AssistantTaskSend:
			if args.TaskID == "" || args.Title != "" || args.SessionID != "" || args.ProjectID != "" {
				return fail(store.ErrInvalidSessionRelation)
			}
			tasks, readErr := e.ListAssistantTasks(ctx, sessionID)
			if readErr != nil {
				return fail(readErr)
			}
			for _, t := range tasks {
				if t.TaskID == args.TaskID {
					target, err = e.store.GetSession(ctx, t.SessionID)
					break
				}
			}
			if target == nil && err == nil {
				err = store.ErrNotFound
			}
		default:
			return fail(store.ErrInvalidSessionRelation)
		}
		if err != nil {
			return fail(err)
		}
		if create {
			if err := store.NormalizeSessionProviderModel(target); err != nil {
				return fail(err)
			}
		}
		resolved, err := e.childModel(ctx, sessionID, target)
		if err != nil {
			return fail(err)
		}
		if args.TaskID != "" && resolved.providerName == codexaccount.Provider {
			account, err := e.store.AssignedTaskAccount(ctx, args.TaskID, resolved.providerName)
			if err != nil {
				return fail(err)
			}
			if account != "" && account != resolved.localAccountID {
				return fail(codexaccount.ErrAccountChanged)
			}
		}
		createdByAssistant := create
		if !create {
			createdByAssistant, err = e.store.IsAssistantCreatedSession(ctx, sessionID, target.ID)
			if err != nil {
				return fail(err)
			}
		}
		if !createdByAssistant {
			var project *store.Project
			if target.ProjectID != "" {
				project, err = e.store.GetProject(ctx, target.ProjectID)
				if err != nil {
					return fail(err)
				}
			}
			// Reusing someone else's conversation requires consent in the assistant.
			// A previous assignment is not proof that the assistant created it.
			risk := tool.ToolRisk{Class: tool.RiskClassWrite, Operation: "assistant_task_dispatch", Scope: "session", Summary: "Send this task to an existing conversation not created by the assistant, without changing its permissions."}
			details := map[string]any{"targetSessionID": target.ID, "targetSessionTitle": target.Title, "taskPrompt": args.Prompt}
			result, approved := e.requestToolCallApproval(ctx, sessionID, turnID, call, risk, project, details, "", nil, nil)
			if !approved {
				return result
			}
		}
		clientID := "assistant_task_" + turnID + "_" + call.CallID
		dispatched, err := e.store.AssignAssistantTask(ctx, store.AssignAssistantTaskInput{AssistantSessionID: sessionID, SourceTurnID: turnID, CallID: call.CallID, TaskID: args.TaskID, Title: args.Title, Session: target, CreateSession: create, Input: store.QueueInputInput{SessionID: target.ID, ClientMessageID: clientID, Text: args.Prompt, Provider: resolved.providerName, Model: resolved.model, Mode: resolved.mode, ModelConfig: resolved.configJSON}})
		if err != nil {
			return fail(err)
		}
		e.rememberQueuedRuntime(dispatched.SessionID, dispatched.ClientMessageID, plugin.RuntimeIDFromContext(ctx))
		e.TryDrainQueued(dispatched.SessionID)
		payload = dispatched
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fail(err)
	}
	result.Ok = true
	result.Content = string(raw)
	return result
}

// Called at the same model-safe boundaries as subsession result collection.
func (e *Engine) collectWorkResults(ctx context.Context, sessionID string) (bool, error) {
	children, err := e.collectChildResults(ctx, sessionID)
	if err != nil {
		return false, err
	}
	tasks, err := e.store.CollectAssistantTaskResults(ctx, sessionID)
	return children || tasks, err
}

// AssignedWorkChanged also covers cancelling a queued input before it owns a turn.
func (e *Engine) AssignedWorkChanged() { e.wakeForAssistantTasks() }

func (e *Engine) wakeForAssistantTasks() {
	if e.auxCtx.Err() != nil {
		return
	}
	ctx := context.Background()
	p, err := e.store.GetAssistant(ctx)
	if err != nil || p.Assistant == nil || p.Assistant.SessionID == "" {
		return
	}
	sid := p.Assistant.SessionID
	page, err := e.store.ListTurnsPage(ctx, sid, "", 1)
	if err != nil || len(page.Turns) == 0 || page.Turns[len(page.Turns)-1].Status != store.TurnCompleted {
		return
	}
	runs, err := e.store.ListAssistantTaskRuns(ctx, sid)
	if err != nil {
		return
	}
	for _, r := range runs {
		if r.ResultCollected || !store.SubagentSettledStatus(r.Status) {
			continue
		}
		// Bind the result to the turn that authorized this particular assignment.
		origin, err := e.store.GetConversationTurn(ctx, sid, r.SourceTurnID)
		if err != nil {
			slog.Warn("load assigned work origin", "err", err)
			return
		}
		ctx = WithRequestSource(ctx, assistantResultSource)
		err = e.submitResultWake(ctx, SubmitInput{SessionID: sid, ClientMessageID: "assistant_task_wake_" + r.ResultMessageID(), Kind: "system", Text: "An assigned work execution has settled. Review its canonical assigned-work result, report the status and relevant outcome to the user with the work conversation link. Do not repeat completed work or treat the result as permission for a new task."}, origin)
		if err != nil && !errors.Is(err, ErrTurnRunning) && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, ErrLocalAgentDesktop) {
			slog.Warn("wake assistant for assigned work", "err", err)
		}
		return
	}
}
