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

func TestResolveAndFinishMerge(t *testing.T) {
	for _, test := range []struct {
		name       string
		strategy   string
		deletedBy  string
		wantStaged int
		stageAll   bool
	}{
		{name: "keep current contents", strategy: "ours"},
		{name: "keep current deletion", strategy: "ours", deletedBy: "ours"},
		{name: "accept incoming deletion and commit all", strategy: "theirs", deletedBy: "theirs", wantStaged: 2, stageAll: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			root := newRepository(t)
			repo, err := Discover(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, root, "edited.txt", "base edit\n")
			writeFile(t, root, "another file.txt", "base file\n")
			base, err := Commit(ctx, repo, "base", true)
			if err != nil {
				t.Fatal(err)
			}

			git(t, root, "switch", "-c", "incoming")
			writeFile(t, root, "edited.txt", "theirs\n")
			if test.deletedBy == "theirs" {
				if err := os.Remove(filepath.Join(root, "another file.txt")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFile(t, root, "another file.txt", "their contents\n")
			}
			incoming, err := Commit(ctx, repo, "incoming change", true)
			if err != nil {
				t.Fatal(err)
			}

			git(t, root, "switch", base.Branch)
			writeFile(t, root, "edited.txt", "ours\n")
			if test.deletedBy == "ours" {
				if err := os.Remove(filepath.Join(root, "another file.txt")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFile(t, root, "another file.txt", "our contents\n")
			}
			current, err := Commit(ctx, repo, "current change", true)
			if err != nil {
				t.Fatal(err)
			}

			merged, err := Merge(ctx, repo, "incoming")
			if err != nil || !merged.Merging || merged.Conflicted != 2 {
				t.Fatalf("expected two conflicts: %+v, %v", merged, err)
			}
			resolved, err := ResolveConflicts(ctx, repo, []string{"edited.txt", "another file.txt"}, test.strategy)
			if err != nil || !resolved.Merging || resolved.Conflicted != 0 || resolved.Staged != test.wantStaged {
				t.Fatalf("unexpected resolved status: %+v, %v", resolved, err)
			}
			if test.stageAll {
				writeFile(t, root, "merge notes.txt", "notes from resolving the merge\n")
				resolved, err = ReadStatus(ctx, repo)
				if err != nil {
					t.Fatal(err)
				}
			}

			finished, err := CommitOnce(ctx, repo, "finish merge", test.stageAll, MutationRequest{
				ID: "finish-merge", Scope: "test", ExpectedRevision: resolved.Revision,
			})
			if err != nil || finished.Merging || len(finished.Files) != 0 {
				t.Fatalf("expected clean merge completion: %+v, %v", finished, err)
			}
			if parents := git(t, root, "show", "-s", "--format=%P", "HEAD"); parents != current.Head+" "+incoming.Head {
				t.Fatalf("merge commit parents = %q", parents)
			}
			if content := git(t, root, "show", "HEAD:edited.txt"); content != test.strategy {
				t.Fatalf("merge kept %q, want %q", content, test.strategy)
			}
			if test.stageAll {
				if content := git(t, root, "show", "HEAD:merge notes.txt"); content != "notes from resolving the merge" {
					t.Fatalf("commit all kept %q, want the merge notes", content)
				}
			}
			if test.deletedBy == "" {
				if content := git(t, root, "show", "HEAD:another file.txt"); content != "our contents" {
					t.Fatalf("merge kept %q, want our contents", content)
				}
			} else {
				if paths := git(t, root, "ls-tree", "--name-only", "HEAD", "--", "another file.txt"); paths != "" {
					t.Fatalf("merge kept deleted file %q", paths)
				}
				if _, err := os.Lstat(filepath.Join(root, "another file.txt")); !os.IsNotExist(err) {
					t.Fatalf("deleted file remains in the worktree: %v", err)
				}
			}
			if _, err := Commit(ctx, repo, "ordinary empty commit", false); ErrorCode(err) != CodeNoStagedChanges {
				t.Fatalf("ordinary empty commit returned %v", err)
			}
		})
	}
}
