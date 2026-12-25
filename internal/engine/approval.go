package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

var ErrApprovalNotFound = errors.New("engine: approval not found")
var ErrApprovalContextChanged = errors.New("engine: approval context changed")
var ErrApprovalUnsupported = errors.New("engine: approval unsupported")
var ErrApprovalScopeUnsupported = errors.New("engine: session approval is not supported for this operation")

const (
	ApprovalKindCapability = "capability"
	ApprovalKindToolCall   = "tool_call"
)

type ApprovalScope string

const (
	ApprovalScopeTurn    ApprovalScope = "turn"
	ApprovalScopeSession ApprovalScope = "session"
)

type ApprovalRequest struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"sessionID"`
	TurnID      string          `json:"turnID"`
	CallID      string          `json:"callID"`
	Kind        string          `json:"kind"`
	TargetMode  store.AgentMode `json:"targetMode,omitempty"`
	ProjectDirs []string        `json:"projectDirs,omitempty"`
	Title       string          `json:"title"`
	Reason      string          `json:"reason"`
	Risk        string          `json:"risk,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	CreatedAt   time.Time       `json:"createdAt"`
}

type approvalDecision struct {
	optionID    string
	approved    bool
	scope       ApprovalScope
	reason      string
	projectDirs []string
}

type ProjectAccessGrant struct {
	SessionID string
	ProjectID string
	RootDirs  []string
}

type pendingApproval struct {
	review          *event.ToolReview
	approvalReason  string
	diagnostic      approvalDiagnostic
	agentOptions    []acp.PermissionOption
	projectAccess   *projectAccessState
	req             ApprovalRequest
	ch              chan approvalDecision
	resolving       bool
	abandoned       bool
	commandGrant    *tool.CommandSessionGrant
	commandGrantKey string // Server-computed; never accepted from approval payloads.
	commandState    *commandApprovalState
	commandAccess   *tool.CommandProjectAccess
}

// Record one outcome per prompt, even when a turn ends without an answer.
func (e *Engine) awaitApproval(ctx context.Context, p *pendingApproval) (approvalDecision, bool) {
	// An executor waiting for approval must yield to a changed request.
	// Leave the actual guidance in the turn for the planner to consume.
	flow := activeExecution(ctx)
	var steering <-chan struct{}
	if flow != nil {
		steering = flow.active.steerNotify
	}
	for {
		select {
		case decision := <-p.ch:
			status := "denied"
			if decision.approved {
				status = "approved"
			}
			e.recordApprovalDecision(p.req.SessionID, p.diagnostic, status, p.req.CreatedAt)
			e.rememberToolApproval(p.req, &event.ToolApproval{Source: "user", Status: status, Reason: p.approvalReason, Review: p.review})
			return decision, true
		case <-steering:
			if flow.stopReason() == "" {
				continue // The planner already consumed this notification.
			}
		case <-ctx.Done():
		}
		e.abandonPendingApproval(p.req.ID, p)
		e.recordApprovalDecision(p.req.SessionID, p.diagnostic, "cancelled", p.req.CreatedAt)
		e.rememberToolApproval(p.req, &event.ToolApproval{Source: "user", Status: "cancelled", Reason: p.approvalReason, Review: p.review})
		return approvalDecision{}, false
	}
}

func (e *Engine) PendingApprovals(sessionID string) []ApprovalRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]ApprovalRequest, 0)
	for _, p := range e.approvals {
		if p.req.SessionID != sessionID || p.resolving {
			continue
		}
		req := p.req
		req.Payload = append(json.RawMessage(nil), req.Payload...)
		out = append(out, req)
	}
	return out
}

func normalizeApprovalScope(scope ApprovalScope) (ApprovalScope, bool) {
	switch ApprovalScope(strings.TrimSpace(string(scope))) {
	case "", ApprovalScopeTurn:
		return ApprovalScopeTurn, true
	case ApprovalScopeSession:
		return ApprovalScopeSession, true
	default:
		return "", false
	}
}

func (e *Engine) ApproveApproval(ctx context.Context, sessionID, approvalID string, scope ApprovalScope, projectDirs []string) error {
	_, err := e.ApproveApprovalWithSession(ctx, sessionID, approvalID, scope, projectDirs)
	return err
}

func (e *Engine) ApproveApprovalWithSession(ctx context.Context, sessionID, approvalID string, scope ApprovalScope, projectDirs []string) (*store.Session, error) {
	scope, ok := normalizeApprovalScope(scope)
	if !ok {
		return nil, fmt.Errorf("engine: invalid approval scope")
	}
	p, err := e.claimPendingApproval(sessionID, approvalID)
	if err != nil {
		return nil, err
	}
	claimed := true
	defer func() {
		if claimed {
			e.releasePendingApprovalClaim(sessionID, approvalID, p)
		}
	}()
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	computerAppID := ""
	commandGrantKey := ""
	switch p.req.Kind {
	case ApprovalKindCapability:
		if p.req.TargetMode == store.ModeCode {
			projectDirs = store.NormalizeProjectDirs(projectDirs)
			if len(projectDirs) == 0 {
				projectDirs = append([]string(nil), p.req.ProjectDirs...)
			}
			projectDirs = store.NormalizeProjectDirs(projectDirs)
		} else {
			projectDirs = nil
		}
		if p.req.TargetMode == store.ModeCode {
			projectDirs, err = approvedDirectories(projectDirs)
			if err != nil {
				return nil, err
			}
		}

	case ApprovalKindToolCall:
		computerAppID = computerAppIDFromApprovalPayload(p.req.Payload)
		if computerAppID != "" {
			scope = ApprovalScopeSession
		} else if scope == ApprovalScopeSession && p.commandGrantKey != "" {
			commandGrantKey = p.commandGrantKey
		} else {
			if scope == ApprovalScopeSession {
				var payload struct {
					ToolName string `json:"toolName"`
				}
				if err := json.Unmarshal(p.req.Payload, &payload); err != nil {
					return nil, err
				}
				if payload.ToolName == tool.CommandRun {
					return nil, ErrApprovalScopeUnsupported
				}
			}
			scope = ApprovalScopeTurn
		}
		projectDirs = nil
	default:
		return nil, ErrApprovalUnsupported
	}
	if computerAppID != "" {
		if err := e.store.GrantComputerApp(ctx, sessionID, computerAppID); err != nil {
			return nil, err
		}
	}
	if err := e.completePendingApproval(ctx, sess, sessionID, approvalID, p, commandGrantKey, scope, projectDirs); err != nil {
		return nil, err
	}
	claimed = false
	e.hub.Publish(event.Event{
		SessionID:    p.req.SessionID,
		Kind:         event.ApprovalResolved,
		TurnID:       p.req.TurnID,
		CallID:       p.req.CallID,
		ApprovalID:   p.req.ID,
		ApprovalKind: p.req.Kind,
		Status:       "approved",
		Payload:      approvalResolvedPayload(p.req.Kind, scope, projectDirs),
	})
	p.ch <- approvalDecision{approved: true, scope: scope, projectDirs: projectDirs}
	return sess, nil
}

func (e *Engine) DenyApproval(ctx context.Context, sessionID, approvalID, reason string) error {
	p, err := e.claimPendingApproval(sessionID, approvalID)
	if err != nil {
		return err
	}
	claimed := true
	defer func() {
		if claimed {
			e.releasePendingApprovalClaim(sessionID, approvalID, p)
		}
	}()
	if err := e.completePendingApproval(ctx, nil, sessionID, approvalID, p, "", "", nil); err != nil {
		return err
	}
	claimed = false
	e.hub.Publish(event.Event{
		SessionID:    p.req.SessionID,
		Kind:         event.ApprovalResolved,
		TurnID:       p.req.TurnID,
		CallID:       p.req.CallID,
		ApprovalID:   p.req.ID,
		ApprovalKind: p.req.Kind,
		Status:       "denied",
		Reason:       reason,
	})
	p.ch <- approvalDecision{approved: false, reason: reason}
	return nil
}

func (e *Engine) claimPendingApproval(sessionID, approvalID string) (*pendingApproval, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.approvals[approvalID]
	if p == nil || p.req.SessionID != sessionID || p.resolving {
		return nil, ErrApprovalNotFound
	}
	p.resolving = true
	return p, nil
}

func (e *Engine) completePendingApproval(ctx context.Context, session *store.Session, sessionID, approvalID string, p *pendingApproval, commandGrantKey string, scope ApprovalScope, dirs []string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.approvals[approvalID] != p || p.req.SessionID != sessionID || !p.resolving {
		return ErrApprovalNotFound
	}
	if p.req.Kind == ApprovalKindCapability && scope != "" {
		current, err := e.store.GetSession(ctx, sessionID)
		if err != nil {
			return err
		}
		if p.projectAccess == nil || e.sessionProjectAccess[sessionID] != p.projectAccess || p.abandoned || current.ProjectID != p.projectAccess.projectID {
			delete(e.approvals, approvalID)
			e.hub.Publish(event.Event{SessionID: sessionID, Kind: event.ApprovalResolved, TurnID: p.req.TurnID, CallID: p.req.CallID, ApprovalID: approvalID, ApprovalKind: p.req.Kind, Status: "denied", Reason: "approval_context_changed"})
			p.ch <- approvalDecision{approved: false, reason: "approval_context_changed"}
			return ErrApprovalContextChanged
		}
		// Mode persistence and directory leases are completed under the same
		// engine lock as revocation; an expired prompt cannot restore a lease.
		if scope == ApprovalScopeSession {
			mode, lease := p.req.TargetMode, store.ModeLeaseSession
			running := current.Running
			savedDirs, readErr := e.store.GetSessionDirectories(ctx, sessionID)
			if readErr != nil {
				return readErr
			}
			savedDirs = store.NormalizeProjectDirs(append(savedDirs, dirs...))
			current, err = e.store.UpdateSession(ctx, sessionID, store.SessionUpdate{ActiveMode: &mode, ModeLease: &lease, DirectoryGrants: &savedDirs})
			if err != nil {
				return err
			}
			current.Running = running
		} else if len(dirs) > 0 {
			grant := e.turnProjectAccess[p.req.TurnID]
			grant.SessionID, grant.ProjectID = sessionID, p.projectAccess.projectID
			grant.RootDirs = store.NormalizeProjectDirs(append(grant.RootDirs, dirs...))
			e.turnProjectAccess[p.req.TurnID] = grant
		}
		*session = *current
	}
	delete(e.approvals, approvalID)
	if commandGrantKey != "" && e.commandGrants[sessionID] == p.commandState && p.commandState != nil {
		if p.commandAccess == nil || p.commandAccess.Validate() == nil {
			p.commandState.grants[commandGrantKey] = p.commandAccess
			if e.commandDiagnosticsEnabled && p.commandGrant != nil && p.commandGrant.Identity().Program != "" {
				p.commandState.identities[commandGrantKey] = p.commandGrant.Identity()
			}
		}
	}
	return nil
}

func (e *Engine) releasePendingApprovalClaim(sessionID, approvalID string, p *pendingApproval) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.approvals[approvalID] != p || p.req.SessionID != sessionID {
		return
	}
	if p.abandoned {
		delete(e.approvals, approvalID)
		return
	}
	p.resolving = false
}

func (e *Engine) abandonPendingApproval(approvalID string, p *pendingApproval) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.approvals[approvalID] != p {
		return
	}
	if p.resolving {
		p.abandoned = true
		return
	}
	delete(e.approvals, approvalID)
}

func (e *Engine) requestCapabilityApproval(ctx context.Context, sessionID, turnID string, call tool.Call, currentMode store.AgentMode) (tool.Result, store.AgentMode, bool) {
	var req tool.CapabilityRequest
	if err := json.Unmarshal(call.Args, &req); err != nil {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "reason": "invalid_arguments", "error": err.Error()}), currentMode, false
	}
	targetMode, publicTargetMode := normalizeCapabilityTargetMode(req.TargetMode)
	req.TargetMode = targetMode
	req.SuggestedDirName = strings.TrimSpace(req.SuggestedDirName)
	currentMode = store.NormalizeAgentMode(currentMode)
	if currentMode == "" {
		currentMode = store.ModeChat
	}
	if req.TargetMode != store.ModeWork && req.TargetMode != store.ModeCode {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "reason": "invalid_target_mode"}), currentMode, false
	}
	if req.TargetMode == store.ModeWork && (len(req.ProjectDirs) > 0 || req.NeedsProjectDir || req.SuggestedDirName != "") {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "reason": "project_dirs_not_allowed"}), currentMode, false
	}
	req.ProjectDirs = store.NormalizeProjectDirs(req.ProjectDirs)
	if currentMode == store.ModeCode && req.TargetMode == store.ModeWork {
		e.recordAutoApproval(sessionID, "pudding", ApprovalKindCapability, "already_available")
		return capabilityToolResult(call, true, map[string]any{
			"ok":          true,
			"status":      "already_available",
			"currentMode": string(store.ModeCode),
			"targetMode":  publicTargetMode,
			"message":     "Work capability is already included in Code; the current mode remains Code. Load the Work App directly.",
		}), currentMode, false
	}
	if req.TargetMode == store.ModeCode && len(req.ProjectDirs) > 0 {
		dirs, err := approvedDirectories(req.ProjectDirs)
		if err != nil {
			return capabilityToolResult(call, false, map[string]any{"ok": false, "reason": "invalid_project_dirs", "error": err.Error()}), currentMode, false
		}
		req.ProjectDirs = dirs
		if currentMode == store.ModeCode {
			available, err := e.projectRootDirsForToolCall(ctx, sessionID, turnID, currentMode)
			if err != nil {
				return capabilityToolResult(call, false, map[string]any{"ok": false, "error": err.Error()}), currentMode, false
			}
			req.ProjectDirs = directoriesOutside(dirs, available)
			if len(req.ProjectDirs) == 0 {
				req.NeedsProjectDir = false
			}
		}
	}
	if currentMode == store.ModeCode && req.TargetMode == store.ModeCode && len(req.ProjectDirs) == 0 && !req.NeedsProjectDir {
		e.recordAutoApproval(sessionID, "pudding", ApprovalKindCapability, "already_available")
		return capabilityToolResult(call, true, map[string]any{
			"ok":     true,
			"status": "already_available",
			"mode":   string(store.ModeCode),
		}), currentMode, false
	}
	if !(currentMode == store.ModeCode && req.TargetMode == store.ModeCode) && store.AgentModeRank(req.TargetMode) <= store.AgentModeRank(currentMode) {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "reason": "target_mode_not_higher", "currentMode": currentMode, "targetMode": publicTargetMode}), currentMode, false
	}
	payload := capabilityApprovalPayload(req, publicTargetMode)
	approval := ApprovalRequest{
		ID:          store.NewID("appr"),
		SessionID:   sessionID,
		TurnID:      turnID,
		CallID:      call.CallID,
		Kind:        ApprovalKindCapability,
		TargetMode:  req.TargetMode,
		ProjectDirs: append([]string(nil), req.ProjectDirs...),
		Reason:      strings.TrimSpace(req.Reason),
		Risk:        strings.TrimSpace(req.Risk),
		Payload:     payload,
		CreatedAt:   time.Now(),
	}
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "error": err.Error()}), currentMode, false
	}
	pending := &pendingApproval{req: approval, ch: make(chan approvalDecision, 1), projectAccess: e.projectAccessState(sessionID, sess.ProjectID)}
	e.mu.Lock()
	if e.commandDiagnosticsEnabled {
		pending.diagnostic = approvalDiagnostic{"pudding", ApprovalKindCapability, "mode_change"}
		if req.NeedsProjectDir || len(req.ProjectDirs) > 0 {
			pending.diagnostic.reasons = "additional_directory"
		}
	}
	e.approvals[approval.ID] = pending
	e.mu.Unlock()
	e.hub.Publish(event.Event{
		SessionID:    sessionID,
		Kind:         event.ApprovalRequested,
		TurnID:       turnID,
		CallID:       call.CallID,
		ApprovalID:   approval.ID,
		ApprovalKind: approval.Kind,
		Title:        approval.Title,
		Reason:       approval.Reason,
		Risk:         approval.Risk,
		Payload:      approval.Payload,
	})

	decision, answered := e.awaitApproval(ctx, pending)
	if !answered {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "reason": "cancelled"}), currentMode, false
	}
	if !decision.approved {
		return capabilityToolResult(call, false, map[string]any{"ok": false, "status": "denied", "reason": decision.reason}), currentMode, false
	}
	return capabilityToolResult(call, true, map[string]any{"ok": true, "status": "approved", "scope": decision.scope, "mode": publicTargetMode, "projectDirs": decision.projectDirs}), req.TargetMode, true
}

func normalizeCapabilityTargetMode(mode store.AgentMode) (store.AgentMode, string) {
	switch store.AgentMode(strings.TrimSpace(strings.ToLower(string(mode)))) {
	case store.ModeWork:
		return store.ModeWork, string(store.ModeWork)
	case store.ModeCode:
		return store.ModeCode, string(store.ModeCode)
	default:
		return "", ""
	}
}

func capabilityApprovalPayload(req tool.CapabilityRequest, publicTargetMode string) json.RawMessage {
	return mustJSON(map[string]any{
		"targetMode":       publicTargetMode,
		"reason":           strings.TrimSpace(req.Reason),
		"projectDirs":      req.ProjectDirs,
		"needsProjectDir":  req.NeedsProjectDir,
		"suggestedDirName": req.SuggestedDirName,
		"risk":             strings.TrimSpace(req.Risk),
	})
}

func (e *Engine) requestToolCallApproval(ctx context.Context, sessionID, turnID string, call tool.Call, risk tool.ToolRisk, policy sessionToolPolicy, details map[string]any, commandGrantKey string, commandState *commandApprovalState, commandAccess *tool.CommandProjectAccess) (tool.Result, bool) {
	var review *event.ToolReview
	if policy.mode == store.ApprovalAuto && commandAccess == nil {
		review = e.reviewToolCall(ctx, call, risk, details, policy.approvalModel)
		if ctx.Err() != nil {
			return approvalToolResult(call, false, map[string]any{"ok": false, "status": "not_started", "reason": "cancelled"}), false
		}
		if review != nil && review.Decision == "allow" {
			e.recordModelApproval(call, toolApprovalDiagnostic(call.Name, risk), review)
			return tool.Result{}, true
		}
	}

	payload := map[string]any{
		"toolName":  call.Name,
		"riskClass": string(risk.Class),
		"operation": risk.Operation,
		"scope":     risk.Scope,
		"paths":     risk.Paths,
		"lowRisk":   risk.LowRisk,
	}
	for key, value := range details {
		payload[key] = value
	}
	if review != nil {
		payload["modelReview"] = review
	}
	if call.Name == tool.CommandRun && len(risk.ApprovalTriggers) > 0 {
		payload["commandApprovalTriggers"] = risk.ApprovalTriggers
	}
	e.mu.Lock()
	if call.Name == tool.CommandRun && e.commandDiagnosticsEnabled {
		payload["approvalReasons"] = commandApprovalReasons(risk)
		if reason, ok := payload["sessionGrantMissReason"].(string); ok && reason != "" {
			e.recordCommandReuseMissLocked(sessionID, reason)
		}
	} else {
		delete(payload, "approvalReasons")
		delete(payload, "sessionGrantMissReason")
	}
	if project := policy.project; project != nil {
		payload["projectID"] = project.ID
		payload["projectName"] = project.Name
	}
	approval := ApprovalRequest{
		ID:        store.NewID("appr"),
		SessionID: sessionID,
		TurnID:    turnID,
		CallID:    call.CallID,
		Kind:      ApprovalKindToolCall,
		Title:     "Approve tool call",
		Reason:    risk.Summary,
		Risk:      string(risk.Class),
		Payload:   mustJSON(payload),
		CreatedAt: time.Now(),
	}
	pending := &pendingApproval{req: approval, review: review, ch: make(chan approvalDecision, 1), commandGrantKey: commandGrantKey, commandGrant: call.CommandGrant, commandState: commandState, commandAccess: commandAccess}
	if e.commandDiagnosticsEnabled {
		pending.diagnostic = toolApprovalDiagnostic(call.Name, risk)
	}
	e.approvals[approval.ID] = pending
	if commandState != nil && e.commandDiagnosticsEnabled {
		for _, reason := range commandApprovalReasons(risk) {
			commandState.reasons[reason]++
		}
	}
	e.mu.Unlock()
	e.hub.Publish(event.Event{
		SessionID:    sessionID,
		Kind:         event.ApprovalRequested,
		TurnID:       turnID,
		CallID:       call.CallID,
		ApprovalID:   approval.ID,
		ApprovalKind: approval.Kind,
		Title:        approval.Title,
		Reason:       approval.Reason,
		Risk:         approval.Risk,
		Payload:      approval.Payload,
	})

	decision, answered := e.awaitApproval(ctx, pending)
	if !answered {
		payload := map[string]any{"ok": false, "reason": "cancelled"}
		if call.Name == tool.CommandRun {
			payload["status"] = "not_started"
		}
		return approvalToolResult(call, false, payload), false
	}
	if !decision.approved {
		if flow := currentOrchestration(ctx); flow != nil {
			flow.active.mu.Lock()
			flow.active.handoff.denied = true
			flow.active.mu.Unlock()
		}
		return approvalToolResult(call, false, map[string]any{"ok": false, "status": "denied", "reason": decision.reason}), false
	}
	return tool.Result{}, true
}

func (e *Engine) toolCallApprovalRequired(ctx context.Context, sessionID string, mode store.ApprovalMode, risk tool.ToolRisk, details map[string]any) (bool, error) {
	// The requested scope alone is not a grant. Only the runner's validated
	// batch can establish that all edits belong to this session's scratch.
	if risk.Operation == "file_patch" && details["scope"] == "temp" {
		return false, nil
	}
	if copyPlan := tool.FileCopyPlanFromDetails(details); copyPlan != nil {
		if copyPlan.ExternalAccess {
			// Full access can import a file with the single-use copy plan.
			// Writing outside the workspace still needs explicit confirmation.
			return mode != store.ApprovalFull || copyPlan.To.External, nil
		}
		if copyPlan.To.Scope != "project" {
			return false, nil
		}
	}
	if risk.Scope == "computer" {
		appID := computerAppIDFromDetails(details)
		if appID == "" {
			return false, errors.New("Computer Use approval is missing appID")
		}
		granted, err := e.store.HasComputerAppGrant(ctx, sessionID, appID)
		return !granted, err
	}
	switch mode {
	case store.ApprovalFull:
		return false, nil
	case store.ApprovalAsk:
		// Ask protects writes and execution, not routine low-risk inspection.
		return risk.Class != tool.RiskClassRead || !risk.LowRisk, nil
	default:
		switch risk.Class {
		case tool.RiskClassRead:
			return false, nil
		case tool.RiskClassWrite:
			return !risk.LowRisk, nil
		case tool.RiskClassDestructive:
			return true, nil
		case tool.RiskClassCommand:
			return !risk.LowRisk, nil
		default:
			return false, nil
		}
	}
}

func computerAppIDFromDetails(details map[string]any) string {
	appID, _ := details["appID"].(string)
	return strings.TrimSpace(appID)
}

func computerAppIDFromApprovalPayload(raw json.RawMessage) string {
	var payload struct {
		Scope string `json:"scope"`
		AppID string `json:"appID"`
	}
	if json.Unmarshal(raw, &payload) != nil || strings.TrimSpace(payload.Scope) != "computer" {
		return ""
	}
	return strings.TrimSpace(payload.AppID)
}

func commandSandboxMode(mode store.ApprovalMode) tool.CommandSandboxMode {
	if mode == store.ApprovalFull {
		return tool.CommandSandboxBypass
	}
	return tool.CommandSandboxEnforce
}

func refineToolRisk(call *tool.Call, mode store.ApprovalMode, risk tool.ToolRisk, details map[string]any) tool.ToolRisk {
	name := call.Name
	if name == tool.CommandRun && call.BindPowerShellRead(details, mode == store.ApprovalAuto) {
		risk.LowRisk = true
		risk.ApprovalReasons = nil
	}
	if plan := tool.FileCopyPlanFromDetails(details); name == tool.FileCopy && plan != nil {
		risk.Scope = plan.To.Scope
		risk.Paths = []string{plan.From.Path, plan.To.Path}
		if plan.ExternalAccess {
			risk.LowRisk = false
			risk.Summary = "Allow this copy to read its source and write its destination outside the authorized directories. No directory access is retained."
		}
	}
	if name == tool.FilePatch {
		if details["scope"] == "temp" {
			risk.Scope = "temp"
			risk.Summary = "Patch files in this session's scratch directory."
			return risk
		}
		if destructive, _ := details["destructive"].(bool); destructive {
			risk.Class = tool.RiskClassDestructive
			risk.LowRisk = false
			if risk.Scope == "widget" {
				risk.Summary = "Delete one widget draft source file."
			} else {
				risk.Summary = "Apply a multi-file patch that deletes project files."
			}
		}
	}
	return risk
}

type sessionToolPolicy struct {
	mode          store.ApprovalMode
	approvalModel *store.ApprovalModel
	project       *store.Project
}

func (e *Engine) sessionToolPolicy(ctx context.Context, sessionID string) (sessionToolPolicy, error) {
	session, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return sessionToolPolicy{}, err
	}
	policy := sessionToolPolicy{mode: session.ApprovalMode, approvalModel: session.ApprovalModel}
	if session.ProjectID != "" {
		policy.project, err = e.store.GetProject(ctx, session.ProjectID)
	}
	return policy, err
}

func capabilityToolResult(call tool.Call, ok bool, payload map[string]any) tool.Result {
	return approvalToolResult(call, ok, payload)
}

func approvalToolResult(call tool.Call, ok bool, payload map[string]any) tool.Result {
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"ok":false,"reason":"encode_error"}`)
		ok = false
	}
	return tool.Result{CallID: call.CallID, Name: call.Name, Ok: ok, Content: string(b), SummaryKind: tool.SummaryReturnedFields, SummaryCount: len(payload)}
}

func approvalResolvedPayload(kind string, scope ApprovalScope, projectDirs []string) json.RawMessage {
	if kind == ApprovalKindToolCall {
		return mustJSON(map[string]any{"scope": scope})
	}
	return mustJSON(map[string]any{"scope": scope, "projectDirs": projectDirs})
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
