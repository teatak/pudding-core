package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestHostProcessQueryApprovalModes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS system ps")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ms := storetest.New(t)
	if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true}}
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
	defer eng.Stop()
	for _, mode := range []store.ApprovalMode{store.ApprovalAuto, store.ApprovalAsk, store.ApprovalFull} {
		id := string(mode)
		if err := ms.CreateSession(ctx, &store.Session{ID: id, ProjectID: "p", ActiveMode: store.ModeCode, ApprovalMode: mode, Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		sub, stop := hub.Subscribe(id)
		defer stop()
		for _, field := range []string{"ucomm=", "command="} {
			raw, _ := json.Marshal(map[string]string{"scope": "project", "command": "ps -p 42 -o pid=," + field, "execution": "host", "host_access_reason": "check process"})
			before := len(calls.calls)
			done := make(chan tool.Result, 1)
			go func() {
				done <- eng.executeAllowedTool(ctx, id, "turn", store.ModeCode, tool.Call{SessionID: id, CallID: field, Name: tool.CommandRun, Args: raw})
			}()
			wantApproval := mode == store.ApprovalAsk || mode == store.ApprovalAuto && field == "command="
		wait:
			for {
				select {
				case ev := <-sub:
					if ev.Kind == event.ApprovalRequested {
						if !wantApproval {
							t.Fatalf("unexpected approval %s %s", mode, field)
						}
						if err := eng.DenyApproval(ctx, id, ev.ApprovalID, "deny"); err != nil {
							t.Fatal(err)
						}
					}
				case res := <-done:
					if wantApproval {
						if res.Ok || len(calls.calls) != before || !strings.Contains(res.Content, "denied") {
							t.Fatalf("expected denial: %+v", res)
						}
					} else {
						want := tool.CommandSandboxHostQuery
						if mode == store.ApprovalFull {
							want = tool.CommandSandboxBypass
						}
						if !res.Ok || len(calls.calls) != before+1 || calls.calls[before].CommandSandbox != want || calls.calls[before].CommandGrant != nil {
							t.Fatalf("unexpected authority: %+v", calls.calls)
						}
					}
					break wait
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		}
	}
}

func TestHostCommandsRequireFreshApproval(t *testing.T) {
	for _, mode := range []store.ApprovalMode{store.ApprovalAsk, store.ApprovalAuto, store.ApprovalFull} {
		t.Run(string(mode), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ms := storetest.New(t)
			root := t.TempDir()
			if err := ms.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{root}}); err != nil {
				t.Fatal(err)
			}
			if err := ms.CreateSession(ctx, &store.Session{ApprovalMode: mode, ID: "s", ProjectID: "p", ActiveMode: store.ModeCode, Provider: "mock", Model: "mock"}); err != nil {
				t.Fatal(err)
			}
			hub := event.NewHub()
			events, unsub := hub.Subscribe("s")
			defer unsub()
			calls := &recordingToolRunner{defs: tool.BuiltinDefinitions(), result: tool.Result{Ok: true, Content: `{"ok":true}`}}
			eng := New(ms, hub, registry.Static(mock.New()), ms, WithTools(&approvalDetailsRecordingToolRunner{recordingToolRunner: calls}))
			t.Cleanup(eng.Stop)
			raw, _ := json.Marshal(map[string]any{"scope": "project", "command": "git status", "execution": "host", "host_access_reason": "Windows has no project sandbox", "cwd": root, "env": map[string]string{"TEST_VALUE": "unchanged"}})
			runCtx, cancelRun := context.WithCancel(ctx)
			defer cancelRun()
			for i := 0; i < 4; i++ {
				deny := i == 2 && mode != store.ApprovalFull
				cancelWhileWaiting := i == 3 && mode != store.ApprovalFull
				before := len(calls.calls)
				done := make(chan tool.Result, 1)
				go func() {
					done <- eng.executeAllowedTool(runCtx, "s", fmt.Sprint("turn", i), store.ModeCode, tool.Call{SessionID: "s", CallID: fmt.Sprint("call", i), Name: tool.CommandRun, Args: raw})
				}()
				approvals := 0
			wait:
				for {
					select {
					case ev := <-events:
						if ev.Kind != event.ApprovalRequested {
							continue
						}
						approvals++
						var payload struct {
							SessionGrant     json.RawMessage `json:"sessionGrant"`
							Execution        string          `json:"execution"`
							HostAccessReason string          `json:"hostAccessReason"`
							ApprovalReasons  []string        `json:"approvalReasons"`
							ReuseMissReason  string          `json:"sessionGrantMissReason"`
						}
						if err := json.Unmarshal(ev.Payload, &payload); err != nil {
							t.Fatal(err)
						}
						if mode == store.ApprovalFull || approvals != 1 || len(payload.SessionGrant) > 0 || payload.Execution != "host" || payload.HostAccessReason != "Windows has no project sandbox" {
							t.Fatalf("unexpected approval: %s", ev.Payload)
						}
						if len(payload.ApprovalReasons) != 0 || payload.ReuseMissReason != "" {
							t.Fatalf("diagnostics emitted without opt-in: %s", ev.Payload)
						}
						if cancelWhileWaiting {
							cancelRun()
							continue
						}
						var err error
						if deny {
							err = eng.DenyApproval(ctx, "s", ev.ApprovalID, "test denial")
						} else {
							err = eng.ApproveApproval(ctx, "s", ev.ApprovalID, ApprovalScopeTurn, nil)
						}
						if err != nil {
							t.Fatal(err)
						}
					case result := <-done:
						if result.Ok == (deny || cancelWhileWaiting) || (approvals == 1) != (mode != store.ApprovalFull) {
							t.Fatalf("approvals=%d result=%+v", approvals, result)
						}
						if cancelWhileWaiting {
							var reply struct{ Status, Reason string }
							if err := json.Unmarshal([]byte(result.Content), &reply); err != nil || reply.Status != "not_started" || reply.Reason != "cancelled" {
								t.Fatalf("cancelled approval result: %s", result.Content)
							}
						}
						break wait
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				if deny || cancelWhileWaiting {
					if len(calls.calls) != before {
						t.Fatal("unapproved command executed")
					}
				} else {
					call := calls.calls[len(calls.calls)-1]
					if string(call.Args) != string(raw) || call.CommandSandbox != tool.CommandSandboxBypass || call.CommandGrant != nil {
						t.Fatalf("approved call changed: %+v", call)
					}
				}
			}
		})
	}
}
