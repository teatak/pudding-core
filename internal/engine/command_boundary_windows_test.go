package engine

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/winsandbox"
)

func TestWindowsSandboxRejectionPrecedesApprovalAndDispatch(t *testing.T) {
	t.Setenv("PUDDING_WINDOWS_COMMAND_SANDBOX", "0")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ms := storetest.New(t)
	root := t.TempDir()
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "s", ProjectID: "p", Provider: "mock", Model: "mock", ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	events, unsub := hub.Subscribe("s")
	defer unsub()
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true}}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	t.Cleanup(eng.Stop)
	result := eng.executeAllowedTool(ctx, "s", "turn", store.ModeCode, tool.Call{SessionID: "s", CallID: "call", Name: tool.CommandRun, Args: json.RawMessage(`{"scope":"project","command":"& .\\build.ps1"}`)})
	if result.Ok || !strings.Contains(result.Content, "host_access_required") || len(calls.calls) != 0 {
		t.Fatalf("unexpected dispatch: %+v", result)
	}
	select {
	case ev := <-events:
		if ev.Kind == event.ApprovalRequested {
			t.Fatal("unsupported sandbox requested approval")
		}
	default:
	}
}

func TestWindowsMXCApprovalBoundary(t *testing.T) {
	t.Setenv("PUDDING_WINDOWS_COMMAND_SANDBOX", "")
	if !winsandbox.Enabled() {
		if os.Getenv("PUDDING_TEST_WINDOWS_MXC") == "1" {
			t.Fatal("MXC runtime unavailable")
		}
		// A machine without the SDK must still require explicit host access.
		call := tool.Call{Name: tool.CommandRun, Args: json.RawMessage(`{"scope":"project","command":"Get-Location"}`), ProjectDirs: []string{t.TempDir()}}
		risk, ok := tool.ClassifyToolCallForProject(call.Name, call.Args, call.ProjectDirs)
		result, failed := tool.CommandBoundaryFailure(call, risk)
		if !ok || !failed || !strings.Contains(result.Content, "host_access_required") {
			t.Fatalf("unsupported MXC: %+v", result)
		}
		return
	}
	eng := &Engine{}
	root := t.TempDir()
	for _, raw := range []string{
		`{"scope":"project","command":"git status"}`,
		`{"scope":"project","command":"& .\\build.ps1","background":true}`,
		`{"scope":"project","command":"git status","execution":"host","host_access_reason":"host git config"}`,
	} {
		call := tool.Call{SessionID: "s", Name: tool.CommandRun, ProjectDirs: []string{root}, Args: json.RawMessage(raw)}
		risk, ok := tool.ClassifyToolCallForProject(call.Name, call.Args, call.ProjectDirs)
		if !ok || risk.AutoHostQuery || tool.CommandSessionGrantForCall(call) != nil {
			t.Fatalf("unexpected command authority: %s %+v", raw, risk)
		}
		if result, failed := tool.CommandBoundaryFailure(call, risk); failed {
			t.Fatalf("expected a reviewable request: %+v", result)
		}
		for _, mode := range []store.ApprovalMode{store.ApprovalAsk, store.ApprovalAuto, store.ApprovalFull} {
			required, err := eng.toolCallApprovalRequired(t.Context(), "s", mode, risk, nil)
			if err != nil || required != (mode != store.ApprovalFull) {
				t.Fatalf("mode %s call %s: required=%v, err=%v", mode, raw, required, err)
			}
		}
	}

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n// 第二行\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "示例 文件.ts"), []byte("const 测试 = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(home), tool.WithCommandSandbox(home))
	t.Cleanup(func() {
		if err := runner.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		raw      string
		autoRead bool
	}{
		{`{"scope":"project","command":"Get-Content main.go"}`, true},
		{`{"scope":"project","command":"Get-Location","execution":"host","host_access_reason":"host cwd"}`, false},
		{`{"scope":"project","command":"Get-Location","background":true}`, false},
		{`{"scope":"project","command":"Get-Location","env":{"TEST":"custom"}}`, false},
		{`{"scope":"project","command":"Get-Content main.go; Remove-Item main.go"}`, false},
		{`{"scope":"project","command":"Get-ChildItem $env:USERPROFILE"}`, false},
		{`{"scope":"project","command":"Get-Content main.go > copy.go"}`, false},
		{`{"scope":"project","command":"Get-Content .env"}`, false},
		{`{"scope":"project","command":"Get-Content ../main.go"}`, false},
		{`{"scope":"project","command":"npm publish"}`, false},
		{`{"scope":"project","command":"Invoke-WebRequest -InFile main.go -Uri https://example.invalid"}`, false},
	} {
		call := tool.Call{SessionID: "s", Name: tool.CommandRun, ProjectDirs: []string{root}, Args: json.RawMessage(tc.raw)}
		risk, ok := tool.ClassifyToolCallForProject(call.Name, call.Args, call.ProjectDirs)
		if !ok || risk.LowRisk {
			t.Fatalf("unverified command %s: %+v", tc.raw, risk)
		}
		details, err := runner.ApprovalDetails(t.Context(), call)
		if err != nil {
			t.Fatalf("preflight %s: %v", tc.raw, err)
		}
		for _, mode := range []store.ApprovalMode{store.ApprovalAsk, store.ApprovalAuto, store.ApprovalFull} {
			current := call
			current.CommandSandbox = commandSandboxMode(mode)
			info := maps.Clone(details)
			refined := refineToolRisk(&current, mode, risk, info)
			required, err := eng.toolCallApprovalRequired(t.Context(), "s", mode, refined, info)
			want := mode == store.ApprovalAsk || (mode == store.ApprovalAuto && !tc.autoRead)
			if err != nil || required != want || current.CommandSandbox != commandSandboxMode(mode) {
				t.Errorf("%s %s: required=%v risk=%+v err=%v", mode, tc.raw, required, refined, err)
			}
		}
	}

	if os.Getenv("PUDDING_TEST_WINDOWS_MXC") == "1" {
		t.Run("AutoDispatch", func(t *testing.T) {
			hub := event.NewHub()
			events, unsubscribe := hub.Subscribe("s")
			defer unsubscribe()
			// Only the session and its directory exist. No approval model, user
			// response or session grant is available to unblock an approval.
			eng := &Engine{store: &windowsReadStore{dir: root}, hub: hub, tools: runner, attachmentHome: home}
			for command, match := range map[string]string{
				"Get-Location":                             `:\`,
				"Get-ChildItem -Name -File":                "main.go",
				"Get-ChildItem .":                          "main.go",
				"Test-Path -LiteralPath main.go":           "True",
				"Get-Item .\\main.go":                      "main.go",
				"Get-Content -Path 'main.go' -Tail 1":      "// 第二行",
				"Get-Content -LiteralPath '示例 文件.ts' -Raw": "const 测试 = 1",
			} {
				call := tool.Call{SessionID: "s", TurnID: "turn", CallID: command, Name: tool.CommandRun,
					Args: mustJSON(map[string]any{"scope": "project", "command": command, "yield_ms": 60000})}
				res := eng.executeAllowedTool(t.Context(), "s", "turn", store.ModeCode, call)
				var result struct {
					Command, CWD, Execution, SandboxKind, Stdout string
					ExitCode                                     int
				}
				if err := json.Unmarshal([]byte(res.Content), &result); err != nil || !res.Ok || result.ExitCode != 0 ||
					result.Execution != "sandbox" || result.SandboxKind != "windows-mxc" || result.CWD != root ||
					result.Command != command || !strings.Contains(result.Stdout, match) || res.Approval != nil {
					t.Errorf("%s: %+v", command, res)
				}
			}
			for len(events) > 0 {
				if ev := <-events; ev.Kind == event.ApprovalRequested {
					t.Fatal("read-only Auto command requested approval")
				}
			}
		})
	}
}

// Keep the native command test independent of the desktop database.
type windowsReadStore struct {
	store.Store
	dir string
}

func (s *windowsReadStore) GetSession(_ context.Context, id string) (*store.Session, error) {
	return &store.Session{ID: id, ActiveMode: store.ModeCode, ApprovalMode: store.ApprovalAuto}, nil
}

func (s *windowsReadStore) GetSessionDirectories(context.Context, string) ([]string, error) {
	return []string{s.dir}, nil
}
