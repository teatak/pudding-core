package engine

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/tool"
)

type codexToolTurn struct {
	engine            *Engine
	sessionID, turnID string
	parts             *turnPartAccumulator
	calls             map[string]tool.Call
	order             []string
}

func (t *codexToolTurn) update(item codexruntime.Item, raw json.RawMessage, completed, cancelled bool) error {
	if item.ID == "" {
		return nil
	}
	var name string
	var args json.RawMessage
	switch item.Type {
	case "commandExecution":
		name = "codex.commandExecution"
		args = mustJSON(map[string]string{"command": item.Command, "cwd": item.Cwd})
	case "fileChange":
		name = "codex.fileChange"
		args = mustJSON(map[string]any{"changes": item.Changes})
	case "mcpToolCall":
		if item.Server == codexruntime.HostName && (item.Tool == "pudding_call" || item.Tool == "pudding_tools") {
			name = "codex." + item.Tool
		} else {
			name = "codex.mcpToolCall"
		}
		args = item.Arguments
	default:
		return nil
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	e := t.engine
	call, exists := t.calls[item.ID]
	if !exists {
		call = tool.Call{CallID: "codex:" + item.ID, Name: name, Args: args}
		t.order = append(t.order, item.ID)
		t.parts.AppendTool(provider.ToolCallChunk{Index: len(t.parts.parts), CallID: call.CallID, Name: name, ArgsDelta: string(args)})
		if err := e.commitTurnParts(t.turnID, t.parts, true); err != nil {
			return err
		}
		e.hub.Publish(event.Event{SessionID: t.sessionID, TurnID: t.turnID, Kind: event.TurnTool, CallID: call.CallID, Name: name, Phase: "running", ArgsText: string(args)})
	} else if !bytes.Equal(call.Args, args) {
		call.Args = args
		t.parts.ReplaceToolArguments(call.CallID, args)
		if err := e.store.UpdateTurnToolArguments(context.Background(), t.turnID, call.CallID, args); err != nil {
			return err
		}
		e.hub.Publish(event.Event{SessionID: t.sessionID, TurnID: t.turnID, Kind: event.TurnTool, CallID: call.CallID, Name: name, Phase: "running", ArgsText: string(args)})
	}
	t.calls[item.ID] = call
	if !completed {
		return nil
	}
	delete(t.calls, item.ID)
	ok := item.Status == "completed" && (item.ExitCode == nil || *item.ExitCode == 0)
	result := tool.Result{CallID: call.CallID, Name: name, Ok: ok, Content: string(raw)}
	if !ok && cancelled {
		result.SummaryKind = tool.SummaryCancelled
	}
	return e.completeToolCall(t.sessionID, t.turnID, nil, t.parts, call, result)
}

func (t *codexToolTurn) finish(cancelled bool) error {
	for _, key := range t.order {
		call, open := t.calls[key]
		if !open {
			continue
		}
		result := tool.Result{CallID: call.CallID, Name: call.Name, Content: "Codex ended before this tool returned"}
		if cancelled {
			result.SummaryKind = tool.SummaryCancelled
			result.Content = "cancelled"
		}
		if err := t.engine.completeToolCall(t.sessionID, t.turnID, nil, t.parts, call, result); err != nil {
			return err
		}
	}
	return nil
}

func (t *codexToolTurn) permission(ctx context.Context, method string, p codexruntime.Approval) string {
	name := "fileChange"
	input := map[string]any{}
	if method == "item/commandExecution/requestApproval" {
		name = "commandExecution"
		input["command"] = p.Command
		input["cwd"] = p.Cwd
	} else if call, ok := t.calls[p.ItemID]; ok {
		// Preserve the proposed paths and diff in the native file approval.
		var proposal struct{ Changes json.RawMessage }
		if json.Unmarshal(call.Args, &proposal) == nil {
			input["changes"] = proposal.Changes
		}
	}
	if len(p.NetworkApprovalContext) > 0 && string(p.NetworkApprovalContext) != "null" {
		input["networkApprovalContext"] = p.NetworkApprovalContext
	}
	if p.GrantRoot != "" {
		input["grantRoot"] = p.GrantRoot
	}
	if p.Reason != "" {
		input["reason"] = p.Reason
	}
	permission := acp.Permission{
		ToolCall: acp.Update{ToolCallID: p.ItemID, Name: name, Title: p.Reason, RawInput: mustJSON(input)},
		Options:  []acp.PermissionOption{{ID: "accept", Name: "Allow", Kind: "allow_once"}, {ID: "decline", Name: "Deny", Kind: "reject_once"}},
	}
	out := t.engine.requestAgentPermission(ctx, t.sessionID, t.turnID, "Codex", "codex:"+p.ItemID, permission)
	if out.Outcome == "selected" {
		return out.OptionID
	}
	return "cancel"
}
