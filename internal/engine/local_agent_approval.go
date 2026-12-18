package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/projectpath"
	"github.com/teatak/pudding-core/internal/sessionworkspace"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

const ApprovalKindAgentPermission = "agent_permission"

func (e *Engine) requestLocalPermission(ctx context.Context, sid, tid, hostSecret string, permission acp.Permission) acp.Outcome {
	if ctx.Err() != nil {
		return acp.Outcome{Outcome: "cancelled"}
	}
	if outcome, ok := e.localHostPermission(sid, tid, hostSecret, permission); ok {
		source := "agy"
		if qoderHandoff(ctx) {
			source = "qoder-cn"
		}
		e.recordAutoApproval(sid, source, ApprovalKindAgentPermission, "owned_mcp_gateway")
		return outcome
	}
	if currentOrchestration(ctx) != nil {
		// Orchestration only permits the verified Pudding gateway.
		return acp.Outcome{Outcome: "cancelled"}
	}
	return e.requestAgentPermission(ctx, sid, tid, "Antigravity", "acp:"+permission.ToolCall.ToolCallID, permission, agyCommand(permission.ToolCall))
}

// This describes a native request for review only. The agent owns execution.
type agentCommand struct {
	name, command, cwd string
	host               bool
}

func agyCommand(call acp.Update) *agentCommand {
	if call.Name != "run_command" {
		return nil
	}
	// Do not silently drop additional permissions or environment overrides.
	var input struct {
		CommandLine, Command, Cwd, ToolSummary        string
		BypassSandbox                                 bool
		WaitMsBeforeAsync, NotificationTimeoutSeconds int
	}
	decoder := json.NewDecoder(bytes.NewReader(call.RawInput))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || (input.CommandLine != "" && input.Command != "") {
		return nil
	}
	if input.CommandLine == "" {
		input.CommandLine = input.Command
	}
	return &agentCommand{name: "antigravity.run_command", command: input.CommandLine, cwd: input.Cwd, host: input.BypassSandbox}
}

func agentAllowOnce(options []acp.PermissionOption) string {
	var id string
	seen := make(map[string]bool, len(options))
	for _, opt := range options {
		if seen[opt.ID] {
			return ""
		}
		seen[opt.ID] = true
		if opt.Kind == "allow_once" {
			if id != "" || opt.ID == "" {
				return ""
			}
			id = opt.ID
		}
	}
	return id
}

func (e *Engine) reviewAgentCommand(ctx context.Context, call tool.Call, command agentCommand, reason string) *event.ToolReview {
	if strings.TrimSpace(command.command) == "" {
		return nil
	}
	session, err := e.store.GetSession(ctx, call.SessionID)
	if err != nil || session.ApprovalMode != store.ApprovalAuto || session.ApprovalModel == nil || !session.ApprovalModel.Enabled {
		return nil
	}
	roots, err := e.agentReviewRoots(ctx, call)
	if err != nil {
		return nil
	}
	risk, err := prepareAgentCommand(ctx, &call, roots, command, reason)
	if err != nil {
		return nil
	}
	return e.reviewToolCall(ctx, call, risk, nil, session.ApprovalModel)
}

func (e *Engine) agentReviewRoots(ctx context.Context, call tool.Call) ([]string, error) {
	workspace, err := e.SessionWorkspace(ctx, call.SessionID, call.TurnID, sessionworkspace.ScratchExisting)
	if err != nil {
		return nil, err
	}
	if e.attachmentHome != "" && (workspace.Project == nil || len(workspace.Project.RootDirs) == 0) {
		workspace.AddRoots("agent", []string{e.localWorkspace(call.SessionID)})
	}
	return workspace.RootDirs, nil
}

var errUnverifiedOperation = errors.New("incomplete or unsupported agent operation")

func prepareAgentCommand(ctx context.Context, call *tool.Call, roots []string, command agentCommand, reason string) (tool.ToolRisk, error) {
	// ACP normally omits cwd. Use the CLI's actual launch directory in that case.
	if parent := parentTurnModel(ctx); command.cwd == "" && parent != nil && parent.config.LocalAgent != nil {
		command.cwd = parent.config.LocalAgent.CWD
	}
	dirs, err := approvedDirectories([]string{command.cwd})
	if err != nil || len(dirs) != 1 {
		return tool.ToolRisk{}, errUnverifiedOperation
	}
	if len(directoriesOutside(dirs, roots)) != 0 {
		return tool.ToolRisk{}, projectpath.ErrPathNotAllowed
	}
	input := map[string]any{"scope": "project", "command": command.command, "cwd": dirs[0]}
	if command.host {
		if strings.TrimSpace(reason) == "" {
			reason = "No reason supplied by the agent."
		}
		input["execution"] = tool.CommandExecutionHost
		input["host_access_reason"] = reason
	} else {
		input["reason"] = reason
	}
	call.ProjectDirs = roots
	call.Args = mustJSON(input)
	risk, ok := tool.ClassifyToolCallForProject(tool.CommandRun, call.Args, call.ProjectDirs)
	if !ok {
		return tool.ToolRisk{}, errUnverifiedOperation
	}
	return risk, nil
}

func (e *Engine) requestAgentPermission(ctx context.Context, sid, tid, source, callID string, permission acp.Permission, command *agentCommand) acp.Outcome {
	var review *event.ToolReview
	if once := agentAllowOnce(permission.Options); command != nil && once != "" && permission.ToolCall.ToolCallID != "" {
		call := tool.Call{SessionID: sid, TurnID: tid, CallID: callID, Name: command.name}
		review = e.reviewAgentCommand(ctx, call, *command, permission.ToolCall.Title)
		if ctx.Err() != nil {
			return acp.Outcome{Outcome: "cancelled"}
		}
		if review != nil && review.Decision == "allow" {
			e.recordModelApproval(call, agentApprovalDiagnostic(source, permission.ToolCall), review)
			return acp.Outcome{Outcome: "selected", OptionID: once}
		}
	}
	return e.askAgentPermission(ctx, sid, tid, source, callID, permission, review, "", agentApprovalDiagnostic(source, permission.ToolCall))
}

func (e *Engine) askAgentPermission(ctx context.Context, sid, tid, source, callID string, permission acp.Permission, review *event.ToolReview, reason string, diagnostic approvalDiagnostic) acp.Outcome {
	payload := map[string]any{"source": source, "toolCall": permission.ToolCall, "options": permission.Options}
	if reason != "" {
		payload["approvalReason"] = reason
		diagnostic.reasons = reason
	}
	if review != nil {
		payload["modelReview"] = review
	}
	req := ApprovalRequest{ID: store.NewID("appr"), SessionID: sid, TurnID: tid, CallID: callID, Kind: ApprovalKindAgentPermission, Title: source, Reason: permission.ToolCall.Title, CreatedAt: time.Now(), Payload: mustJSON(payload)}
	pending := &pendingApproval{req: req, ch: make(chan approvalDecision, 1), agentOptions: permission.Options, review: review, approvalReason: reason}
	e.mu.Lock()
	if e.commandDiagnosticsEnabled {
		pending.diagnostic = diagnostic
	}
	e.approvals[req.ID] = pending
	e.mu.Unlock()
	e.hub.Publish(event.Event{SessionID: sid, TurnID: tid, CallID: req.CallID, Kind: event.ApprovalRequested, ApprovalID: req.ID, ApprovalKind: req.Kind, Title: req.Title, Reason: req.Reason, Payload: req.Payload})
	decision, answered := e.awaitApproval(ctx, pending)
	if !answered {
		e.hub.Publish(event.Event{SessionID: sid, TurnID: tid, CallID: req.CallID, Kind: event.ApprovalResolved, ApprovalID: req.ID, ApprovalKind: req.Kind, Status: "cancelled"})
		return acp.Outcome{Outcome: "cancelled"}
	}
	if ctx.Err() != nil {
		return acp.Outcome{Outcome: "cancelled"}
	}
	if decision.optionID != "" {
		return acp.Outcome{Outcome: "selected", OptionID: decision.optionID}
	}
	for _, option := range permission.Options {
		if option.Kind == "reject_once" {
			return acp.Outcome{Outcome: "selected", OptionID: option.ID}
		}
	}
	return acp.Outcome{Outcome: "cancelled"}
}

// Antigravity names eagerly registered MCP tools mcp_<server>_<tool>, and lazy
// ones call_mcp_tool with ServerName and ToolName in RawInput. Skip its outer
// confirmation only for our two gateways on this live, owned connection.
// This does not authorize a business operation: the authenticated MCP request
// still goes through Core's session permissions and normal tool approvals.
func (e *Engine) localHostPermission(sid, tid, secret string, permission acp.Permission) (acp.Outcome, bool) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	if host == nil || !host.initialized || host.sessionID != sid || host.turn == nil || host.turn.TurnID != tid || host.turn.Context.Err() != nil {
		return acp.Outcome{}, false
	}
	if host.antigravity {
		if !isLocalHostGatewayCall(permission.ToolCall) {
			return acp.Outcome{}, false
		}
	} else if activeExecution(host.turn.Context) != nil || currentOrchestration(host.turn.Context) != nil {
		if !qoderHandoff(host.turn.Context) || !isQoderHostGatewayCall(permission.ToolCall) {
			return acp.Outcome{}, false
		}
	} else if !standardACPHostGateway(permission.ToolCall) {
		return acp.Outcome{}, false
	}
	if id := agentAllowOnce(permission.Options); id != "" {
		return acp.Outcome{Outcome: "selected", OptionID: id}, true
	}
	return acp.Outcome{}, false
}

const qoderHostPrefix = "mcp__" + agenthost.Name + "__"

// Qoder supplies the fully qualified MCP name in rawInput.
func isQoderHostGatewayCall(call acp.Update) bool {
	var fields map[string]json.RawMessage
	var name string
	if call.Name != "" || call.Kind != "other" || json.Unmarshal(call.RawInput, &fields) != nil ||
		len(fields) != 2 || fields["arguments"] == nil || json.Unmarshal(fields["toolName"], &name) != nil {
		return false
	}
	return name == qoderHostPrefix+agenthost.RunTool || name == qoderHostPrefix+agenthost.DiscoverTools
}

func isLocalHostGatewayCall(call acp.Update) bool {
	const prefix = "mcp_" + agenthost.Name + "_"
	if call.Name == prefix+agenthost.DiscoverTools || call.Name == prefix+agenthost.RunTool {
		return true
	}
	if call.Name != "call_mcp_tool" {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(call.RawInput, &fields) != nil {
		return false
	}
	var serverName, toolName string
	if json.Unmarshal(fields["ServerName"], &serverName) != nil || json.Unmarshal(fields["ToolName"], &toolName) != nil {
		return false
	}
	return agenthost.IsGateway(serverName, toolName)
}

// Manual approvals return exactly an offered option. Persistent ACP choices
// are interpreted by the Agent itself.
func (e *Engine) ResolveLocalPermission(ctx context.Context, sid, id, optionID string) (*store.Session, error) {
	pending, err := e.claimPendingApproval(sid, id)
	if err != nil {
		return nil, err
	}
	defer e.releasePendingApprovalClaim(sid, id, pending)
	if pending.req.Kind != ApprovalKindAgentPermission {
		return nil, ErrApprovalUnsupported
	}
	kind := ""
	for _, option := range pending.agentOptions {
		if option.ID == optionID && optionID != "" {
			kind = option.Kind
			break
		}
	}
	if kind == "" {
		return nil, errors.New("unknown ACP permission option")
	}
	sess, err := e.store.GetSession(ctx, sid)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	active := e.running[sid]
	if active == nil || active.turnID != pending.req.TurnID || pending.abandoned || e.approvals[id] != pending {
		e.mu.Unlock()
		return nil, ErrApprovalNotFound
	}
	delete(e.approvals, id)
	e.mu.Unlock()
	status := "denied"
	if kind == "allow_once" || kind == "allow_always" || kind == "allow_session" {
		status = "approved"
	}
	e.hub.Publish(event.Event{SessionID: sid, TurnID: pending.req.TurnID, CallID: pending.req.CallID, Kind: event.ApprovalResolved, ApprovalID: id, ApprovalKind: pending.req.Kind, Status: status})
	pending.ch <- approvalDecision{optionID: optionID, approved: status == "approved"}
	return sess, nil
}
