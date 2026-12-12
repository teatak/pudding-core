package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/widget"
)

type widgetFileStore struct{ id string }

func (s widgetFileStore) GetStudioItem(_ context.Context, id string) (*store.StudioItem, error) {
	if id != s.id {
		return nil, store.ErrNotFound
	}
	return &store.StudioItem{Kind: store.StudioItemKindWidget, ID: id}, nil
}

func TestWidgetFileScopeReadsAndPatchesOneDraftFile(t *testing.T) {
	for _, unified := range []bool{false, true} {
		t.Run(fmt.Sprintf("unified=%t", unified), func(t *testing.T) {
			testWidgetFileScopeReadsAndPatchesOneDraftFile(t, unified)
		})
	}
}

func testWidgetFileScopeReadsAndPatchesOneDraftFile(t *testing.T, unified bool) {
	const id = "canvas_scope_test"
	home := t.TempDir()
	draft, err := widget.StartDraft(home, id, "")
	if err != nil {
		t.Fatal(err)
	}
	manifest := `{"schemaVersion":1}`
	draft, err = widget.WriteDraftFile(home, id, "widget.json", &manifest, draft.DraftHash)
	if err != nil {
		t.Fatal(err)
	}
	source := "export default 1;\n"
	draft, err = widget.WriteDraftFile(home, id, "src/App.tsx", &source, draft.DraftHash)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := widget.DraftRoot(home, id)
	if err := os.MkdirAll(filepath.Join(root, "fixtures"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "fixtures", "old.json"), []byte(`{"secret":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	draft, err = widget.ReadDraft(home, id)
	if err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(home), WithStudioItems(widgetFileStore{id}))
	call := func(name, callID string, args any) Call {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return Call{Name: name, CallID: callID, SessionID: "session_canvas", Mode: store.ModeCode, Args: raw}
	}
	list := runner.Call(context.Background(), call(FileList, "list", map[string]any{"scope": "widget", "widget_id": id, "path": "."}))
	if !list.Ok {
		t.Fatalf("list: %s", list.Content)
	}
	entries := decodeToolResult(t, list)["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("list included private draft files: %s", list.Content)
	}
	read := runner.Call(context.Background(), call(FileSlice, "read", map[string]any{"scope": "widget", "widget_id": id, "path": "src/App.tsx"}))
	if !read.Ok {
		t.Fatalf("read: %s", read.Content)
	}
	if payload := decodeToolResult(t, read); payload["content"] != strings.TrimSuffix(source, "\n") || payload["draftHash"] != draft.DraftHash {
		t.Fatalf("read payload: %v", payload)
	}
	for _, name := range []string{FileStat, FileSlice} {
		result := runner.Call(context.Background(), call(name, name, map[string]any{"scope": "widget", "widget_id": id, "path": "src/App.tsx"}))
		payload := decodeToolResult(t, result)
		if !result.Ok || payload["draftHash"] != draft.DraftHash || payload["path"] != "src/App.tsx" {
			t.Fatalf("widget context lost by %s: %s", name, result.Content)
		}
	}
	for _, path := range []string{".base", "fixtures/old.json", "../draft/.base", "/etc/passwd"} {
		res := runner.Call(context.Background(), call(FileSlice, "blocked", map[string]any{"scope": "widget", "widget_id": id, "path": path}))
		if res.Ok {
			t.Fatalf("read %q should fail", path)
		}
	}
	search := runner.Call(context.Background(), call(FileSearch, "search", map[string]any{"scope": "widget", "widget_id": id, "path": ".", "query": "fixture"}))
	if !search.Ok || decodeToolResult(t, search)["matchCount"] != float64(0) {
		t.Fatalf("search exposed fixture: %s", search.Content)
	}
	write := runner.Call(context.Background(), call(FileWrite, "write", map[string]any{"scope": "widget", "widget_id": id, "path": "src/App.tsx", "content": "bypass"}))
	if write.Ok {
		t.Fatalf("generic file write bypassed draft hash: %s", write.Content)
	}
	patchArgs := map[string]any{
		"scope": "widget", "widget_id": id, "expectedDraftHash": draft.DraftHash,
		"files": []any{map[string]any{"path": "src/App.tsx", "action": "edit", "hunks": []any{map[string]any{"old_lines": []string{"export default 1;"}, "new_lines": []string{"export default 2;"}}}}},
	}
	patchCall := call(FilePatch, "patch", patchArgs)
	if unified {
		delete(patchArgs, "files")
		patchArgs["diff"] = "--- a/src/App.tsx\n+++ b/src/App.tsx\n@@ -1 +1 @@\n-export default 1;\n+export default 2;\n"
		patchCall = call(FilePatch, "patch", patchArgs)
	}
	approval, err := runner.ApprovalDetails(context.Background(), patchCall)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := approval["projectRoot"]; ok {
		t.Fatalf("widget approval exposed project root: %v", approval)
	}
	result := runner.Call(context.Background(), patchCall)
	if !result.Ok {
		t.Fatalf("patch: %s", result.Content)
	}
	updated, err := widget.ReadDraft(home, id)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Files["src/App.tsx"] != "export default 2;\n" || updated.Files["widget.json"] != manifest {
		t.Fatalf("unexpected draft: %+v", updated.Files)
	}
	if payload := decodeToolResult(t, result); payload["draftHash"] != updated.DraftHash {
		t.Fatalf("missing new draft hash: %v", payload)
	}
	stale := call(FilePatch, "stale", patchArgs)
	if _, err := runner.ApprovalDetails(context.Background(), stale); err == nil {
		t.Fatal("stale hash should fail")
	} else if payload := decodeToolResult(t, ApprovalDetailsFailure(stale, err)); payload["currentDraftHash"] != updated.DraftHash {
		t.Fatalf("conflict should return current draft hash: %v", payload)
	}
	// Whole-file widget replacements keep using the checked draft version.
	replaceCall := call(FilePatch, "replace", map[string]any{
		"scope": "widget", "widget_id": id, "expectedDraftHash": updated.DraftHash,
		"files": []any{map[string]any{"path": "src/App.tsx", "action": "replace", "content": "export default 3;\n"}},
	})
	if _, err := runner.ApprovalDetails(context.Background(), replaceCall); err != nil {
		t.Fatal(err)
	}
	if result := runner.Call(context.Background(), replaceCall); !result.Ok {
		t.Fatal(result.Content)
	}
	updated, err = widget.ReadDraft(home, id)
	if err != nil || updated.Files["src/App.tsx"] != "export default 3;\n" {
		t.Fatalf("replace: %+v %v", updated, err)
	}
	patchArgs["expectedDraftHash"] = updated.DraftHash
	delete(patchArgs, "diff")
	patchArgs["files"] = []any{map[string]any{"path": ".base", "action": "delete"}}
	if _, err := runner.ApprovalDetails(context.Background(), call(FilePatch, "hidden", patchArgs)); err == nil {
		t.Fatal("metadata patch should fail")
	}
	patchArgs["files"] = []any{map[string]any{"path": "fixtures/old.json", "action": "delete"}}
	if _, err := runner.ApprovalDetails(context.Background(), call(FilePatch, "fixture", patchArgs)); err == nil {
		t.Fatal("fixture patch should fail")
	}
	chat := call(FileSlice, "chat", map[string]any{"scope": "widget", "widget_id": id, "path": "widget.json"})
	chat.Mode = store.ModeChat
	if runner.Call(context.Background(), chat).Ok {
		t.Fatal("Chat mode should not access widget scope")
	}
}

type downloadedWidgetFileStore struct{ widgetFileStore }

func (s downloadedWidgetFileStore) GetStudioItem(ctx context.Context, id string) (*store.StudioItem, error) {
	w, err := s.widgetFileStore.GetStudioItem(ctx, id)
	if w != nil {
		w.Origin = &store.WidgetOrigin{Copy: false}
	}
	return w, err
}
func TestDownloadedOriginalRejectsDirectFilePatch(t *testing.T) {
	home := t.TempDir()
	const id = "widget_downloaded"
	draft, err := widget.StartDraft(home, id, "")
	if err != nil {
		t.Fatal(err)
	}
	runner := NewBuiltinRunner(WithHomeDir(home), WithStudioItems(downloadedWidgetFileStore{widgetFileStore{id}}))
	raw, _ := json.Marshal(map[string]any{"scope": "widget", "widget_id": id, "expectedDraftHash": draft.DraftHash, "files": []any{map[string]any{"path": "src/App.tsx", "action": "create", "content": "export default ()=>null"}}})
	call := Call{Name: FilePatch, CallID: "edit", SessionID: "session_widget", Mode: store.ModeCode, Args: raw}
	if _, err := runner.ApprovalDetails(context.Background(), call); err == nil || !strings.Contains(err.Error(), "independent copy") {
		t.Fatal("expected original-copy guard during patch preparation", err)
	}
	after, err := widget.ReadDraft(home, id)
	if err != nil || after.DraftHash != draft.DraftHash {
		t.Fatal(after, err)
	}
}
