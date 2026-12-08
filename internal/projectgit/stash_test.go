package projectgit

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStashLifecycleAndConflictResolve(t *testing.T) {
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

	// Stash push + list + apply + drop + pop
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, err := CreateStash(ctx, repo, "save wip", true)
	if err != nil {
		t.Fatalf("CreateStash failed: %v", err)
	}
	if len(status.Files) != 0 {
		t.Fatalf("expected clean worktree after stash, got %+v", status.Files)
	}
	stashes, err := ListStashes(ctx, repo)
	if err != nil {
		t.Fatalf("ListStashes failed: %v", err)
	}
	if len(stashes) != 1 || stashes[0].Ref != "stash@{0}" {
		t.Fatalf("unexpected stashes: %+v", stashes)
	}

	status, err = ApplyStash(ctx, repo, "stash@{0}", true)
	if err != nil {
		t.Fatalf("Pop stash failed: %v", err)
	}
	if len(status.Files) != 2 {
		t.Fatalf("expected 2 restored files after pop, got %+v", status.Files)
	}
	stashes, err = ListStashes(ctx, repo)
	if err != nil || len(stashes) != 0 {
		t.Fatalf("expected 0 stashes after pop, got %+v, err=%v", stashes, err)
	}

	// Drop test
	if _, err := CreateStash(ctx, repo, "drop me", true); err != nil {
		t.Fatal(err)
	}
	if _, err := DropStash(ctx, repo, "stash@{0}"); err != nil {
		t.Fatalf("DropStash failed: %v", err)
	}
	stashes, err = ListStashes(ctx, repo)
	if err != nil || len(stashes) != 0 {
		t.Fatalf("expected 0 stashes after drop, got %+v", stashes)
	}

	// Conflict resolve (theirs)
	if _, err := CreateBranch(ctx, repo, "feat"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("from feat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "feat edit", true); err != nil {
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
	status, err = Merge(ctx, repo, "feat")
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
	if err != nil || string(data) != "from feat\n" {
		t.Fatalf("expected theirs content, got %q err=%v", string(data), err)
	}
}
