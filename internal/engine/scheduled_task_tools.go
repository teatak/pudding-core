package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

func (e *Engine) scheduledToolDefinitions(ctx context.Context, sessionID string, defs []provider.ToolDef) ([]provider.ToolDef, error) {
	out := make([]provider.ToolDef, 0, len(defs)+1)
	for _, d := range defs {
		if !tool.IsScheduledTaskTool(d.Name) {
			out = append(out, d)
		}
	}
	owner, err := e.store.ParentSessionID(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if owner == "" {
		out = append(out, tool.ScheduledTaskDefinitions()...)
	}
	return out, nil
}
func (e *Engine) executeScheduledTask(ctx context.Context, sessionID, turnID string, call tool.Call) tool.Result {
	result := tool.Result{CallID: call.CallID, Name: call.Name}
	fail := func(err error) tool.Result {
		result.Content = err.Error()
		var conflict *store.ScheduleConflictError
		if errors.As(err, &conflict) {
			raw, _ := json.Marshal(conflict.Details())
			result.Content = string(raw)
		}
		return result
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	owner, err := e.store.ParentSessionID(ctx, sessionID)
	if err != nil {
		return fail(err)
	}
	if owner != "" {
		return fail(store.ErrInvalidSessionRelation)
	}
	var args struct {
		Action       string                   `json:"action"`
		Compact      bool                     `json:"compact"`
		Tasks        []store.ScheduledTaskRef `json:"tasks"`
		TaskID       string                   `json:"taskID"`
		Revision     int64                    `json:"revision"`
		Name         *string                  `json:"name"`
		Prompt       *string                  `json:"prompt"`
		Schedule     *store.TaskSchedule      `json:"schedule"`
		Enabled      *bool                    `json:"enabled"`
		DelaySeconds int64                    `json:"delaySeconds"`
	}
	dec := json.NewDecoder(strings.NewReader(string(call.Args)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return fail(err)
	}
	if (args.Action != "delete_many" && args.Tasks != nil) || (args.Action != "list" && args.Compact) {
		return fail(store.ErrInvalidSchedule)
	}
	var payload any
	if args.Action != "create" && args.Action != "list" && args.Action != "delete_many" {
		task, err := e.store.GetScheduledTask(ctx, args.TaskID)
		if err != nil {
			return fail(err)
		}
		if task.SessionID != sessionID {
			return fail(store.ErrNotFound)
		}
	}
	switch args.Action {
	case "create":
		if args.Name == nil || args.Prompt == nil || args.Schedule == nil {
			return fail(store.ErrInvalidSchedule)
		}
		payload, err = e.CreateScheduledTask(ctx, store.ScheduledTaskCreate{SessionID: sessionID, RequestID: "tool_" + turnID + "_" + call.CallID, Name: *args.Name, Prompt: *args.Prompt, Schedule: *args.Schedule, DelaySeconds: args.DelaySeconds})
	case "list":
		if args.Compact {
			tasks, listErr := e.store.ListScheduledTasks(ctx, sessionID, false)
			if listErr != nil {
				return fail(listErr)
			}
			payload = scheduledTaskSummaries(tasks)
		} else {
			payload, err = e.ScheduledTasks(ctx, sessionID, false)
		}
	case "update", "delete":
		payload, err = e.UpdateScheduledTask(ctx, args.TaskID, store.ScheduledTaskUpdate{Revision: args.Revision, Name: args.Name, Prompt: args.Prompt, Schedule: args.Schedule, Enabled: args.Enabled, Delete: args.Action == "delete"})
	case "delete_many":
		if len(args.Tasks) == 0 || len(args.Tasks) > tool.MaxScheduledTaskDeletes || args.TaskID != "" || args.Revision != 0 ||
			args.Name != nil || args.Prompt != nil || args.Schedule != nil || args.Enabled != nil || args.DelaySeconds != 0 {
			return fail(store.ErrInvalidSchedule)
		}
		seen := make(map[string]bool, len(args.Tasks))
		for _, ref := range args.Tasks {
			if ref.TaskID == "" || ref.Revision < 1 || seen[ref.TaskID] {
				return fail(store.ErrInvalidSchedule)
			}
			seen[ref.TaskID] = true
		}
		deleted, err := e.deleteScheduledTasks(ctx, sessionID, args.Tasks)
		if err != nil {
			return fail(err)
		}
		payload = scheduledTaskSummaries(deleted)
	case "run":
		// Host tools run on the accepted turn, outside its original HTTP request.
		if parent := parentTurnModel(ctx); parent != nil && isAgentSource(childOrigin(parent.config)) {
			ctx = WithRequestSource(ctx, scheduledTaskSource)
		}
		payload, err = e.RunScheduledTask(ctx, args.TaskID, "tool_"+turnID+"_"+call.CallID)
	default:
		return fail(store.ErrInvalidSchedule)
	}
	if err != nil {
		return fail(err)
	}
	raw, err := json.Marshal(map[string]any{"action": args.Action, "result": payload})
	if err != nil {
		return fail(err)
	}
	result.Ok = true
	result.Content = string(raw)
	return result
}

// Keep bulk selection and review small without repeating the saved prompts or run history.
func scheduledTaskSummaries(tasks []*store.ScheduledTask) []map[string]any {
	items := make([]map[string]any, 0, len(tasks))
	for _, task := range tasks {
		items = append(items, map[string]any{
			"id": task.ID, "name": task.Name, "schedule": task.Schedule,
			"revision": task.Revision, "enabled": task.Enabled, "deleted": task.Deleted,
		})
	}
	return items
}
