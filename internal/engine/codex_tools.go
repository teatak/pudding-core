package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/tool"
)

type codexToolTurn struct {
	engine               *Engine
	sessionID, turnID    string
	cwd, pendingFileEdit string
	parts                *turnPartAccumulator
	calls                map[string]tool.Call
	order                []string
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
		if agenthost.IsGateway(item.Server, item.Tool) {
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
		if err := e.replaceNativeToolCall(t.turnID, t.parts, call); err != nil {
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
	var changePaths []string
	var command *agentCommand
	if method == "item/commandExecution/requestApproval" {
		name = "commandExecution"
		input["command"] = p.Command
		input["cwd"] = p.Cwd
		if p.AllowsCommandReview() {
			// An on-request approval can allow Codex to leave its sandbox.
			command = &agentCommand{name: "codex.commandExecution", command: p.Command, cwd: p.Cwd, host: true}
		}
	} else if call, ok := t.calls[p.ItemID]; ok {
		// Preserve the proposed paths and diff in the native file approval.
		var proposal struct{ Changes json.RawMessage }
		if json.Unmarshal(call.Args, &proposal) == nil {
			input["changes"] = proposal.Changes
			changePaths = codexFileChangePaths(proposal.Changes, false)
			if len(changePaths) > 0 {
				input["paths"] = changePaths
			}
		}
	}
	if len(p.NetworkApprovalContext) > 0 && string(p.NetworkApprovalContext) != "null" {
		input["networkApprovalContext"] = p.NetworkApprovalContext
	}
	if p.GrantRoot != "" {
		input["grantRoot"] = p.GrantRoot
	}
	if p.AdditionalPermissions != nil {
		input["additionalPermissions"] = p.AdditionalPermissions
	}
	if p.Reason != "" {
		input["reason"] = p.Reason
	}
	options := []acp.PermissionOption{
		{ID: "accept", Name: "Allow", Kind: "allow_once"},
	}
	if p.AllowsSessionDecision(method) {
		target := codexSessionApprovalTarget(method, p, changePaths)
		if target == "" {
			target = "Allow for session"
		}
		options = append(options, acp.PermissionOption{ID: "acceptForSession", Name: target, Kind: "allow_session"})
	}
	options = append(options, acp.PermissionOption{ID: "decline", Name: "Deny", Kind: "reject_once"})
	permission := acp.Permission{
		ToolCall: acp.Update{ToolCallID: p.ItemID, Name: name, Title: p.Reason, RawInput: mustJSON(input)},
		Options:  options,
	}
	out := t.engine.requestAgentPermission(ctx, t.sessionID, t.turnID, "Codex", "codex:"+p.ItemID, permission, command)
	if out.Outcome == "selected" {
		return out.OptionID
	}
	return "cancel"
}

func codexFileChangePaths(raw json.RawMessage, includeMoves bool) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var items []struct {
		Path string          `json:"path"`
		Kind json.RawMessage `json:"kind"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	paths := make([]string, 0, len(items))
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		if _, dup := seen[path]; dup {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	for _, item := range items {
		if !includeMoves {
			add(strings.TrimSpace(item.Path))
			continue
		}
		add(item.Path)
		var kind struct {
			MovePath      string `json:"move_path"`
			MovePathCamel string `json:"movePath"`
		}
		if json.Unmarshal(item.Kind, &kind) == nil {
			add(kind.MovePath)
			add(kind.MovePathCamel)
		}
	}
	return paths
}

func codexSessionApprovalTarget(method string, p codexruntime.Approval, changePaths []string) string {
	if method == "item/commandExecution/requestApproval" {
		if len(p.NetworkApprovalContext) > 0 && string(p.NetworkApprovalContext) != "null" {
			var netCtx struct {
				Host     string `json:"host"`
				Protocol string `json:"protocol"`
			}
			if json.Unmarshal(p.NetworkApprovalContext, &netCtx) == nil && strings.TrimSpace(netCtx.Host) != "" {
				host := strings.TrimSpace(netCtx.Host)
				if proto := strings.TrimSpace(netCtx.Protocol); proto != "" {
					return compactApprovalTarget(proto + "://" + host)
				}
				return compactApprovalTarget(host)
			}
		}
		if len(p.CommandActions) == 1 && strings.TrimSpace(p.CommandActions[0].Command) != "" {
			return compactApprovalTarget(p.CommandActions[0].Command)
		}
		if strings.TrimSpace(p.Command) != "" {
			return compactApprovalTarget(p.Command)
		}
		return ""
	}
	if strings.TrimSpace(p.GrantRoot) != "" {
		return compactApprovalTarget(p.GrantRoot)
	}
	if len(changePaths) == 1 {
		return compactApprovalTarget(changePaths[0])
	}
	if len(changePaths) > 1 {
		return compactApprovalTarget(fmt.Sprintf("%s (+%d)", changePaths[0], len(changePaths)-1))
	}
	return ""
}

func compactApprovalTarget(raw string) string {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return ""
	}
	text := strings.Join(fields, " ")
	const maxRunes = 72
	runes := []rune(text)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes-1]) + "…"
	}
	return text
}
