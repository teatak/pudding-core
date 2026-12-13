//go:build darwin

package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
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

func TestScratchVerificationNeedsNoApprovalOrProjectDiff(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	homeDir, project := t.TempDir(), t.TempDir()
	ms := storetest.New(t)
	if err := ms.CreateProject(ctx, &store.Project{ID: "project", RootDirs: []string{project}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "session", Provider: "mock", Model: "mock", ActiveMode: store.ModeCode, ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	events, unsub := hub.Subscribe("session")
	defer unsub()
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(homeDir), tool.WithCommandSandbox(homeDir))
	eng := New(ms, hub, registry.Static(mock.New()), ms, WithAttachmentHome(homeDir), WithTools(tool.NewMultiRunner(runner)))
	defer eng.Stop()
	run := func(name string, args any) map[string]any {
		t.Helper()
		raw, _ := json.Marshal(args)
		res := eng.executeAllowedTool(ctx, "session", "turn", store.ModeCode, tool.Call{SessionID: "session", TurnID: "turn", CallID: name, Name: name, Args: raw})
		if !res.Ok {
			t.Fatalf("%s failed: %+v", name, res)
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(res.Content), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	env := run(tool.CommandRun, map[string]any{"scope": "project", "command": `printf '%s\n' "$TMPDIR" "$TMP" "$TEMP"`})
	dirs := strings.Split(strings.TrimSuffix(env["stdout"].(string), "\n"), "\n")
	if len(dirs) != 3 || filepath.Clean(dirs[0]) != dirs[1] || dirs[1] != dirs[2] {
		t.Fatalf("inconsistent temp environment: %+v", env)
	}
	scratch := dirs[1]
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || filepath.Dir(filepath.Dir(scratch)) != base {
		t.Fatalf("unexpected system temp directory: %q %v", scratch, err)
	}
	output := filepath.Join(scratch, "verification.log")
	command := run(tool.CommandRun, map[string]any{"scope": "project", "command": "printf verified > " + strconv.Quote(output), "env": map[string]string{"PYTHONPATH": project}})
	if command["exitCode"] != float64(0) {
		t.Fatalf("sandbox execution failed: %+v", command)
	}
	if data, err := os.ReadFile(output); err != nil || string(data) != "verified" {
		t.Fatalf("missing scratch output: %q %v", data, err)
	}
	read := run(tool.FileSlice, map[string]any{"scope": "temp", "path": "verification.log"})
	if read["content"] != "verified" {
		t.Fatalf("file tool could not read command output: %+v", read)
	}
	created := run(tool.CommandRun, map[string]any{"scope": "project", "command": `mktemp -d "$TMPDIR/card-test.XXXXXXXX"`})
	dir := strings.TrimSuffix(created["stdout"].(string), "\n")
	if created["exitCode"] != float64(0) || filepath.Dir(dir) != scratch {
		t.Fatalf("mktemp outside session: %+v", created)
	}
	run(tool.FilePatch, map[string]any{"files": []map[string]string{
		{"action": "create", "path": filepath.Join(dir, "greet.ts"), "content": "export const greeting = 'Hello'"},
		{"action": "create", "path": filepath.Join(dir, "config.json"), "content": "{}"},
	}})
	if content, err := os.ReadFile(filepath.Join(dir, "config.json")); err != nil || string(content) != "{}" {
		t.Fatalf("patch in mktemp directory: %q %v", content, err)
	}
	run(tool.FileWrite, map[string]any{"scope": "temp", "path": "input.txt", "content": "from file tool"})
	bg := run(tool.CommandRun, map[string]any{"scope": "project", "command": `cat "$TMPDIR/input.txt" && sleep 30`, "background": true})
	poll := run(tool.CommandSession, map[string]any{"action": "poll", "process_id": bg["processID"], "wait_ms": 5000})
	if !strings.Contains(string(mustJSON(poll)), "from file tool") {
		t.Fatalf("background command missed file tool output: %+v", poll)
	}
	blocked := eng.executeAllowedTool(ctx, "session", "turn", store.ModeCode, tool.Call{SessionID: "session", TurnID: "turn", CallID: "busy-clear", Name: tool.FileDelete, Args: json.RawMessage(`{"scope":"temp","path":".","recursive":true}`)})
	if blocked.Ok {
		t.Fatalf("cleared active background workspace: %+v", blocked)
	}
	processes := runner.ListCommandProcesses("session", tool.ExplicitBackgroundProcesses)
	if len(processes) != 1 {
		t.Fatalf("processes=%+v", processes)
	}
	if _, err := runner.StopBackgroundProcess("session", processes[0].ProcessID); err != nil {
		t.Fatal(err)
	}
	eng.ReleaseSessionResources("session")
	changes, err := eng.turnFiles.Finish("turn")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("temporary outputs entered diff: %+v", changes)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatal("cleanup retained scratch")
	}
	for {
		select {
		case ev := <-events:
			if ev.Kind == event.ApprovalRequested {
				t.Fatal("scratch workflow requested approval")
			}
		default:
			return
		}
	}
}
