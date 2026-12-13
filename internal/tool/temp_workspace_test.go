package tool

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/store"
)

func testSessionScratch(t *testing.T, runner *BuiltinRunner, sessionID string) string {
	t.Helper()
	dir, err := runner.SessionScratch(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestTempWorkspaceLifecycle(t *testing.T) {
	homeDir, project := t.TempDir(), t.TempDir()
	r := NewBuiltinRunner(WithHomeDir(homeDir))
	t.Cleanup(func() { _ = r.Close() })
	raw, _ := json.Marshal(map[string]string{"scope": "temp", "path": "preview.log", "content": "temporary"})
	call := Call{SessionID: "one", Name: FileWrite, Args: raw, ProjectDirs: []string{project}}
	if result := r.Call(context.Background(), call); !result.Ok {
		t.Fatal(result)
	}
	path, other := testSessionScratch(t, r, "one"), testSessionScratch(t, r, "two")
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || filepath.Dir(filepath.Dir(path)) != base || path == other || commandPathInsideProject(path, project, []string{project}) {
		t.Fatalf("expected private session directories under system temp: %q %q %v", path, other, err)
	}
	if got := readPatchTestFile(t, filepath.Join(path, "preview.log")); got != "temporary" {
		t.Fatalf("file tool missed command temp directory: %q", got)
	}
	if _, tracked := MutationTrackingForCall(call); tracked {
		t.Fatal("scratch entered project diff tracking")
	}
	// Cleanup owns only scratch; exported analysis attachments are persistent.
	root, artifactPath, err := home.OpenSessionArtifacts(homeDir, "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("export.txt", []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	root.Close()
	for _, target := range []string{"preview.log", filepath.Join(path, "preview.log"), "session-artifacts/one/export.txt"} {
		read := r.Call(t.Context(), Call{SessionID: "two", Name: FileSlice, Args: resultJSON(map[string]string{"scope": "temp", "path": target})})
		if read.Ok {
			t.Fatalf("another session read %q: %s", target, read.Content)
		}
	}
	if _, err := r.ApprovalDetails(t.Context(), Call{SessionID: "two", Name: FileCopy, Args: resultJSON(map[string]any{
		"from": map[string]string{"path": filepath.Join(path, "preview.log")},
		"to":   map[string]string{"scope": "temp", "path": "copied.log"},
	})}); err == nil {
		t.Fatal("foreign scratch treated as an approvable external copy")
	}
	if err := os.WriteFile(filepath.Join(project, "_preview.png"), []byte("user file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(project, filepath.Join(path, "project-link")); err != nil {
		t.Fatal(err)
	}
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a1ioAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "preview.png"), png, 0o600); err != nil {
		t.Fatal(err)
	}
	mediaArgs, _ := json.Marshal(map[string]string{"source": "file", "scope": "temp", "path": "preview.png"})
	media := r.Call(context.Background(), Call{SessionID: "one", Mode: store.ModeCode, Name: MediaRead, Args: mediaArgs})
	if !media.Ok || len(media.Attachments) != 1 {
		t.Fatalf("preview was not preserved as an attachment: %+v", media)
	}
	r.CloseSession("one")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("scratch not removed: %v", err)
	}
	for _, keep := range []string{filepath.Join(project, "_preview.png"), filepath.Join(artifactPath, "export.txt"), other} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("cleanup touched %s: %v", keep, err)
		}
	}
	storedPath, ok, err := attachment.NewService(homeDir).Path("one", media.Attachments[0].AttachmentKey)
	if err != nil || !ok {
		t.Fatalf("attachment lookup failed: %v", err)
	}
	if _, err := os.Stat(storedPath); err != nil {
		t.Fatal("cleanup deleted delivered preview", err)
	}
	reopened := testSessionScratch(t, r, "one")
	if files, err := os.ReadDir(reopened); err != nil || len(files) != 0 {
		t.Fatalf("reopened session retained temporary files: %v %v", files, err)
	}
	r.CloseSession("one")
	if _, err := os.Stat(reopened); !os.IsNotExist(err) {
		t.Fatal("session release retained scratch")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("shutdown retained scratch")
	}
}

func TestTempWorkspaceRejectsCallerPathsAndSymlinkRoot(t *testing.T) {
	homeDir, outside := t.TempDir(), t.TempDir()
	r := NewBuiltinRunner(WithHomeDir(homeDir))
	t.Cleanup(func() { _ = r.Close() })
	for _, path := range []string{outside, "../other", "."} {
		res := r.Call(t.Context(), Call{SessionID: "one", Name: FileDelete, Args: resultJSON(map[string]any{"scope": "temp", "path": path, "recursive": true})})
		if res.Ok {
			t.Fatalf("accepted caller cleanup target: %s", path)
		}
	}
	path := testSessionScratch(t, r, "one")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if result := r.Call(t.Context(), Call{SessionID: "one", Name: FileWrite, Args: json.RawMessage(`{"scope":"temp","path":"file","content":"no"}`)}); result.Ok {
		t.Fatal("accepted symlink scratch root")
	}
	r.CloseSession("one")
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("replaced root affected external directory: %v %v", entries, err)
	}
}

func TestFilePatchSessionScratch(t *testing.T) {
	r := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	defer r.Close()
	project := t.TempDir()
	relative := "card-test"
	absolute := filepath.Join(testSessionScratch(t, r, "one"), relative)
	greet, config := filepath.Join(absolute, "greet.ts"), filepath.Join(absolute, "config.json")
	run := func(args map[string]any) string {
		t.Helper()
		result := patchTestCall(r, "one", project, FilePatch, args)
		if !result.Ok {
			t.Fatalf("scratch patch: %s", result.Content)
		}
		payload := decodeToolResult(t, result)
		diff, _ := payload["diff"].(string)
		if payload["scope"] != "temp" || payload["projectRoot"] != nil || diff == "" || payload["status"] != "applied" {
			t.Fatalf("missing scratch diff: %s", result.Content)
		}
		if strings.Contains(ModelResultContent(FilePatch, true, result.Content, "turn", "call", true), `"diff":`) {
			t.Fatal("UI diff duplicated in the model context")
		}
		return diff
	}
	diff := run(map[string]any{"files": []map[string]string{
		{"action": "create", "path": greet, "content": "export const greeting = 'Hello'\n"},
		{"action": "create", "path": config, "content": "{}\n"},
	}})
	if !strings.Contains(diff, "+++ b/"+filepath.ToSlash(relative)+"/greet.ts") || !strings.Contains(diff, "+++ b/"+filepath.ToSlash(relative)+"/config.json") || readPatchTestFile(t, config) != "{}\n" {
		t.Fatalf("bad creation diff: %s", diff)
	}
	diff = run(map[string]any{"scope": "temp", "path": filepath.Join(relative, "greet.ts"),
		"old_text": "export const greeting = 'Hello'", "new_text": "export const greeting = 'Hi'"})
	if !strings.Contains(diff, "-export const greeting = 'Hello'") || !strings.Contains(diff, "+export const greeting = 'Hi'") || readPatchTestFile(t, greet) != "export const greeting = 'Hi'\n" {
		t.Fatalf("bad edit: %s", diff)
	}
	read := r.Call(t.Context(), Call{SessionID: "one", Name: FileSlice, Args: resultJSON(map[string]any{
		"scope": "temp", "path": filepath.Join(relative, "greet.ts"), "include_hash": true,
	})})
	if !read.Ok {
		t.Fatal(read.Content)
	}
	replace := map[string]any{"scope": "temp", "files": []map[string]any{{
		"action": "replace", "path": greet, "expected_hash": decodeToolResult(t, read)["contentHash"], "content": "updated\n",
	}}}
	run(replace)
	if stale := patchTestCall(r, "one", project, FilePatch, replace); stale.Ok || decodeToolResult(t, stale)["reason"] != "file_conflict" || readPatchTestFile(t, greet) != "updated\n" {
		t.Fatalf("stale replacement: %s", stale.Content)
	}
	diff = run(map[string]any{"scope": "temp", "files": []map[string]string{{"action": "delete", "path": config}}})
	if _, err := os.Stat(config); !os.IsNotExist(err) || !strings.Contains(diff, "+++ /dev/null") {
		t.Fatalf("bad deletion: %v %s", err, diff)
	}
	assertNoPatchTempFiles(t, absolute)
}

func TestFilePatchSessionScratchRejectsEscapes(t *testing.T) {
	r := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	defer r.Close()
	project, scratch := t.TempDir(), testSessionScratch(t, r, "one")
	otherRoot := testSessionScratch(t, r, "two")
	sibling := t.TempDir()
	for _, dir := range []string{project, otherRoot, sibling} {
		writePatchTestFile(t, filepath.Join(dir, "keep"), "unchanged\n")
	}
	valid := filepath.Join(scratch, "first")
	for _, tc := range []struct{ name, scope, target string }{
		{"other session absolute", "", filepath.Join(otherRoot, "keep")},
		{"other session relative", "temp", "session-artifacts/two/keep"},
		{"sibling", "temp", filepath.Join(sibling, "keep")},
		{"parent traversal", "temp", "../command-output/keep"},
		{"mixed project", "", filepath.Join(project, "keep")},
		{"mixed relative project", "", "keep"},
		{"explicit project escape", "temp", filepath.Join(project, "keep")},
		{"reserved artifacts", "temp", "session-artifacts/one/command-output/keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"files": []map[string]string{
				{"action": "create", "path": valid, "content": "must not be written"},
				{"action": "delete", "path": tc.target},
			}}
			if tc.scope != "" {
				args["scope"] = tc.scope
			}
			result := patchTestCall(r, "one", project, FilePatch, args)
			if result.Ok || decodeToolResult(t, result)["reason"] != "path_not_authorized" {
				t.Fatalf("unexpected result: %s", result.Content)
			}
			if _, err := os.Stat(valid); !os.IsNotExist(err) {
				t.Fatalf("partial batch applied: %v", err)
			}
		})
	}
	t.Run("symlink to project", func(t *testing.T) {
		link := filepath.Join(scratch, "link")
		if err := os.Symlink(project, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		result := patchTestCall(r, "one", project, FilePatch, map[string]any{
			"path": filepath.Join(link, "keep"), "old_text": "unchanged", "new_text": "escape",
		})
		if result.Ok || decodeToolResult(t, result)["reason"] != "path_not_authorized" {
			t.Fatalf("symlink escape: %s", result.Content)
		}
	})
	for _, dir := range []string{project, otherRoot, sibling} {
		if got := readPatchTestFile(t, filepath.Join(dir, "keep")); got != "unchanged\n" {
			t.Fatalf("modified %s: %s", dir, got)
		}
	}
}
