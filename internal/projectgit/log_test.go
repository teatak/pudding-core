package projectgit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogCommitDiffAmendAndUndo(t *testing.T) {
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

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := Discover(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "initial commit", true); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, repo, "second commit", true); err != nil {
		t.Fatal(err)
	}

	commits, err := ReadLog(ctx, repo, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 || commits[0].Subject != "second commit" || !commits[0].Unpushed {
		t.Fatalf("unexpected log: %+v", commits)
	}

	diff, err := ReadCommitDiff(ctx, repo, commits[0].Hash, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if diff.Subject != "second commit" || diff.Additions != 1 || !strings.Contains(diff.Patch, "+two") || len(diff.Files) != 1 || diff.Files[0].Kind != "modified" {
		t.Fatalf("unexpected commit diff: %+v", diff)
	}

	fileDiff, err := ReadCommitFileDiff(ctx, repo, commits[0].Hash, "a.txt", "", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if fileDiff.OldContent != "one\n" || fileDiff.NewContent != "one\ntwo\n" {
		t.Fatalf("unexpected commit file diff: %+v", fileDiff)
	}

	if _, err := Amend(ctx, repo, "second commit amended", false); err != nil {
		t.Fatal(err)
	}
	commits, err = ReadLog(ctx, repo, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 || commits[0].Subject != "second commit amended" {
		t.Fatalf("expected amended commit, got: %+v", commits)
	}

	status, err := UndoLastCommit(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if status.Staged != 1 {
		t.Fatalf("expected 1 staged file after soft undo, got %+v", status)
	}
	commits, err = ReadLog(ctx, repo, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 1 || commits[0].Subject != "initial commit" {
		t.Fatalf("expected 1 commit after undo, got: %+v", commits)
	}
}
