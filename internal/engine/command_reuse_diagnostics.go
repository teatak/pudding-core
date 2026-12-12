package engine

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/tool"
)

// ReloadCommandApprovalDiagnostics applies the saved opt-in independently of
// authorization. Turning it off clears only diagnostic state, never grants.
func (e *Engine) ReloadCommandApprovalDiagnostics(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	settings, err := e.config.Settings(ctx)
	enabled := err == nil && settings[config.SettingDeveloperApprovalDiagnostics] == "true"
	e.commandDiagnosticsEnabled = enabled
	if !enabled {
		clear(e.commandReuseDiagnostics)
		for _, state := range e.commandGrants {
			clear(state.identities)
			clear(state.reasons)
			state.reused = 0
		}
	}
	return err
}

type commandReuseDiagnostics struct {
	misses    map[string]int
	lastReset string
}

func (e *Engine) commandReuseDiagnosticLocked(sessionID string) *commandReuseDiagnostics {
	d := e.commandReuseDiagnostics[sessionID]
	if d == nil {
		d = &commandReuseDiagnostics{misses: make(map[string]int)}
		e.commandReuseDiagnostics[sessionID] = d
	}
	return d
}

func (e *Engine) commandReuseMissReasonLocked(sessionID string, state *commandApprovalState, next tool.CommandGrantIdentity) string {
	if !e.commandDiagnosticsEnabled {
		return ""
	}
	reason, rank := "no_matching_grant", 0
	for _, previous := range state.identities {
		if previous.Program != next.Program {
			continue
		}
		candidate, score := "arguments_changed", 4
		if previous.Arguments == next.Arguments {
			candidate = "directory_changed"
		}
		if previous.Context != next.Context {
			candidate, score = "scope_changed", 1
		} else if previous.Executable != next.Executable {
			candidate, score = "executable_changed", 2
		} else if previous.Environment != next.Environment {
			candidate, score = "environment_changed", 3
		}
		if score > rank {
			reason, rank = candidate, score
		}
	}
	if len(state.grants) == 0 {
		if d := e.commandReuseDiagnostics[sessionID]; d != nil && d.lastReset != "" {
			return d.lastReset
		}
	}
	return reason
}

func (e *Engine) recordCommandReuseMiss(sessionID, reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.recordCommandReuseMissLocked(sessionID, reason)
}

func (e *Engine) recordCommandReuseMissLocked(sessionID, reason string) {
	if !e.commandDiagnosticsEnabled {
		return
	}
	e.commandReuseDiagnosticLocked(sessionID).misses[reason]++
	// Opt-in only. Never include command text, paths, or environment values.
	slog.Info("command approval diagnostic", "sessionID", sessionID, "reuseMissReason", reason)
}

// Only fixed policy codes go into logs. Tool names, option IDs, trigger
// subjects, approval text and denial reasons may all contain user data.
type approvalDiagnostic struct {
	source  string
	kind    string
	reasons string
}

func toolApprovalDiagnostic(name string, risk tool.ToolRisk) approvalDiagnostic {
	if name == tool.CommandRun {
		return approvalDiagnostic{"pudding", "command", strings.Join(commandApprovalReasons(risk), ",")}
	}
	reason := "tool_permission"
	switch {
	case risk.Scope == "computer":
		reason = "computer_app"
	case risk.Class == tool.RiskClassDestructive:
		reason = "destructive_operation"
	case name == tool.FileCopy && !risk.LowRisk:
		reason = "external_copy"
	case risk.Operation == "assistant_project_create", risk.Operation == "assistant_task_dispatch":
		reason = risk.Operation
	case risk.LowRisk:
		reason = "ask_mode"
	}
	return approvalDiagnostic{"pudding", ApprovalKindToolCall, reason}
}

func agentApprovalDiagnostic(source string, call acp.Update) approvalDiagnostic {
	d := approvalDiagnostic{"agy", ApprovalKindAgentPermission, "agent_request"}
	if source == "Codex" {
		d.source = "codex"
	}
	switch call.Name {
	case "run_command", "commandExecution":
		d.reasons = "command_execution"
		// Codex also uses commandExecution for network access requests.
		if d.source == "codex" {
			var input struct{ NetworkApprovalContext *json.RawMessage }
			if json.Unmarshal(call.RawInput, &input) == nil && input.NetworkApprovalContext != nil {
				d.reasons = "network_access"
			}
		}
	case "fileChange", "write_to_file", "replace_file_content", "multi_replace_file_content":
		d.reasons = "file_change"
	case "call_mcp_tool":
		d.reasons = "mcp_tool"
	}
	return d
}

func (e *Engine) recordApprovalDecision(sessionID string, d approvalDiagnostic, decision string, start time.Time) {
	if d.source == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.commandDiagnosticsEnabled {
		return
	}
	var wait int64
	if !start.IsZero() {
		wait = time.Since(start).Milliseconds()
	}
	slog.Info("approval decision", "sessionID", sessionID, "source", d.source, "kind", d.kind,
		"reasons", d.reasons, "decision", decision, "waitMs", wait)
}

func (e *Engine) recordAutoApproval(sessionID, source, kind, reason string) {
	e.recordApprovalDecision(sessionID, approvalDiagnostic{source, kind, reason}, "auto_allowed", time.Time{})
}
