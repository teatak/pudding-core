package engine

import (
	"context"
	"encoding/json"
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
)

func TestTempOperationsWaitForSessionArtifactUsers(t *testing.T) {
	eng := New(storetest.New(t), event.NewHub(), registry.Static(mock.New()), nil)
	defer eng.Stop()
	for _, call := range []tool.Call{
		{Name: tool.CommandRun, Args: json.RawMessage(`{"scope":"project","command":"printf test"}`)},
		{Name: tool.FileWrite, Args: json.RawMessage(`{"scope":"temp","path":"preview.log","content":"test"}`)},
		{Name: tool.FilePatch, ScratchPatch: true, Args: json.RawMessage(`{"files":[{"action":"delete","path":"/scratch/example"}]}`)},
		{Name: tool.MediaRead, Args: json.RawMessage(`{"source":"file","scope":"temp","path":"preview.png"}`)},
		{Name: tool.FileCopy, Args: json.RawMessage(`{"from":{"scope":"temp","path":"preview.png"},"to":{"scope":"project","path":"final.png"}}`)},
		{Name: tool.FileCopy, FileCopyGrant: &tool.FileCopyPlan{From: tool.FileCopyLocation{Scope: "temp"}}, Args: json.RawMessage(`{"from":{"path":"/scratch/preview.png"},"to":{"path":"final.png"}}`)},
	} {
		t.Run(call.Name, func(t *testing.T) {
			call.SessionID = "one"
			call.ProjectDirs = []string{t.TempDir()}
			release, err := eng.acquireToolResources(context.Background(), call)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			if clearRelease, err := eng.acquireToolResources(ctx, tool.Call{SessionID: "one", Name: tool.FileDelete, Args: json.RawMessage(`{"scope":"temp","path":"preview.log"}`)}); err == nil {
				clearRelease()
				t.Fatal("deletion raced an active scratch user")
			}
			otherRelease, err := eng.acquireToolResources(context.Background(), tool.Call{SessionID: "two", Name: tool.FileDelete, Args: json.RawMessage(`{"scope":"temp","path":"preview.log"}`)})
			if err != nil {
				t.Fatal(err)
			}
			otherRelease()
		})
	}
}

func TestScratchPatchUsesNoProjectApprovalOrTurnDiff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	homeDir, project := t.TempDir(), t.TempDir()
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(homeDir))
	eng, db := newDirectToolEngine(t, WithAttachmentHome(homeDir), WithTools(runner))
	if err := db.CreateProject(ctx, &store.Project{ID: "p", RootDirs: []string{project}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &store.Session{ID: "s", Provider: "configured", Model: "configured-model", ActiveMode: store.ModeCode, ProjectID: "p", ApprovalMode: store.ApprovalAsk}); err != nil {
		t.Fatal(err)
	}
	events, unsub := eng.hub.Subscribe("s")
	defer unsub()
	run := func(name string, args any) map[string]any {
		t.Helper()
		res, err := eng.CallTool(ctx, "s", store.ModeCode, name, mustJSON(args))
		if err != nil || !res.Ok {
			t.Fatalf("%s: %s %v", name, res.Content, err)
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(res.Content), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	result := run(tool.FilePatch, map[string]any{"scope": "temp", "files": []map[string]string{{"action": "create", "path": "example", "content": "temp\n"}}})
	scratch, err := runner.SessionScratch("s")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(scratch, "example")
	if data, err := os.ReadFile(target); err != nil || string(data) != "temp\n" || result["scope"] != "temp" || result["diff"] != nil {
		t.Fatalf("create: %s %v %+v", data, err, result)
	}
	run(tool.FilePatch, map[string]any{"files": []map[string]string{
		{"action": "delete", "path": target},
	}})
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("delete: %v", err)
	}
	unsub()
	var patches int
	for ev := range events {
		if ev.Kind == event.ApprovalRequested {
			t.Fatal("scratch patch requested approval")
		}
		if ev.Kind != event.TurnTool || ev.Name != tool.FilePatch || ev.Phase != "ok" {
			continue
		}
		patches++
		turn, err := db.GetConversationTurn(ctx, "s", ev.TurnID)
		if err != nil || len(turn.FileChanges) != 0 || !strings.Contains(ev.Content, `"diff":`) {
			t.Fatalf("expected a tool card diff only: turn=%+v event=%+v err=%v", turn, ev, err)
		}
	}
	if patches != 2 {
		t.Fatalf("expected two scratch patch cards, got %d", patches)
	}
}
