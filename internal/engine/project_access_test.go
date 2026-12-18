package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/teatak/pudding-core/internal/sessionworkspace"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestPersistentDirectoryApprovalReuseIsolationAndRevocation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ms := storetest.New(t)
	root, extra := t.TempDir(), t.TempDir()
	extra, _ = filepath.EvalSymlinks(extra)
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		if err := ms.CreateSession(ctx, &store.Session{ID: id, Provider: "mock", Model: "mock", ProjectID: "p", ActiveMode: store.ModeCode}); err != nil {
			t.Fatal(err)
		}
	}
	hub := event.NewHub()
	eng := New(ms, hub, registry.Static(mock.New()), ms)
	events, unsub := hub.Subscribe("one")
	defer unsub()
	request := func(dir string) tool.Result {
		raw, _ := json.Marshal(map[string]any{"targetMode": "code", "reason": "read input", "projectDirs": []string{dir}})
		result, _, _ := eng.requestCapabilityApproval(ctx, "one", "turn", tool.Call{Name: tool.RequestCapability, CallID: "cap", Args: raw}, store.ModeCode)
		return result
	}
	done := make(chan tool.Result, 1)
	go func() { done <- request(extra) }()
	var ev event.Event
	select {
	case ev = <-events:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := eng.ApproveApproval(ctx, "one", ev.ApprovalID, ApprovalScopeSession, nil); err != nil {
		t.Fatal(err)
	}
	if result := <-done; !result.Ok {
		t.Fatal(result)
	}
	project, _ := ms.GetProject(ctx, "p")
	if len(project.RootDirs) != 1 || project.RootDirs[0] != root {
		t.Fatalf("shared project mutated: %+v", project)
	}
	dirs, _ := eng.projectRootDirsForToolCall(ctx, "one", "next", store.ModeCode)
	if !strings.Contains(strings.Join(dirs, "\n"), extra) {
		t.Fatalf("session lease lost: %v", dirs)
	}
	dirs, _ = eng.projectRootDirsForToolCall(ctx, "two", "next", store.ModeCode)
	if strings.Contains(strings.Join(dirs, "\n"), extra) {
		t.Fatal("lease leaked to another session")
	}
	subdir := filepath.Join(extra, "nested")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	if result := request(subdir); !result.Ok || !strings.Contains(result.Content, "already_available") {
		t.Fatalf("repeated approval: %+v", result)
	}
	eng.RevokeCommandApprovals("one")
	dirs, _ = eng.projectRootDirsForToolCall(ctx, "one", "next", store.ModeCode)
	if !strings.Contains(strings.Join(dirs, "\n"), extra) {
		t.Fatal("command revocation removed persisted directory consent")
	}
	restarted := New(ms, event.NewHub(), registry.Static(mock.New()), ms)
	dirs, _ = restarted.projectRootDirsForToolCall(ctx, "one", "next", store.ModeCode)
	if !strings.Contains(strings.Join(dirs, "\n"), extra) {
		t.Fatal("restart lost session directory consent")
	}
	if _, err := eng.SetSessionDirectories(ctx, "one", nil); err != nil {
		t.Fatal(err)
	}
	dirs, _ = eng.projectRootDirsForToolCall(ctx, "one", "next", store.ModeCode)
	if strings.Contains(strings.Join(dirs, "\n"), extra) {
		t.Fatal("revoked lease survived")
	}
	go func() { done <- request(extra) }()
	for {
		select {
		case ev = <-events:
			if ev.Kind == event.ApprovalRequested {
				goto pending
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
pending:
	if _, err := eng.SetSessionDirectories(ctx, "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.ApproveApproval(ctx, "one", ev.ApprovalID, ApprovalScopeSession, nil); err == nil {
		t.Fatal("revoked pending grant accepted")
	}

	if result := <-done; result.Ok || !strings.Contains(result.Content, "approval_context_changed") {
		t.Fatalf("stale approval did not release waiting turn: %+v", result)
	}
}

func TestCommandDirectoryAndRiskUseOneApproval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX project sandbox; Windows host approval is tested separately")
	}

	for _, action := range []string{"approve", "approve-session", "deny", "revoke", "replace-directory"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			ms := storetest.New(t)
			hub := event.NewHub()
			root, extra := t.TempDir(), t.TempDir()
			root, _ = filepath.EvalSymlinks(root)
			extra, _ = filepath.EvalSymlinks(extra)
			if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
				t.Fatal(err)
			}
			if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalAsk, ID: "s", Provider: "mock", Model: "mock", ProjectID: "p", ActiveMode: store.ModeCode}); err != nil {
				t.Fatal(err)
			}
			calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true}}
			eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
			t.Cleanup(eng.Stop)
			events, unsub := hub.Subscribe("s")
			defer unsub()
			command := "cat " + filepath.Join(extra, "input.txt")
			raw, _ := json.Marshal(map[string]any{"scope": "project", "command": command})
			done := make(chan tool.Result, 1)
			go func() {
				done <- eng.executeAllowedTool(ctx, "s", "turn", store.ModeCode, tool.Call{SessionID: "s", TurnID: "turn", Name: tool.CommandRun, CallID: "cmd", Args: raw})
			}()
			var ev event.Event
			select {
			case ev = <-events:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var details struct {
				AdditionalProjectDirs []string                  `json:"additionalProjectDirs"`
				DirectoryScope        string                    `json:"directoryScope"`
				SessionGrant          *tool.CommandSessionGrant `json:"sessionGrant"`
				Triggers              map[string][]string       `json:"commandApprovalTriggers"`
			}
			if err := json.Unmarshal(ev.Payload, &details); err != nil {
				t.Fatal(err)
			}
			if ev.ApprovalKind != ApprovalKindToolCall || len(details.AdditionalProjectDirs) != 1 || details.AdditionalProjectDirs[0] != extra || details.DirectoryScope != "call" {
				t.Fatalf("missing combined approval: %s", ev.Payload)
			}
			if details.SessionGrant == nil || details.SessionGrant.Kind != "sandbox_command" {
				t.Fatalf("combined approval lost session reuse: %s", ev.Payload)
			}
			if names := details.Triggers["outside_project"]; len(names) != 1 || names[0] != "cat" {
				t.Fatalf("approval did not identify the command accessing the directory: %s", ev.Payload)
			}
			switch action {
			case "revoke":
				eng.RevokeCommandApprovals("s")
			case "replace-directory":
				if err := os.Rename(extra, extra+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(extra, 0700); err != nil {
					t.Fatal(err)
				}
				defer os.RemoveAll(extra + "-old")
			}
			var err error
			if action == "deny" {
				err = eng.DenyApproval(ctx, "s", ev.ApprovalID, "no")
			} else {
				scope := ApprovalScopeSession
				if action == "approve" {
					scope = ApprovalScopeTurn
				}
				err = eng.ApproveApproval(ctx, "s", ev.ApprovalID, scope, []string{"/"})
			}
			if err != nil {
				t.Fatal(err)
			}
			result := <-done
			if action != "approve" && action != "approve-session" {
				if result.Ok || len(calls.calls) != 0 {
					t.Fatalf("unauthorized dispatch: %+v", result)
				}
				if eng.CommandApprovals("s").GrantCount != 0 {
					t.Fatal("invalid approval created a grant")
				}
				return
			}
			if !result.Ok || len(calls.calls) != 1 {
				t.Fatalf("dispatch=%+v calls=%v", result, calls.calls)
			}
			call := calls.calls[0]
			var args map[string]any
			_ = json.Unmarshal(call.Args, &args)
			if call.CommandSandbox != tool.CommandSandboxEnforce || args["command"] != command || args["cwd"] != root || len(call.ProjectDirs) != 2 || call.CommandGrant == nil {
				t.Fatalf("execution changed: %+v", call)
			}
			if call.CommandStateKey != "project:p" || !reflect.DeepEqual(call.CommandProjectRoots, []string{root}) {
				t.Fatalf("one-call approval changed the registered roots: %+v", call)
			}
			dirs, _ := eng.projectRootDirsForToolCall(ctx, "s", "next", store.ModeCode)
			if len(dirs) != 1 || dirs[0] != root {
				t.Fatalf("one-call permission leaked: %v", dirs)
			}
			if action == "approve" {
				if eng.CommandApprovals("s").GrantCount != 0 {
					t.Fatal("one-call approval became reusable")
				}
				return
			}
			for i := 0; i < 4; i++ {
				if err := os.WriteFile(filepath.Join(extra, "input.txt"), []byte(fmt.Sprint(i)), 0600); err != nil {
					t.Fatal(err)
				}
				result := eng.executeAllowedTool(ctx, "s", "next", store.ModeCode, tool.Call{SessionID: "s", Name: tool.CommandRun, CallID: "repeat", Args: raw})
				if !result.Ok {
					t.Fatalf("repeat %d requested another approval: %+v", i, result)
				}
			}
			if status := eng.CommandApprovals("s"); status.GrantCount != 1 || status.ReusedCount != 0 || status.DiagnosticsEnabled || len(status.ProjectDirs) != 0 {
				t.Fatalf("unexpected combined grant scope: %+v", status)
			}
		})
	}
}

func TestDirectoryAccessRefreshesInProviderContext(t *testing.T) {
	const guidance = "extra-directory instruction fixture"
	for _, scope := range []ApprovalScope{ApprovalScopeTurn, ApprovalScopeSession} {
		t.Run(string(scope), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ms := storetest.New(t)
			root, extra := t.TempDir(), t.TempDir()
			extra, _ = filepath.EvalSymlinks(extra)
			if err := os.WriteFile(filepath.Join(extra, "AGENTS.md"), []byte(guidance), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
				t.Fatal(err)
			}
			if err := ms.CreateSession(ctx, &store.Session{ID: "s", Title: "Directory context", Provider: "mock", Model: "mock", ProjectID: "p", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession}); err != nil {
				t.Fatal(err)
			}
			hub := event.NewHub()
			var eng *Engine
			var requests []provider.Request
			client := &backgroundEngineClient{step: func(ctx context.Context, req provider.Request, step int) (<-chan provider.Chunk, error) {
				requests = append(requests, req)
				want := step == 2 || step == 3 && scope == ApprovalScopeSession
				// Directory access is JSON in the prompt; Windows backslashes are escaped.
				encodedExtra, _ := json.Marshal(extra)
				visible := strings.Contains(req.System, string(encodedExtra))
				if visible != want {
					t.Errorf("step %d: temporary directory visible=%v, want=%v", step, visible, want)
					return nil, fmt.Errorf("step %d: temporary directory visible=%v, want=%v", step, visible, want)
				}
				if count := strings.Count(req.System, guidance); count > 1 || (count == 1) != want {
					t.Errorf("step %d: directory instructions count=%d, want present=%v", step, count, want)
					return nil, fmt.Errorf("step %d: stale or missing directory instructions", step)
				}
				switch step {
				case 1:
					raw, _ := json.Marshal(map[string]any{"targetMode": "code", "projectDirs": []string{extra}})
					return smokeToolStream("cap", tool.RequestCapability, string(raw)), nil
				case 2:
					return smokeTextStream("approved"), nil
				case 3:
					if _, err := eng.SetSessionDirectories(ctx, "s", nil); err != nil {
						return nil, err
					}
					eng.RevokeCommandApprovals("s")
					return smokeToolStream("time", tool.TimeGetCurrent, `{}`), nil
				default:
					return smokeTextStream("revoked"), nil
				}
			}}
			eng = New(ms, hub, registry.Static(client), ms, WithTools(tool.NewBuiltinRunner()))
			t.Cleanup(eng.Stop)
			if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{DisplayName: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "mock"}}}); err != nil {
				t.Fatal(err)
			}
			events, unsub := hub.Subscribe("s")
			defer unsub()
			if _, err := eng.Submit(ctx, SubmitInput{SessionID: "s", ClientMessageID: "first", Text: "authorize directory"}); err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case ev := <-events:
					if ev.Kind == event.TurnFailed {
						t.Fatalf("turn failed before approval: %+v", ev)
					}
					if ev.Kind != event.ApprovalRequested {
						continue
					}
					if err := eng.ApproveApproval(ctx, "s", ev.ApprovalID, scope, nil); err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				break
			}
			waitTurnDone(t, ms, "s")
			if len(requests) != 2 {
				t.Fatalf("first turn requests=%d", len(requests))
			}
			if _, err := eng.Submit(ctx, SubmitInput{SessionID: "s", ClientMessageID: "second", Text: "check lifetime"}); err != nil {
				t.Fatal(err)
			}
			waitTurnDone(t, ms, "s")
			if len(requests) != 4 {
				t.Fatalf("second turn requests=%d", len(requests))
			}
			project, _ := ms.GetProject(ctx, "p")
			if len(project.RootDirs) != 1 {
				t.Fatal("temporary access persisted in project")
			}
		})
	}
}

func TestCombinedDirectoryGrantInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sandbox grants")
	}
	for _, change := range []string{"once", "arguments", "directory-replaced", "revoke", "project", "release", "restart"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ms := storetest.New(t)
			root, extra := t.TempDir(), t.TempDir()
			extra, _ = filepath.EvalSymlinks(extra)
			for _, id := range []string{"p", "other"} {
				if err := ms.CreateProject(ctx, &store.Project{ID: id, RootDirs: []string{root}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := ms.CreateSession(ctx, &store.Session{ID: "s", Provider: "mock", Model: "mock", ProjectID: "p", ActiveMode: store.ModeCode}); err != nil {
				t.Fatal(err)
			}
			hub := event.NewHub()
			calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true}}
			newEngine := func() *Engine {
				return New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
			}
			eng := newEngine()
			t.Cleanup(func() { eng.Stop() })
			events, unsub := hub.Subscribe("s")
			defer unsub()
			command := "cat " + filepath.Join(extra, "input.txt")
			for attempt := 0; attempt < 2; attempt++ {
				raw, _ := json.Marshal(map[string]any{"scope": "project", "command": command})
				done := make(chan tool.Result, 1)
				go func() {
					done <- eng.executeAllowedTool(ctx, "s", "turn", store.ModeCode, tool.Call{Name: tool.CommandRun, SessionID: "s", CallID: "call", Args: raw})
				}()
				approved := false
				for !approved {
					select {
					case ev := <-events:
						if ev.Kind != event.ApprovalRequested {
							continue
						}
						var err error
						if attempt == 1 {
							err = eng.DenyApproval(ctx, "s", ev.ApprovalID, "test boundary")
						} else {
							scope := ApprovalScopeSession
							if change == "once" {
								scope = ApprovalScopeTurn
							}
							err = eng.ApproveApproval(ctx, "s", ev.ApprovalID, scope, []string{"/"})
						}
						if err != nil {
							t.Fatal(err)
						}
						approved = true
					case result := <-done:
						t.Fatalf("executed without fresh approval: %+v", result)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				result := <-done
				if result.Ok != (attempt == 0) {
					t.Fatal(result)
				}
				if attempt == 1 {
					break
				}
				switch change {
				case "arguments":
					command = "cat " + filepath.Join(extra, "other.txt")
				case "directory-replaced":
					if err := os.Rename(extra, extra+"-old"); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { os.RemoveAll(extra + "-old") })
					if err := os.Mkdir(extra, 0700); err != nil {
						t.Fatal(err)
					}
				case "revoke":
					eng.RevokeCommandApprovals("s")
				case "project":
					id := "other"
					if _, err := ms.UpdateSession(ctx, "s", store.SessionUpdate{ProjectID: &id}); err != nil {
						t.Fatal(err)
					}
				case "release":
					eng.ReleaseSessionResources("s")
				case "restart":
					eng.Stop()
					eng = newEngine()
				}
			}
			if len(calls.calls) != 1 {
				t.Fatalf("unapproved dispatch: %d", len(calls.calls))
			}
		})
	}
}

func TestLocalWorkspaceRespectsCodeDirectoryGrants(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t)
	eng := New(st, event.NewHub(), registry.Static(mock.New()), st, WithAttachmentHome(t.TempDir()))
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	if err := st.CreateSession(ctx, &store.Session{ID: "s", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	granted, err := eng.SetSessionDirectories(ctx, "s", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.prepareLocalWorkspace(ctx, "s", "t1", store.ModeCode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(eng.localWorkspace("s"), "result.txt"), []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	if roots, err := eng.projectRootDirsForToolCall(ctx, "s", "t1", store.ModeCode); err != nil || !reflect.DeepEqual(roots, granted) {
		t.Fatalf("CLI launch expanded consent: %v, %v", roots, err)
	}
	if _, err := eng.SetSessionDirectories(ctx, "s", nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.prepareLocalWorkspace(ctx, "s", "t2", store.ModeCode); err != nil {
		t.Fatal(err)
	}
	workspace, err := eng.SessionWorkspace(ctx, "s", "t2", sessionworkspace.ScratchExisting)
	if err != nil || workspace.ScratchRoot == "" {
		t.Fatalf("missing session files: %+v %v", workspace, err)
	}
	if b, err := os.ReadFile(filepath.Join(workspace.ScratchRoot, "result.txt")); err != nil || string(b) != "ok" {
		t.Fatalf("CLI file not visible to Code: %s, %v", b, err)
	}
}

func TestTurnDirectoryWorkspaceExpiresWithoutPersisting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st := storetest.New(t)
	if err := st.CreateSession(ctx, &store.Session{ID: "s", Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	root, _ = filepath.EvalSymlinks(root)
	const guidance = "turn-only directory instruction fixture"
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(guidance), 0o600); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := New(st, hub, registry.Static(mock.New()), st, WithAttachmentHome(t.TempDir()))
	events, unsubscribe := hub.Subscribe("s")
	defer unsubscribe()
	raw, _ := json.Marshal(map[string]any{"targetMode": "code", "reason": "inspect", "projectDirs": []string{root}})
	done := make(chan tool.Result, 1)
	go func() {
		result, _, _ := eng.requestCapabilityApproval(ctx, "s", "turn", tool.Call{Name: tool.RequestCapability, CallID: "cap", Args: raw}, store.ModeCode)
		done <- result
	}()
	var ev event.Event
	select {
	case ev = <-events:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := eng.ApproveApproval(ctx, "s", ev.ApprovalID, ApprovalScopeTurn, nil); err != nil {
		t.Fatal(err)
	}
	if result := <-done; !result.Ok {
		t.Fatal(result)
	}
	workspace, err := eng.SessionWorkspace(ctx, "s", "", sessionworkspace.ScratchExisting)
	if err != nil || len(workspace.RootDirs) != 2 || workspace.RootDirs[0] != root || !reflect.DeepEqual(workspace.RootSources[root], []string{"turn"}) || !reflect.DeepEqual(workspace.RootSources[workspace.ScratchRoot], []string{"scratch"}) {
		t.Fatalf("API workspace missing turn directory: %+v %v", workspace, err)
	}
	toolRoots, err := eng.projectRootDirsForToolCall(ctx, "s", "turn", store.ModeCode)
	if err != nil || !reflect.DeepEqual(toolRoots, workspace.RootDirs) {
		t.Fatalf("tools and file panel disagree: %v %v", toolRoots, err)
	}
	if dirs, err := st.GetSessionDirectories(ctx, "s"); err != nil || len(dirs) != 0 {
		t.Fatalf("turn grant persisted: %v %v", dirs, err)
	}
	assertInstructions := func(want bool) {
		t.Helper()
		req, err := eng.builder.Build(ctx, "s", "mock", string(store.ModeCode))
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.appendDirectoryAccess(ctx, "s", "turn", store.ModeCode, &req); err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(req.System, guidance); count > 1 || (count == 1) != want {
			t.Fatalf("turn instructions count=%d, want present=%v", count, want)
		}
	}
	assertInstructions(true)
	sess, err := st.GetSession(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "other", "turn"} {
		rules, err := eng.ExternalProjectRules(ctx, sess, id)
		if err != nil || strings.Contains(rules, guidance) != (id == "turn") {
			t.Fatalf("external agent instructions for turn %q: %q, %v", id, rules, err)
		}
	}
	eng.clearRunning("s", "turn")
	assertInstructions(false)
	workspace, err = eng.SessionWorkspace(ctx, "s", "", sessionworkspace.ScratchExisting)
	if err != nil || len(workspace.RootDirs) != 1 || workspace.RootDirs[0] != workspace.ScratchRoot || !reflect.DeepEqual(workspace.RootSources[workspace.ScratchRoot], []string{"scratch"}) {
		t.Fatalf("expired turn directory remained visible: %+v %v", workspace, err)
	}
}

func TestCommandSharedTempPathDoesNotPromptForDirectoryApproval(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX project sandbox; Windows host approval is tested separately")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ms := storetest.New(t)
	hub := event.NewHub()
	root := t.TempDir()
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalAuto, ID: "s", Provider: "mock", Model: "mock", ProjectID: "p", ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true}}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	t.Cleanup(eng.Stop)

	raw, _ := json.Marshal(map[string]any{"scope": "project", "command": "printf hi > /tmp/pudding-no-prompt.cjs"})
	result := eng.executeAllowedTool(ctx, "s", "turn", store.ModeCode, tool.Call{SessionID: "s", TurnID: "turn", Name: tool.CommandRun, CallID: "cmd", Args: raw})
	if result.Ok || len(calls.calls) != 0 {
		t.Fatalf("command referencing /tmp should fail at boundary without execution: %+v calls=%d", result, len(calls.calls))
	}
	if !strings.Contains(result.Content, "additional_project_access_required") || !strings.Contains(result.Content, "$TMPDIR") || !strings.Contains(result.Content, "scope=temp") {
		t.Fatalf("expected structured /tmp rewrite guidance, got %s", result.Content)
	}
}

func TestCodexLocalHostTurnAllowsCurrentSystemSkillsReadOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	homeDir := t.TempDir()
	project := t.TempDir()
	codexHome := filepath.Join(homeDir, "local-agents", "codex", "account-a")
	otherCodexHome := filepath.Join(homeDir, "local-agents", "codex", "account-b")
	skillFile := filepath.Join(codexHome, "skills", ".system", "openai-docs", "SKILL.md")
	otherSkillFile := filepath.Join(otherCodexHome, "skills", ".system", "openai-docs", "SKILL.md")
	for path, body := range map[string]string{
		skillFile:      "# openai-docs\ncurrent account skill\n",
		otherSkillFile: "# openai-docs\nother account skill\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ms := storetest.New(t)
	hub := event.NewHub()
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(homeDir))
	t.Cleanup(func() { _ = runner.Close() })
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(runner), WithAttachmentHome(homeDir))
	t.Cleanup(eng.Stop)
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{project}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "s", Provider: "mock", Model: "mock", ProjectID: "p", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession, ApprovalMode: store.ApprovalAsk}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{SessionID: "s", TurnID: "t1", UserMessageID: "u1", ClientMessageID: "c1", UserText: "read skill", Mode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}

	turn := &LocalHostTurn{
		SessionID:     "s",
		TurnID:        "t1",
		Context:       ctx,
		mu:            new(sync.Mutex),
		active:        &activeTurn{turnID: "t1"},
		parts:         &turnPartAccumulator{},
		readOnlyRoots: codexSystemSkillRoots(codexHome),
	}
	readArgs, _ := json.Marshal(map[string]any{"scope": "project", "path": skillFile, "start": 1, "end": 20})
	reply, err := eng.CallLocalHost(ctx, turn, tool.FileSlice, readArgs)
	if err != nil || !reply.Result.Ok || !strings.Contains(reply.Result.Content, "current account skill") {
		t.Fatalf("current Codex account system skill read failed in Ask mode: err=%v result=%+v", err, reply.Result)
	}

	otherArgs, _ := json.Marshal(map[string]any{"scope": "project", "path": otherSkillFile})
	otherReply, err := eng.CallLocalHost(ctx, turn, tool.FileSlice, otherArgs)
	if err != nil || otherReply.Result.Ok || !strings.Contains(otherReply.Result.Content, "path_not_authorized") {
		t.Fatalf("other Codex account system skill must be denied: err=%v result=%+v", err, otherReply.Result)
	}

	// Switch to Auto so file_write reaches the runner without blocking on Ask approval.
	auto := store.ApprovalAuto
	if _, err := ms.UpdateSession(ctx, "s", store.SessionUpdate{ApprovalMode: &auto}); err != nil {
		t.Fatal(err)
	}
	writeArgs, _ := json.Marshal(map[string]any{"scope": "project", "path": skillFile, "content": "overwrite"})
	writeReply, err := eng.CallLocalHost(ctx, turn, tool.FileWrite, writeArgs)
	if err != nil || writeReply.Result.Ok || !strings.Contains(writeReply.Result.Content, "path_not_authorized") {
		t.Fatalf("writing system skill must be denied: err=%v result=%+v", err, writeReply.Result)
	}
	if runtime.GOOS != "windows" {
		cmdArgs, _ := json.Marshal(map[string]any{"scope": "project", "command": "cat " + skillFile})
		cmdReply, err := eng.CallLocalHost(ctx, turn, tool.CommandRun, cmdArgs)
		if err != nil || cmdReply.Result.Ok || !strings.Contains(cmdReply.Result.Content, tool.FileSlice) || strings.Contains(cmdReply.Result.Content, `"projectDirs"`) {
			t.Fatalf("shell read of system skill should redirect to file tools without prompting: err=%v result=%+v", err, cmdReply.Result)
		}
	}

	nonCodexTurn := &LocalHostTurn{
		SessionID: "s",
		TurnID:    "t1",
		Context:   ctx,
		mu:        new(sync.Mutex),
		active:    &activeTurn{turnID: "t1"},
		parts:     &turnPartAccumulator{},
	}
	plainArgs, _ := json.Marshal(map[string]any{"scope": "project", "path": skillFile})
	plainReply, err := eng.CallLocalHost(ctx, nonCodexTurn, tool.FileSlice, plainArgs)
	if err != nil || plainReply.Result.Ok || !strings.Contains(plainReply.Result.Content, "path_not_authorized") {
		t.Fatalf("non-Codex turn must not read Codex system skills: err=%v result=%+v", err, plainReply.Result)
	}
}

func TestLocalAgentQuotaAllowsRemoteConversationOnlyWhenElevated(t *testing.T) {
	ms := storetest.New(t)
	eng := New(ms, event.NewHub(), registry.Static(mock.New()), ms)
	t.Cleanup(eng.Stop)
	eng.localAgentPaths = []string{}

	for _, tc := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"missing source", context.Background(), ErrLocalAgentDesktop},
		{"un-elevated remote", WithRequestSource(context.Background(), "remote"), ErrLocalAgentDesktop},
		{"desktop", WithRequestSource(context.Background(), "desktop"), acp.ErrQuotaCLIUnavailable},
		{"elevated remote", AllowRemoteConversation(WithRequestSource(context.Background(), "remote")), acp.ErrQuotaCLIUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := eng.LocalAgentQuota(tc.ctx, true)
			if !errors.Is(err, tc.want) {
				t.Fatalf("LocalAgentQuota err = %v, want %v", err, tc.want)
			}
		})
	}
}
