package codexruntime

import (
	"context"
	"encoding/json"
)

// Item is the subset of the official ThreadItem used for transcript presentation.
// Keep the original item alongside it for the MCP details view.
type Item struct {
	ID, Type, Server, Tool, Status, Command, Cwd string
	Arguments, Changes                           json.RawMessage
	ExitCode                                     *int
}

type Approval struct {
	ThreadID, TurnID, ItemID        string
	Command, Cwd, Reason, GrantRoot string
	NetworkApprovalContext          json.RawMessage
}

func (c *Client) answerApproval(ctx context.Context, thread, turnID string, m message, ask func(context.Context, string, Approval) string) error {
	switch m.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
	default:
		return c.reject(m)
	}
	var p Approval
	if err := json.Unmarshal(m.Params, &p); err != nil {
		return err
	}
	decision := "cancel"
	if ask != nil && ctx.Err() == nil && p.ThreadID == thread && p.TurnID == turnID && p.ItemID != "" {
		decision = ask(ctx, m.Method, p)
	}
	return c.send(map[string]any{"id": m.ID, "result": map[string]string{"decision": decision}})
}
