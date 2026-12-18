package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/projectpath"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// This is only called for session/request_permission in ordinary ACP chats.
// Notifications describe activity, never a request to authorize or run it.
func (e *Engine) requestStandardACPPermission(ctx context.Context, call tool.Call, secret, source string, p acp.Permission) acp.Outcome {
	if ctx.Err() != nil {
		return acp.Outcome{Outcome: "cancelled"}
	}
	if outcome, ok := e.localHostPermission(call.SessionID, call.TurnID, secret, p); ok {
		e.recordAutoApproval(call.SessionID, "acp", ApprovalKindAgentPermission, "owned_mcp_gateway")
		return outcome
	}
	diagnostic := approvalDiagnostic{"acp", ApprovalKindAgentPermission, "agent_request"}
	var review *event.ToolReview
	if once := agentAllowOnce(p.Options); once != "" && p.ToolCall.ToolCallID != "" {
		var allow bool
		allow, review = e.reviewStandardACP(ctx, call, p.ToolCall)
		if ctx.Err() != nil {
			return acp.Outcome{Outcome: "cancelled"}
		}
		if allow {
			if review != nil {
				e.recordModelApproval(call, diagnostic, review)
			} else {
				e.recordAutoApproval(call.SessionID, "acp", ApprovalKindAgentPermission, "full_access")
			}
			return acp.Outcome{Outcome: "selected", OptionID: once}
		}
	}
	return e.askAgentPermission(ctx, call.SessionID, call.TurnID, source, call.CallID, p, review, diagnostic)
}

// The caller checks the authenticated connection, session and turn. A title
// alone is not an MCP identity, even if it looks like a Pudding tool name.
func standardACPHostGateway(u acp.Update) bool {
	if u.Kind != "" && u.Kind != "other" {
		return false
	}
	switch u.Name {
	case qoderHostPrefix + agenthost.RunTool, qoderHostPrefix + agenthost.DiscoverTools:
		return true
	case "mcp_call":
		u.Name = ""
	}
	return isQoderHostGatewayCall(u) || isLocalHostGatewayCall(u)
}

func (e *Engine) reviewStandardACP(ctx context.Context, call tool.Call, u acp.Update) (bool, *event.ToolReview) {
	session, err := e.store.GetSession(ctx, call.SessionID)
	if err != nil {
		return false, nil
	}
	if session.ApprovalMode == store.ApprovalAuto {
		// A standard ACP conversation cannot itself run an isolated review.
		if session.ApprovalModel == nil || !session.ApprovalModel.Enabled || session.ApprovalModel.Provider == "" {
			return false, nil
		}
	} else if session.ApprovalMode != store.ApprovalFull {
		return false, nil
	}
	roots, err := e.agentReviewRoots(ctx, call)
	if err != nil {
		return false, nil
	}
	risk, ok := prepareStandardACP(ctx, &call, roots, u)
	if !ok || risk.NeedsDirectoryAccess() {
		return false, nil
	}
	if session.ApprovalMode == store.ApprovalFull {
		return true, nil
	}
	review := e.reviewToolCall(ctx, call, risk, nil, session.ApprovalModel)
	return review != nil && review.Decision == "allow", review
}

// Only review operations whose full effect is represented by structured input.
// Keep unrecognized options (e.g. extra permissions or environment) manual.
func prepareStandardACP(ctx context.Context, call *tool.Call, roots []string, u acp.Update) (tool.ToolRisk, bool) {
	var empty tool.ToolRisk
	decoder := json.NewDecoder(bytes.NewReader(u.RawInput))
	decoder.DisallowUnknownFields()
	if strings.HasPrefix(u.Name, "mcp_") || u.Name == "call_mcp_tool" {
		return empty, false
	}
	switch u.Kind {
	case "execute":
		var input struct{ Command, Cwd, Description string }
		if decoder.Decode(&input) != nil || strings.TrimSpace(input.Command) == "" {
			return empty, false
		}
		// Pudding does not sandbox an external CLI's own shell.
		return prepareAgentCommand(ctx, call, roots, agentCommand{command: input.Command, cwd: input.Cwd, host: true}, input.Description)
	case "read", "edit":
		var input struct {
			Path     string  `json:"path"`
			FilePath string  `json:"file_path"`
			Content  *string `json:"content"`
			Old      *string `json:"old_string"`
			New      *string `json:"new_string"`
		}
		if decoder.Decode(&input) != nil || (input.Path != "" && input.FilePath != "") {
			return empty, false
		}
		path := input.Path
		if path == "" {
			path = input.FilePath
		}
		if strings.TrimSpace(path) == "" {
			return empty, false
		}
		if !filepath.IsAbs(path) {
			parent := parentTurnModel(ctx)
			if parent == nil || parent.config.LocalAgent == nil || !filepath.IsAbs(parent.config.LocalAgent.CWD) {
				return empty, false
			}
			path = filepath.Join(parent.config.LocalAgent.CWD, path)
		}
		_, resolved, _, err := projectpath.Resolve(roots, path, false, u.Kind == "edit")
		if err != nil {
			return empty, false
		}
		class := tool.RiskClassRead
		if u.Kind == "edit" {
			write := input.Content != nil && input.Old == nil && input.New == nil
			replace := input.Content == nil && input.Old != nil && input.New != nil
			if !write && !replace {
				return empty, false
			}
			class = tool.RiskClassWrite
		} else if input.Content != nil || input.Old != nil || input.New != nil {
			return empty, false
		}
		call.Args = mustJSON(map[string]any{"path": resolved, "arguments": u.RawInput})
		call.ProjectDirs = roots
		return tool.ToolRisk{Class: class, Operation: u.Kind, Scope: "project", Paths: []string{resolved}}, true
	}
	return empty, false
}
