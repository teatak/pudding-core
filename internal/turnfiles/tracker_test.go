package turnfiles

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
)

func TestTrackerCollectsTurnFileChanges(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "modify.txt", "before\n")
	writeTestFile(t, root, "delete.txt", "remove\n")
	writeTestFile(t, root, "old-name.txt", "same\n")

	tracker := New()
	targets := []string{
		filepath.Join(root, "modify.txt"),
		filepath.Join(root, "delete.txt"),
		filepath.Join(root, "old-name.txt"),
		filepath.Join(root, "new-name.txt"),
		filepath.Join(root, "added.txt"),
	}
	if err := tracker.BeginCall("turn_1", "call_1", []string{root}, targets); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "modify.txt", "after\n")
	if err := os.Remove(filepath.Join(root, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "old-name.txt"), filepath.Join(root, "new-name.txt")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "added.txt", "new\n")
	if err := tracker.EndCall("turn_1", "call_1"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 4 {
		t.Fatalf("changes = %+v", changes)
	}
	byPath := make(map[string]store.TurnFileChangeInput, len(changes))
	for _, change := range changes {
		byPath[change.Path] = change
	}
	if change := byPath["modify.txt"]; change.Kind != store.FileChangeModified || change.OldContent != "before\n" || change.NewContent != "after\n" || change.Additions != 1 || change.Deletions != 1 {
		t.Fatalf("modified change = %+v", change)
	}
	if change := byPath["delete.txt"]; change.Kind != store.FileChangeDeleted || change.Deletions != 1 {
		t.Fatalf("deleted change = %+v", change)
	}
	if change := byPath["added.txt"]; change.Kind != store.FileChangeAdded || change.Additions != 1 {
		t.Fatalf("added change = %+v", change)
	}
	if change := byPath["new-name.txt"]; change.Kind != store.FileChangeRenamed || change.OriginalPath != "old-name.txt" {
		t.Fatalf("renamed change = %+v", change)
	}
	for _, change := range changes {
		if change.Origin != store.FileChangeOriginStructured {
			t.Fatalf("origin = %q, change = %+v", change.Origin, change)
		}
	}
}

func TestTrackerPreservesChangesAcrossAncestorAndRootSymlinks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	canonicalParent := filepath.Join(base, "private", "var")
	canonicalRoot := filepath.Join(canonicalParent, "real")
	if err := os.MkdirAll(canonicalRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	ancestorAlias := filepath.Join(base, "var")
	if err := os.Symlink(canonicalParent, ancestorAlias); err != nil {
		t.Fatal(err)
	}
	realSpelling := filepath.Join(ancestorAlias, "real")
	rootAlias := filepath.Join(ancestorAlias, "alias")
	if err := os.Symlink(realSpelling, rootAlias); err != nil {
		t.Fatal(err)
	}
	for _, authorized := range []string{realSpelling, rootAlias, canonicalRoot} {
		t.Run(filepath.Base(authorized)+"_"+filepath.Base(filepath.Dir(authorized)), func(t *testing.T) {
			writeTestFile(t, canonicalRoot, "modify.txt", "before\n")
			tracker := New()
			if err := tracker.BeginCall("turn_alias", "call_1", []string{authorized}, []string{filepath.Join(realSpelling, "modify.txt")}); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, rootAlias, "modify.txt", "middle\n")
			if err := tracker.EndCall("turn_alias", "call_1"); err != nil {
				t.Fatal(err)
			}
			if err := tracker.BeginCallWithOrigin("turn_alias", "call_2", []string{authorized}, nil, store.FileChangeOriginCommandObserved); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, canonicalRoot, "modify.txt", "after\n")
			if err := tracker.EndCall("turn_alias", "call_2"); err != nil {
				t.Fatal(err)
			}
			changes, err := tracker.Finish("turn_alias")
			if err != nil || len(changes) != 1 {
				t.Fatalf("authorized=%q: changes=%+v err=%v", authorized, changes, err)
			}
			change := changes[0]
			if change.RootPath != canonicalRoot || change.Path != "modify.txt" || change.OldContent != "before\n" || change.NewContent != "after\n" || change.Origin != store.FileChangeOriginCommandObserved {
				t.Fatalf("inconsistent tracked identity: %+v", change)
			}
		})
	}
}

func TestTrackerAccumulatesCallsAcrossRoots(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	writeTestFile(t, first, "first.txt", "one\n")
	writeTestFile(t, second, "second.txt", "two\n")

	tracker := New()
	firstPath := filepath.Join(first, "first.txt")
	if err := tracker.BeginCall("turn_2", "call_first", []string{first, second}, []string{firstPath}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, first, "first.txt", "changed\n")
	if err := tracker.EndCall("turn_2", "call_first"); err != nil {
		t.Fatal(err)
	}
	secondPath := filepath.Join(second, "second.txt")
	if err := tracker.BeginCall("turn_2", "call_second", []string{first, second}, []string{secondPath}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, second, "second.txt", "changed\n")
	if err := tracker.EndCall("turn_2", "call_second"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_2")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	for _, change := range changes {
		if change.Origin != store.FileChangeOriginStructured {
			t.Fatalf("origin = %q, change = %+v", change.Origin, change)
		}
	}
}

func TestTrackerCombinesToolAndEditorEditsWithinTurn(t *testing.T) {
	root := t.TempDir()
	paths := []string{filepath.Join(root, "doc.txt"), filepath.Join(root, "reverted.txt")}
	tracker := New()
	for _, p := range paths {
		writeTestFile(t, root, filepath.Base(p), "existing edits\n")
	}
	if err := tracker.BeginCall("turn", "pudding", []string{root}, paths); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		writeTestFile(t, root, filepath.Base(p), "intermediate\n")
	}
	if err := tracker.EndCall("turn", "pudding"); err != nil {
		t.Fatal(err)
	}

	// The external editor has already written both files when the event arrives.
	writeTestFile(t, root, "doc.txt", "final\n")
	writeTestFile(t, root, "reverted.txt", "existing edits\n")
	if err := tracker.BeginCallWithOrigin("turn", "editor", []string{root}, nil, store.FileChangeOriginStructured, paths...); err != nil {
		t.Fatal(err)
	}
	if err := tracker.EndFileEdit("turn", "editor", nil); err != nil {
		t.Fatal(err)
	}
	changes, err := tracker.Finish("turn")
	if err != nil || len(changes) != 1 || changes[0].Path != "doc.txt" || changes[0].OldContent != "existing edits\n" || changes[0].NewContent != "final\n" {
		t.Fatalf("net changes=%+v err=%v", changes, err)
	}
}

func TestTrackerMarksCommandObservedChanges(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "formatted.go")
	writeTestFile(t, root, "formatted.go", "package main\n")

	tracker := New()
	if err := tracker.BeginCallWithOrigin(
		"turn_command", "call_command", []string{root}, []string{path},
		store.FileChangeOriginCommandObserved,
	); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "formatted.go", "package formatted\n")
	if err := tracker.EndCall("turn_command", "call_command"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_command")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Path != "formatted.go" || changes[0].Origin != store.FileChangeOriginCommandObserved {
		t.Fatalf("command-observed changes = %+v", changes)
	}
}

func TestTrackerPairsDuplicateRenamesDeterministically(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "a.txt", "same\n")
	writeTestFile(t, root, "b.txt", "same\n")

	tracker := New()
	targets := []string{
		filepath.Join(root, "a.txt"),
		filepath.Join(root, "b.txt"),
		filepath.Join(root, "c.txt"),
		filepath.Join(root, "d.txt"),
	}
	if err := tracker.BeginCall("turn_rename", "call_rename", []string{root}, targets); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "c.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "b.txt"), filepath.Join(root, "d.txt")); err != nil {
		t.Fatal(err)
	}
	if err := tracker.EndCall("turn_rename", "call_rename"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_rename")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].OriginalPath != "a.txt" || changes[0].Path != "c.txt" || changes[1].OriginalPath != "b.txt" || changes[1].Path != "d.txt" {
		t.Fatalf("rename changes = %+v", changes)
	}
}

func TestTrackerEmptyAndRootTargetsDoNotScanProject(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "main.go", "package main\n")

	tracker := New()
	if err := tracker.BeginCall("turn_empty", "call_empty", []string{root}, nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "main.go", "package changed\n")
	if err := tracker.EndCall("turn_empty", "call_empty"); err != nil {
		t.Fatal(err)
	}
	changes, err := tracker.Finish("turn_empty")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("empty targets scanned project: %+v", changes)
	}

	if err := tracker.BeginCall("turn_root", "call_root", []string{root}, []string{root}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "main.go", "package changed_again\n")
	if err := tracker.EndCall("turn_root", "call_root"); err != nil {
		t.Fatal(err)
	}
	changes, err = tracker.Finish("turn_root")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("project-root target scanned project: %+v", changes)
	}
}

func TestTrackerMarksBinaryAndLargeFilesWithoutContent(t *testing.T) {
	root := t.TempDir()
	binaryPath := filepath.Join(root, "image.bin")
	largePath := filepath.Join(root, "large.txt")
	if err := os.WriteFile(binaryPath, []byte{0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(largePath, make([]byte, maxSnapshotContentBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}

	tracker := New()
	targets := []string{binaryPath, largePath}
	if err := tracker.BeginCall("turn_non_text", "call_non_text", []string{root}, targets); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte{0, 1, 3}, 0o644); err != nil {
		t.Fatal(err)
	}
	large := make([]byte, maxSnapshotContentBytes+2)
	large[len(large)-1] = 1
	if err := os.WriteFile(largePath, large, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tracker.EndCall("turn_non_text", "call_non_text"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_non_text")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	byPath := make(map[string]store.TurnFileChangeInput, len(changes))
	for _, change := range changes {
		byPath[change.Path] = change
	}
	if change := byPath["image.bin"]; !change.Binary || change.OldContent != "" || change.NewContent != "" ||
		string(change.OldData) != string([]byte{0, 1, 2}) || string(change.NewData) != string([]byte{0, 1, 3}) ||
		change.SnapshotVersion != 1 || change.OldDigest == "" || change.NewDigest == "" || change.OldType != "file" || change.NewType != "file" {
		t.Fatalf("binary change = %+v", change)
	}
	if change := byPath["large.txt"]; !change.TooLarge || change.OldContent != "" || change.NewContent != "" {
		t.Fatalf("large change = %+v", change)
	}
}

func TestTrackerKeepsEachSideOfTextBinaryConversion(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "mixed.dat")
	if err := os.WriteFile(path, []byte("text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tracker := New()
	if err := tracker.BeginCall("turn_mixed", "call_mixed", []string{root}, []string{path}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte{0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := tracker.EndCall("turn_mixed", "call_mixed"); err != nil {
		t.Fatal(err)
	}
	changes, err := tracker.Finish("turn_mixed")
	if err != nil || len(changes) != 1 {
		t.Fatalf("changes=%+v err=%v", changes, err)
	}
	change := changes[0]
	if change.OldBinary || !change.NewBinary || change.OldContent != "text\n" || string(change.NewData) != string([]byte{0, 1, 2}) {
		t.Fatalf("mixed change=%+v", change)
	}
}

func TestTrackerStructuredCallExcludesUnownedExternalChanges(t *testing.T) {
	root := t.TempDir()
	ownedPath := filepath.Join(root, "owned.txt")
	externalPath := filepath.Join(root, "external.txt")
	writeTestFile(t, root, "owned.txt", "before\n")
	writeTestFile(t, root, "external.txt", "before\n")

	tracker := New()
	if err := tracker.BeginCall("turn_scoped", "call_scoped", []string{root}, []string{ownedPath}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "owned.txt", "tool change\n")
	writeTestFile(t, root, "external.txt", "outside change\n")
	if err := tracker.EndCall("turn_scoped", "call_scoped"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_scoped")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Path != "owned.txt" || changes[0].Origin != store.FileChangeOriginStructured {
		t.Fatalf("changes = %+v", changes)
	}
	if content, err := os.ReadFile(externalPath); err != nil || string(content) != "outside change\n" {
		t.Fatalf("external file = %q, err = %v", content, err)
	}
}

func TestTrackerUsesCallBoundaryInsteadOfFinishWorkspaceState(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	writeTestFile(t, root, "main.go", "user before call\n")

	tracker := New()
	if err := tracker.BeginCall("turn_boundary", "call_boundary", []string{root}, []string{path}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "main.go", "structured result\n")
	if err := tracker.EndCall("turn_boundary", "call_boundary"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "main.go", "user after call\n")

	changes, err := tracker.Finish("turn_boundary")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].OldContent != "user before call\n" || changes[0].NewContent != "structured result\n" {
		t.Fatalf("call-boundary changes = %+v", changes)
	}
}

func TestTrackerExplicitDirectoryIncludesGeneratedResources(t *testing.T) {
	root := t.TempDir()
	dist := filepath.Join(root, "dist")
	writeTestFile(t, root, "dist/app.js", "before\n")
	writeTestFile(t, root, "dist/assets/icon.svg", "<svg />\n")

	tracker := New()
	if err := tracker.BeginCall("turn_dist", "call_dist", []string{root}, []string{dist}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "dist/app.js", "after\n")
	writeTestFile(t, root, "dist/assets/new.svg", "<svg>new</svg>\n")
	if err := tracker.EndCall("turn_dist", "call_dist"); err != nil {
		t.Fatal(err)
	}

	changes, err := tracker.Finish("turn_dist")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Path != "dist/app.js" || changes[1].Path != "dist/assets/new.svg" {
		t.Fatalf("generated resource changes = %+v", changes)
	}
}

func TestTrackerSkipsOnlyGitIgnoredUntrackedFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-q")
	writeTestFile(t, root, ".gitignore", ".codex-tmp/\n")
	writeTestFile(t, root, "src/.gitignore", "*.log\n!keep.log\n")
	writeTestFile(t, root, ".codex-tmp/tracked.js", "before\n")
	git("add", "-f", ".codex-tmp/tracked.js")
	tracker := New()
	temp := filepath.Join(root, ".codex-tmp")
	if err := tracker.BeginCallWithOrigin("unpack", "command", []string{root}, []string{temp}, store.FileChangeOriginCommandObserved); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, ".codex-tmp/package/dist/adapter.js", "generated\n")
	if err := tracker.EndCall("unpack", "command"); err != nil {
		t.Fatal(err)
	}
	changes, err := tracker.Finish("unpack")
	if err != nil || len(changes) != 0 {
		t.Fatalf("ignored-only turn: %+v, %v", changes, err)
	}

	ignoredTurn, err := replayTestStore(t, root, changes).GetConversationTurn(context.Background(), "session", "turn")
	if err != nil || len(ignoredTurn.FileChanges) != 0 || ignoredTurn.FileChangeState != "" {
		t.Fatalf("ignored-only turn has a saved change card: %+v, %v", ignoredTurn, err)
	}

	// Cross the ignore boundary in the same call as a tracked edit.
	hidden := filepath.Join(root, ".hidden")
	writeTestFile(t, root, ".hidden", "move me\n")
	if err := tracker.BeginCall("mixed", "edit", []string{root}, []string{temp, hidden, filepath.Join(root, "src")}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(hidden, filepath.Join(temp, "moved")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, ".codex-tmp/tracked.js", "after\n")
	writeTestFile(t, root, "src/generated.log", "ignored\n")
	writeTestFile(t, root, "src/keep.log", "included\n")
	if err := tracker.EndCall("mixed", "edit"); err != nil {
		t.Fatal(err)
	}
	changes, err = tracker.Finish("mixed")
	if err != nil || len(changes) != 3 {
		t.Fatalf("mixed turn: %+v, %v", changes, err)
	}
	if got := changes[0]; got.Path != ".codex-tmp/tracked.js" || got.Kind != store.FileChangeModified || got.Additions != 1 || got.Deletions != 1 {
		t.Fatalf("force-added file: %+v", got)
	}
	if got := changes[1]; got.Path != ".hidden" || got.Kind != store.FileChangeDeleted || got.Deletions != 1 {
		t.Fatalf("move into ignored directory: %+v", got)
	}
	if got := changes[2]; got.Path != "src/keep.log" || got.Kind != store.FileChangeAdded || got.Additions != 1 {
		t.Fatalf("negated ignore rule: %+v", got)
	}
	st := replayTestStore(t, root, changes)
	if _, err := NewReplayer(st).Apply(context.Background(), "session", "turn", ReplayUndo, []string{root}, replayTestRevision(t, st)); err != nil {
		t.Fatal(err)
	}
	assertReplayTestFile(t, root, ".codex-tmp/tracked.js", []byte("before\n"))
	assertReplayTestFile(t, root, ".codex-tmp/moved", []byte("move me\n"))
	assertReplayTestFile(t, root, "src/generated.log", []byte("ignored\n"))
	assertReplayTestFile(t, root, ".hidden", []byte("move me\n"))
	assertReplayTestMissing(t, root, "src/keep.log")
}

func TestTrackerDiscardPreventsLateCallStateLeak(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "main.go")
	writeTestFile(t, root, "main.go", "package main\n")

	tracker := New()
	if err := tracker.BeginCall("turn_discard", "call_discard", []string{root}, []string{path}); err != nil {
		t.Fatal(err)
	}
	tracker.Discard("turn_discard")
	writeTestFile(t, root, "main.go", "package changed\n")
	if err := tracker.EndCall("turn_discard", "call_discard"); err != nil {
		t.Fatal(err)
	}
	changes, err := tracker.Finish("turn_discard")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 {
		t.Fatalf("discarded turn leaked changes: %+v", changes)
	}
}

func writeTestFile(t *testing.T, root, relative, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTrackerOnlyRecordsConfirmedTextEdits(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	roots := []string{root}
	path := func(name string) string { return filepath.Join(root, name) }
	tracker := New()
	for _, name := range []string{"mixed", "unconfirmed", "overwrite", "mismatch"} {
		writeTestFile(t, root, name, "previous\n")
	}
	writeTestFile(t, outside, "external", "new\n")
	if err := tracker.BeginCall("turn", "pudding", roots, []string{path("mixed")}); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "mixed", "middle\n")
	if err := tracker.EndCall("turn", "pudding"); err != nil {
		t.Fatal(err)
	}

	var before TextBaselines
	before.Capture(roots, []string{path("mixed"), path("overwrite"), path("mismatch")})
	for _, name := range []string{"mixed", "overwrite", "mismatch", "unconfirmed"} {
		writeTestFile(t, root, name, "new\n")
	}
	previous := "previous\n"
	tracker.RecordTextEdits("turn", roots, before, []TextEdit{
		{Path: path("mixed"), NewText: "new\n"},
		{Path: path("overwrite"), NewText: "new\n"},
		{Path: path("mismatch"), OldText: &previous, NewText: "different\n"},
		{Path: path("unconfirmed"), NewText: "new\n"},
		{Path: filepath.Join(outside, "external"), OldText: &previous, NewText: "new\n"},
	})
	changes, err := tracker.Finish("turn")
	if err != nil || len(changes) != 2 || changes[0].Path != "mixed" || changes[1].Path != "overwrite" {
		t.Fatalf("changes=%+v err=%v", changes, err)
	}
	for _, change := range changes {
		if change.Kind != store.FileChangeModified || change.OldContent != previous || change.NewContent != "new\n" {
			t.Fatalf("unverified edit: %+v", change)
		}
	}
}

func TestTrackerMatchesConsecutiveTextEditsAfterBothWrites(t *testing.T) {
	root := t.TempDir()
	roots := []string{root}
	tracker := New()
	previous, middle, final := "original\n", "middle\n", "final\n"
	// The ACP start was already late when it was observed. Both completions
	// arrived after the file had reached its final state.
	path := filepath.Join(root, "demo.txt")
	writeTestFile(t, root, "demo.txt", middle)
	var before TextBaselines
	before.Capture(roots, []string{path})
	writeTestFile(t, root, "demo.txt", final)
	tracker.RecordTextEdits("turn", roots, before, []TextEdit{{Path: path, OldText: &previous, NewText: middle}})
	tracker.RecordTextEdits("turn", roots, TextBaselines{}, []TextEdit{{Path: path, OldText: &middle, NewText: final}})
	changes, err := tracker.Finish("turn")
	if err != nil || len(changes) != 1 || changes[0].OldContent != previous || changes[0].NewContent != final {
		t.Fatalf("consecutive edits=%+v err=%v", changes, err)
	}
}
