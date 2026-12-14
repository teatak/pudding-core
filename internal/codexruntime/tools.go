package codexruntime

import (
	"context"
	"encoding/json"
)

// Item is the subset of the official ThreadItem used for transcript presentation.
// Keep the original item alongside it for the MCP details view.
type Item struct {
	Text                                         string
	ID, Type, Server, Tool, Status, Command, Cwd string
	Arguments, Changes                           json.RawMessage
	ExitCode                                     *int
}

type CommandAction struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Path    string `json:"path,omitempty"`
}

type Approval struct {
	ThreadID, TurnID, ItemID        string
	Kind                            string
	Command, Cwd, Reason, GrantRoot string
	CommandActions                  []CommandAction
	NetworkApprovalContext          json.RawMessage
	AdditionalPermissions           *json.RawMessage
	ProposedExecpolicyAmendment     []string
	AvailableDecisions              []json.RawMessage
}

// AllowsCommandReview excludes human checkpoints, stdin and separate grants.
// Older servers omitted both kind and availableDecisions for ordinary commands.
func (a Approval) AllowsCommandReview() bool {
	if (a.Kind != "" && a.Kind != "command") || a.GrantRoot != "" || a.AdditionalPermissions != nil ||
		(len(a.NetworkApprovalContext) > 0 && string(a.NetworkApprovalContext) != "null") {
		return false
	}
	if a.AvailableDecisions == nil {
		return true
	}
	for _, raw := range a.AvailableDecisions {
		var label string
		if json.Unmarshal(raw, &label) == nil && label == "accept" {
			return true
		}
	}
	return false
}

// AllowsSessionDecision reports whether this approval prompt accepts Codex's
// in-process session decision ("acceptForSession"). Managed human checkpoints
// and writeStdin prompts require a fresh decision, as do prompts whose server
// availableDecisions explicitly exclude reusable approval choices.
func (a Approval) AllowsSessionDecision(method string) bool {
	if method == "item/fileChange/requestApproval" {
		return true
	}
	if a.Kind == "humanCommand" || a.Kind == "writeStdin" {
		return false
	}
	if len(a.AvailableDecisions) == 0 {
		return true
	}
	for _, raw := range a.AvailableDecisions {
		var label string
		if json.Unmarshal(raw, &label) == nil {
			if label == "acceptForSession" {
				return true
			}
			continue
		}
		var obj map[string]json.RawMessage
		if json.Unmarshal(raw, &obj) == nil {
			if _, ok := obj["acceptWithExecpolicyAmendment"]; ok {
				return true
			}
		}
	}
	return false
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
