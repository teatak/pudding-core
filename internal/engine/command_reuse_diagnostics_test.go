package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestCommandReuseDiagnosticsExplainAndSurviveRevocation(t *testing.T) {
	ms := storetest.New(t)
	if err := ms.SetSettings(context.Background(), map[string]string{"developer_approval_diagnostics": "true"}); err != nil {
		t.Fatal(err)
	}
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms)
	defer eng.Stop()
	state := eng.commandApprovalState("one", sessionToolPolicy{mode: store.ApprovalAuto}, []string{t.TempDir()})
	original := tool.CommandGrantIdentity{Program: "program", Environment: "env", Context: "scope", Executable: "exe", Arguments: "args"}
	state.identities["approved"] = original
	state.grants["approved"] = nil
	for _, tc := range []struct {
		reason string
		change func(*tool.CommandGrantIdentity)
	}{
		{"arguments_changed", func(x *tool.CommandGrantIdentity) { x.Arguments = "new" }},
		{"environment_changed", func(x *tool.CommandGrantIdentity) { x.Environment = "new" }},
		{"scope_changed", func(x *tool.CommandGrantIdentity) { x.Context = "new" }},
		{"executable_changed", func(x *tool.CommandGrantIdentity) { x.Executable = "new" }},
		{"no_matching_grant", func(x *tool.CommandGrantIdentity) { x.Program = "other" }},
	} {
		next := original
		tc.change(&next)
		eng.mu.Lock()
		got := eng.commandReuseMissReasonLocked("one", state, next)
		eng.mu.Unlock()
		if got != tc.reason {
			t.Fatalf("got %s want %s", got, tc.reason)
		}
		eng.recordCommandReuseMiss("one", got)
	}
	eng.RevokeCommandApprovals("one")
	state = eng.commandApprovalState("one", sessionToolPolicy{mode: store.ApprovalAuto}, []string{t.TempDir()})
	eng.mu.Lock()
	reason := eng.commandReuseMissReasonLocked("one", state, original)
	eng.mu.Unlock()
	if reason != "authorization_revoked" {
		t.Fatal(reason)
	}
	status := eng.CommandApprovals("one")
	if status.ReuseMissReasons["arguments_changed"] != 1 || status.GrantCount != 0 {
		t.Fatalf("lost diagnosis or retained authority: %+v", status)
	}
	status.ReuseMissReasons["arguments_changed"] = 100
	if eng.CommandApprovals("one").ReuseMissReasons["arguments_changed"] != 1 {
		t.Fatal("status mutated counters")
	}
	if len(eng.CommandApprovals("two").ReuseMissReasons) != 0 {
		t.Fatal("diagnostics leaked to other session")
	}
}

func TestCommandApprovalDiagnosticsOptInAndClear(t *testing.T) {
	ctx := context.Background()
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	ms := storetest.New(t)
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms)
	defer eng.Stop()
	state := eng.commandApprovalState("one", sessionToolPolicy{mode: store.ApprovalAuto}, []string{t.TempDir()})
	state.grants["approved"] = nil
	eng.recordCommandReuseMiss("one", "arguments_changed")
	eng.recordAutoApproval("one", "pudding", "command", "sandbox_low_risk")
	eng.RevokeCommandApprovals("other")
	if status := eng.CommandApprovals("one"); status.DiagnosticsEnabled || len(eng.commandReuseDiagnostics) != 0 || logs.Len() != 0 {
		t.Fatalf("default diagnostics collected data: %+v, logs=%s", status, &logs)
	}
	setEnabled := func(value string) {
		t.Helper()
		if err := ms.SetSettings(ctx, map[string]string{"developer_approval_diagnostics": value}); err != nil {
			t.Fatal(err)
		}
		if err := eng.ReloadCommandApprovalDiagnostics(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setEnabled("true")
	eng.recordCommandReuseMiss("one", "arguments_changed")
	state.identities["approved"] = tool.CommandGrantIdentity{Program: "opaque"}
	state.reused, state.reasons["ask_mode"] = 2, 1
	if status := eng.CommandApprovals("one"); !status.DiagnosticsEnabled || status.ReuseMissReasons["arguments_changed"] != 1 || !strings.Contains(logs.String(), "reuseMissReason=arguments_changed") {
		t.Fatalf("enabled diagnostics missing: %+v, logs=%s", status, &logs)
	}
	// Only the reason and session identifier are appended to diagnostic logs.
	if !strings.Contains(logs.String(), "sessionID=one") || strings.Contains(logs.String(), "opaque") {
		t.Fatalf("unexpected diagnostic log: %s", &logs)
	}
	logged := logs.String()
	setEnabled("false")
	eng.recordCommandReuseMiss("one", "environment_changed")
	eng.recordApprovalDecision("one", approvalDiagnostic{"agy", ApprovalKindAgentPermission, "agent_request"}, "approved", time.Now())
	if status := eng.CommandApprovals("one"); status.DiagnosticsEnabled || status.GrantCount != 1 || status.ReusedCount != 0 || len(status.ReuseMissReasons)+len(status.ApprovalReasons)+len(state.identities) != 0 || logs.String() != logged {
		t.Fatalf("disabling retained diagnostics or changed authorization: %+v", status)
	}
	setEnabled("true")
	if status := eng.CommandApprovals("one"); status.GrantCount != 1 || len(status.ReuseMissReasons)+len(status.ApprovalReasons) != 0 {
		t.Fatalf("re-enabling restored old diagnostics: %+v", status)
	}
}

func TestApprovalDecisionDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command approval flow")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ms := storetest.New(t)
	if err := ms.SetSettings(ctx, map[string]string{"developer_approval_diagnostics": "true"}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "s", ProjectID: "p", Provider: "mock", Model: "mock", ApprovalMode: store.ApprovalAuto, ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	events, stop := hub.Subscribe("s")
	defer stop()
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true}}
	e := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	defer e.Stop()
	waitForRequest := func() event.Event {
		t.Helper()
		for {
			select {
			case ev := <-events:
				if ev.Kind == event.ApprovalRequested {
					return ev
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	run := func(command string) tool.Result {
		raw, _ := json.Marshal(map[string]any{"scope": "project", "command": command, "env": map[string]string{"APP_SETTING": "private-value"}})
		return e.executeAllowedTool(ctx, "s", "turn", store.ModeCode, tool.Call{Name: tool.CommandRun, SessionID: "s", CallID: "private-call", Args: raw})
	}
	if !run("find . -name 'private-file' -exec cat {} +").Ok {
		t.Fatal("low risk command was not dispatched")
	}
	done := make(chan tool.Result, 1)
	go func() { done <- run("rm private-file") }()
	req := waitForRequest()
	if err := e.DenyApproval(ctx, "s", req.ApprovalID, "private-reason"); err != nil {
		t.Fatal(err)
	}
	if (<-done).Ok || len(calls.calls) != 1 {
		t.Fatal("denied command dispatched")
	}

	e.running["s"] = &activeTurn{turnID: "turn"}
	defer delete(e.running, "s")
	out := make(chan acp.Outcome, 1)
	permission := acp.Permission{ToolCall: acp.Update{Name: "commandExecution", Title: "private-title", RawInput: json.RawMessage(`{"command":"private-input"}`)}, Options: []acp.PermissionOption{{Kind: "allow_session", ID: "private-option"}}}
	go func() { out <- e.requestAgentPermission(ctx, "s", "turn", "Codex", "private-call", permission, nil) }()
	req = waitForRequest()
	if _, err := e.ResolveLocalPermission(ctx, "s", req.ApprovalID, "private-option"); err != nil {
		t.Fatal(err)
	}
	if got := <-out; got.OptionID != "private-option" {
		t.Fatal(got)
	}
	permission.ToolCall.RawInput = json.RawMessage(`{"networkApprovalContext":{"host":"private-host"}}`)
	permission.Options = append(permission.Options, acp.PermissionOption{Kind: "reject_once", ID: "private-decline"})
	go func() { out <- e.requestAgentPermission(ctx, "s", "turn", "Codex", "private-call", permission, nil) }()
	req = waitForRequest()
	if _, err := e.ResolveLocalPermission(ctx, "s", req.ApprovalID, "private-decline"); err != nil {
		t.Fatal(err)
	}
	if got := <-out; got.OptionID != "private-decline" {
		t.Fatal(got)
	}
	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	permission.ToolCall.Name = "private-unknown-tool"
	go func() { out <- e.requestLocalPermission(agentCtx, "s", "turn", "private-secret", permission) }()
	waitForRequest()
	stopAgent()
	if got := <-out; got.Outcome != "cancelled" {
		t.Fatal(got)
	}

	var decisions []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, `msg="approval decision"`) {
			decisions = append(decisions, line)
		}
	}
	want := []string{
		"source=pudding kind=command reasons=sandbox_low_risk decision=auto_allowed waitMs=0",
		"source=pudding kind=command reasons=sensitive_command,destructive_command decision=denied waitMs=",
		"source=codex kind=agent_permission reasons=command_execution decision=approved waitMs=",
		"source=codex kind=agent_permission reasons=network_access decision=denied waitMs=",
		"source=agy kind=agent_permission reasons=agent_request decision=cancelled waitMs=",
	}
	if len(decisions) != len(want) || strings.Contains(logs.String(), "private-") || strings.Contains(logs.String(), root) {
		t.Fatalf("unexpected diagnostic output: %s", &logs)
	}
	for i, part := range want {
		if !strings.Contains(decisions[i], part) {
			t.Errorf("wanted %q, got %q", part, decisions[i])
		}
	}

}
