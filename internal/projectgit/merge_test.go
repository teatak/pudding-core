package projectgit

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestMergeCleanConflictAndAbort(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		res := run(ctx, dir, metadataLimitBytes, args...)
		if res.err != nil {
			t.Fatalf("git %v failed: %v %s", args, res.err, res.stderr)
		}
	}

	runGit("init", "-b", "main")
	runGit("config", "user.name", "Tester")
	runGit("config", "user.email", "tester@example.com")

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := Discover(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "base", true); err != nil {
		t.Fatal(err)
	}

	// Clean fast-forward / normal merge
	if _, err := CreateBranch(ctx, repo, "feat-clean"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "add b", true); err != nil {
		t.Fatal(err)
	}
	if _, err := SwitchBranch(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	status, err := Merge(ctx, repo, "feat-clean")
	if err != nil {
		t.Fatalf("clean merge failed: %v", err)
	}
	if status.Merging || status.Conflicted != 0 || len(status.Files) != 0 {
		t.Fatalf("unexpected status after clean merge: %+v", status)
	}

	// Conflict merge + abort
	if _, err := CreateBranch(ctx, repo, "feat-conflict"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("from feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "feature edit", true); err != nil {
		t.Fatal(err)
	}
	if _, err := SwitchBranch(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("from main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "main edit", true); err != nil {
		t.Fatal(err)
	}

	status, err = Merge(ctx, repo, "feat-conflict")
	if err != nil {
		t.Fatalf("conflict merge should return status, got err: %v", err)
	}
	if !status.Merging || status.Conflicted != 1 || status.MergeMessage == "" {
		t.Fatalf("expected merging=true, conflicted=1, mergeMessage!=empty, got: %+v", status)
	}

	status, err = AbortMerge(ctx, repo)
	if err != nil {
		t.Fatalf("abort merge failed: %v", err)
	}
	if status.Merging || status.Conflicted != 0 || len(status.Files) != 0 {
		t.Fatalf("expected clean status after abort, got: %+v", status)
	}

	// Conflict merge + resolve with theirs
	status, err = Merge(ctx, repo, "feat-conflict")
	if err != nil || !status.Merging || status.Conflicted != 1 {
		t.Fatalf("expected merge conflict, got status=%+v err=%v", status, err)
	}
	status, err = ResolveConflicts(ctx, repo, []string{"a.txt"}, "theirs")
	if err != nil {
		t.Fatalf("ResolveConflicts failed: %v", err)
	}
	if status.Conflicted != 0 || status.Staged != 1 {
		t.Fatalf("expected 0 conflicted and 1 staged, got %+v", status)
	}
	data, err := os.ReadFile(filepath.Join(dir, "a.txt"))
	if err != nil || string(data) != "from feature\n" {
		t.Fatalf("expected theirs content, got %q err=%v", string(data), err)
	}
}
