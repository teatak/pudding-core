package projectgit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGitFileOperationsPreserveFileNameWhitespace(t *testing.T) {
	requireGit(t)
	for _, path := range []string{" note.txt", "note.txt "} {
		t.Run(path, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.HasSuffix(path, " ") {
				t.Skip("Windows does not preserve trailing spaces in ordinary file names")
			}
			root := newRepository(t)
			neighbor := strings.TrimSpace(path)
			writeFile(t, root, path, "selected base\n")
			writeFile(t, root, neighbor, "neighbor base\n")
			git(t, root, "add", ".")
			git(t, root, "commit", "-m", "base")
			writeFile(t, root, path, "selected edit\n")
			writeFile(t, root, neighbor, "neighbor edit\n")
			ctx := context.Background()
			repo, err := Discover(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			for _, staged := range []bool{false, true} {
				if staged {
					if _, err := Stage(ctx, repo, []string{path}); err != nil {
						t.Fatal(err)
					}
				}
				diff, err := ReadFileDiff(ctx, repo, path, staged, 1<<20)
				if err != nil || diff.Path != path || diff.OldContent != "selected base\n" || diff.NewContent != "selected edit\n" {
					t.Fatalf("diff changed the selected file: %+v err=%v", diff, err)
				}
			}
			status, err := Unstage(ctx, repo, []string{path})
			if err != nil || status.Staged != 0 || status.Unstaged != 2 {
				t.Fatalf("unstage: %+v err=%v", status, err)
			}
			status, err = Discard(ctx, repo, []string{path})
			if err != nil || len(status.Files) != 1 || status.Files[0].Path != neighbor {
				t.Fatalf("discard changed wrong file: %+v err=%v", status, err)
			}
			for file, want := range map[string]string{path: "selected base\n", neighbor: "neighbor edit\n"} {
				content, err := os.ReadFile(filepath.Join(root, file))
				if err != nil || string(content) != want {
					t.Fatalf("worktree %q: %q want %q err=%v", file, content, want, err)
				}
			}
		})
	}
}

func TestStatusAndFileDiff(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	writeFile(t, root, "tracked.txt", "base\n")
	git(t, root, "add", "tracked.txt")
	git(t, root, "commit", "-m", "initial")

	writeFile(t, root, "tracked.txt", "working\n")
	writeFile(t, root, "untracked.txt", "new\n")
	repo, err := Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	status, err := ReadStatus(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if status.Head == "" || status.Branch == "" || status.Unstaged != 1 || status.Untracked != 1 || len(status.Files) != 2 {
		t.Fatalf("unexpected status: %+v", status)
	}
	for _, file := range status.Files {
		switch file.Path {
		case "tracked.txt":
			if file.Kind != "modified" || file.WorktreeStatus != "M" {
				t.Fatalf("tracked file: %+v", file)
			}
		case "untracked.txt":
			if file.Kind != "untracked" {
				t.Fatalf("untracked file: %+v", file)
			}
		default:
			t.Fatalf("unexpected file: %+v", file)
		}
	}
	diff, err := ReadFileDiff(context.Background(), repo, "tracked.txt", false, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if diff.OldContent != "base\n" || diff.NewContent != "working\n" || diff.Staged {
		t.Fatalf("unexpected working tree diff: %+v", diff)
	}
	untracked, err := ReadFileDiff(context.Background(), repo, "untracked.txt", false, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if untracked.OldContent != "" || untracked.NewContent != "new\n" {
		t.Fatalf("unexpected untracked diff: %+v", untracked)
	}

	git(t, root, "add", "tracked.txt")
	staged, err := ReadFileDiff(context.Background(), repo, "tracked.txt", true, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if staged.OldContent != "base\n" || staged.NewContent != "working\n" || !staged.Staged {
		t.Fatalf("unexpected staged diff: %+v", staged)
	}
}

func TestPatchDiffScopesLiteralPathsAndContext(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	repo := Repository{ProjectRoot: root, Root: root}
	names := []string{"nested/selected.txt", "a[1].txt", "a1.txt", "--option.txt"}
	if runtime.GOOS != "windows" {
		names = append(names, ":(glob)*.txt", " leading trailing ")
	}
	base := "before-one\nbefore-two\nold\nafter-one\nafter-two\n"
	for _, name := range names {
		writeFile(t, root, name, base)
	}
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "fixtures")
	for _, name := range names {
		writeFile(t, root, name, strings.Replace(base, "old", "new", 1))
	}
	read := func(staged bool, opts PatchDiffOptions) PatchDiff {
		t.Helper()
		diff, err := ReadPatchDiffWithOptions(t.Context(), repo, staged, 128<<10, opts)
		if err != nil {
			t.Fatal(err)
		}
		return diff
	}
	for _, name := range names {
		paths, err := NormalizeDiffPaths([]string{name, name})
		if err != nil || len(paths) != 1 || paths[0] != name {
			t.Fatalf("paths=%q err=%v", paths, err)
		}
		got := read(false, PatchDiffOptions{Paths: paths})
		if len(got.Files) != 1 || got.Files[0].Path != name || got.Files[0].Additions != 1 || got.Additions != 1 || got.Deletions != 1 || strings.Contains(got.Patch, "\n before-two\n") || !strings.Contains(got.Patch, "+new") {
			t.Fatalf("%q: %+v", name, got)
		}
	}
	opts := PatchDiffOptions{Paths: names[:1], ContextLines: 2}
	focused := read(false, opts)
	if !strings.Contains(focused.Patch, "\n before-two\n") || !strings.Contains(focused.Patch, "\n after-two\n") {
		t.Fatalf("missing context: %+v", focused)
	}
	summary := read(false, PatchDiffOptions{SummaryOnly: true})
	if len(summary.Files) != len(names) || summary.Patch != "" || summary.Truncated {
		t.Fatalf("summary: %+v", summary)
	}
	git(t, root, "--literal-pathspecs", "add", "--", names[0])
	if staged := read(true, opts); len(staged.Files) != 1 || !strings.Contains(staged.Patch, "+new") {
		t.Fatalf("staged: %+v", staged)
	}
	if unstaged := read(false, opts); len(unstaged.Files) != 0 || unstaged.Patch != "" {
		t.Fatalf("staged change leaked: %+v", unstaged)
	}
	for _, invalid := range [][]string{{"../outside"}, {root}, {".git/config"}, {""}, {"."}, {"bad\x00name"}, make([]string, 513)} {
		if _, err := ReadPatchDiffWithOptions(t.Context(), repo, false, 1024, PatchDiffOptions{Paths: invalid}); ErrorCode(err) != CodeInvalidPath {
			t.Fatalf("invalid paths %q: %v", invalid, err)
		}
	}
	for _, lines := range []int{-1, 101} {
		if _, err := ReadPatchDiffWithOptions(t.Context(), repo, false, 1024, PatchDiffOptions{ContextLines: lines}); ErrorCode(err) != CodeInvalidPath {
			t.Fatalf("invalid context %d: %v", lines, err)
		}
	}
}

func TestLogBeforeFirstCommit(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	repo := Repository{ProjectRoot: root, Root: root}
	if entries, err := ReadLog(t.Context(), repo, 20); err != nil || len(entries) != 0 {
		t.Fatalf("initially empty history: %v %v", entries, err)
	}
}

func TestPatchDiffTruncationKeepsStatisticsAndAllowsFocusedRead(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	repo := Repository{ProjectRoot: root, Root: root}
	writeFile(t, root, "large.txt", "base\n")
	writeFile(t, root, "tracked.txt", "one\n")
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "baseline")
	writeFile(t, root, "large.txt", strings.Repeat("large changed line\n", 12000))
	writeFile(t, root, "tracked.txt", "one\nsmall change\n")
	all, err := ReadPatchDiff(t.Context(), repo, false, 128<<10)
	if err != nil || !all.Truncated || len(all.Files) != 2 || all.Additions != 12001 || all.Deletions != 1 || !strings.Contains(all.Patch, "output truncated") {
		t.Fatalf("truncated=%t files=%+v additions=%d deletions=%d err=%v", all.Truncated, all.Files, all.Additions, all.Deletions, err)
	}
	focused, err := ReadPatchDiffWithOptions(t.Context(), repo, false, 128<<10, PatchDiffOptions{Paths: []string{"tracked.txt"}})
	if err != nil || focused.Truncated || len(focused.Files) != 1 || focused.Additions != 1 || focused.Deletions != 0 || strings.Contains(focused.Patch, "large changed") || !strings.Contains(focused.Patch, "+small change") {
		t.Fatalf("focused diff: %+v err=%v", focused, err)
	}
}

func TestDiscoverRejectsRepositoryOutsideProjectRoot(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	subdir := filepath.Join(root, "nested")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Discover(context.Background(), subdir)
	if ErrorCode(err) != CodeRepositoryOutsideRoot {
		t.Fatalf("error = %v, code = %q", err, ErrorCode(err))
	}
}

func TestUnstageEditedFilesBeforeFirstCommit(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	writeFile(t, root, "new.txt", "staged\n")
	writeFile(t, root, "keep.txt", "keep staged\n")
	repo, err := Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Stage(context.Background(), repo, []string{"new.txt", "keep.txt"}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "new.txt", "edited after staging\n")
	status, err := Unstage(context.Background(), repo, []string{"new.txt"})
	if err != nil || status.Staged != 1 || status.Untracked != 1 {
		t.Fatalf("unstage edited file: status=%+v err=%v", status, err)
	}
	for _, file := range status.Files {
		if (file.Path == "new.txt" && file.Kind != "untracked") || (file.Path == "keep.txt" && file.IndexStatus != "A") {
			t.Fatalf("unstage changed the wrong index entry: %+v", file)
		}
	}
	content, err := os.ReadFile(filepath.Join(root, "new.txt"))
	if err != nil || string(content) != "edited after staging\n" {
		t.Fatalf("unstage changed worktree: %q %v", content, err)
	}
}

func TestStatusParsesRenameAndStagedDeletion(t *testing.T) {
	requireGit(t)
	root := newRepository(t)
	writeFile(t, root, "before.txt", "content\n")
	writeFile(t, root, "delete.txt", "delete\n")
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "initial")
	git(t, root, "mv", "before.txt", "after.txt")
	if err := os.Remove(filepath.Join(root, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "delete.txt")

	repo, err := Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	status, err := ReadStatus(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if status.Staged != 2 {
		t.Fatalf("staged count = %d, files = %+v", status.Staged, status.Files)
	}
	var renamed bool
	for _, file := range status.Files {
		if file.Path == "after.txt" && file.OriginalPath == "before.txt" && file.Kind == "renamed" {
			renamed = true
		}
	}
	if !renamed {
		t.Fatalf("rename not found: %+v", status.Files)
	}
	patch, err := ReadPatchDiffWithOptions(t.Context(), repo, true, 1<<20, PatchDiffOptions{ContextLines: 3})
	if err != nil || len(patch.Files) != 2 {
		t.Fatalf("staged diff: %+v err=%v", patch.Files, err)
	}
	var renameDiff bool
	for _, file := range patch.Files {
		if file.Path == "after.txt" && file.OriginalPath == "before.txt" {
			renameDiff = true
		}
	}
	if !renameDiff {
		t.Fatalf("missing rename in diff: %+v", patch.Files)
	}
	deleted, err := ReadFileDiff(context.Background(), repo, "delete.txt", true, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.OldContent != "delete\n" || deleted.NewContent != "" {
		t.Fatalf("unexpected deleted diff: %+v", deleted)
	}
}

func TestInitializeStageUnstageDiscardAndCommit(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	root := t.TempDir()
	repo, err := Initialize(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "config", "core.autocrlf", "false")
	git(t, root, "config", "user.name", "Pudding Test")
	git(t, root, "config", "user.email", "pudding@example.test")
	writeFile(t, root, "tracked.txt", "base\n")
	status, err := Stage(ctx, repo, []string{"tracked.txt"})
	if err != nil || status.Staged != 1 {
		t.Fatalf("stage initial file: status=%+v err=%v", status, err)
	}
	if _, err := Commit(ctx, repo, "initial", false); err != nil {
		t.Fatal(err)
	}

	writeFile(t, root, "tracked.txt", "staged\n")
	writeFile(t, root, "untracked.txt", "new\n")
	status, err = Stage(ctx, repo, []string{"tracked.txt", "untracked.txt"})
	if err != nil || status.Staged != 2 {
		t.Fatalf("stage changes: status=%+v err=%v", status, err)
	}
	status, err = Unstage(ctx, repo, []string{"untracked.txt"})
	if err != nil || status.Staged != 1 || status.Untracked != 1 {
		t.Fatalf("unstage file: status=%+v err=%v", status, err)
	}
	writeFile(t, root, "tracked.txt", "working\n")
	status, err = Discard(ctx, repo, []string{"tracked.txt", "untracked.txt"})
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(root, "tracked.txt"))
	if err != nil || string(content) != "staged\n" {
		t.Fatalf("discard should restore index content: %q err=%v", content, err)
	}
	if _, err := os.Stat(filepath.Join(root, "untracked.txt")); !os.IsNotExist(err) {
		t.Fatalf("untracked file should be removed: %v", err)
	}
	if status.Staged != 1 || status.Unstaged != 0 || status.Untracked != 0 {
		t.Fatalf("unexpected status after discard: %+v", status)
	}
	status, err = Commit(ctx, repo, "update tracked", false)
	if err != nil || !statusIsClean(status) {
		t.Fatalf("commit changes: status=%+v err=%v", status, err)
	}
}

func TestSmartCommitPublishAndSync(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	root := newRepository(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	git(t, filepath.Dir(remote), "init", "--bare", "--quiet", remote)
	git(t, root, "remote", "add", "origin", remote)
	writeFile(t, root, "first.txt", "first\n")

	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	status, err := Commit(ctx, repo, "initial", true)
	if err != nil || !statusIsClean(status) {
		t.Fatalf("smart commit: status=%+v err=%v", status, err)
	}
	status, err = Publish(ctx, repo)
	if err != nil || status.Upstream == "" || status.Ahead != 0 {
		t.Fatalf("publish: status=%+v err=%v", status, err)
	}

	writeFile(t, root, "second.txt", "second\n")
	status, err = Commit(ctx, repo, "second", true)
	if err != nil || status.Ahead != 1 {
		t.Fatalf("second smart commit: status=%+v err=%v", status, err)
	}
	status, err = Sync(ctx, repo)
	if err != nil || status.Ahead != 0 || status.Behind != 0 {
		t.Fatalf("sync: status=%+v err=%v", status, err)
	}
	primaryBranch := status.Branch
	git(t, root, "switch", "-c", "remote-only")
	git(t, root, "push", "origin", "remote-only")
	git(t, root, "switch", primaryBranch)
	git(t, root, "branch", "-d", "remote-only")
	status, err = SwitchBranch(ctx, repo, "origin/remote-only")
	if err != nil || status.Branch != "remote-only" || status.Upstream != "origin/remote-only" {
		t.Fatalf("switch remote branch: status=%+v err=%v", status, err)
	}
}

func TestFetchPullAndPushKeepTheirOperationsSeparate(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	root := newRepository(t)
	remote := filepath.Join(t.TempDir(), "fork.git")
	origin := filepath.Join(t.TempDir(), "origin.git")
	for _, path := range []string{remote, origin} {
		git(t, filepath.Dir(path), "init", "--bare", "--quiet", path)
	}
	git(t, root, "remote", "add", "origin", origin)
	git(t, root, "remote", "add", "fork", remote)
	git(t, root, "config", "status.aheadBehind", "false")
	writeFile(t, root, "remote.txt", "initial\n")
	git(t, root, "add", ".")
	git(t, root, "commit", "-m", "initial")
	git(t, root, "push", "--set-upstream", "fork", "HEAD")
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := ReadStatus(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	peer := t.TempDir()
	git(t, peer, "clone", "--quiet", "--branch", initial.Branch, remote, ".")
	git(t, peer, "config", "core.autocrlf", "false")
	git(t, peer, "config", "user.name", "Pudding Test")
	git(t, peer, "config", "user.email", "pudding@example.test")
	writeFile(t, peer, "remote.txt", "remote update\n")
	git(t, peer, "add", ".")
	git(t, peer, "commit", "-m", "remote update")
	git(t, peer, "push")
	remoteHead := git(t, remote, "rev-parse", "refs/heads/"+initial.Branch)

	status, err := Fetch(ctx, repo)
	if err != nil || status.Head != initial.Head || status.Behind != 1 || status.Upstream != "fork/"+initial.Branch {
		t.Fatalf("fetch must refresh the tracked remote without moving HEAD: %+v err=%v", status, err)
	}
	content, err := os.ReadFile(filepath.Join(root, "remote.txt"))
	if err != nil || string(content) != "initial\n" {
		t.Fatalf("fetch changed the working file: %q err=%v", content, err)
	}
	status, err = Pull(ctx, repo)
	if err != nil || status.Head != remoteHead || status.Behind != 0 {
		t.Fatalf("pull must fast-forward the branch: %+v err=%v", status, err)
	}
	content, err = os.ReadFile(filepath.Join(root, "remote.txt"))
	if err != nil || string(content) != "remote update\n" {
		t.Fatalf("pull did not update the working file: %q err=%v", content, err)
	}

	writeFile(t, root, "local.txt", "local commit\n")
	status, err = Commit(ctx, repo, "local commit", true)
	if err != nil {
		t.Fatal(err)
	}
	localHead := status.Head
	status, err = Pull(ctx, repo)
	if err != nil || status.Head != localHead || status.Ahead != 1 {
		t.Fatalf("pull must leave local commits unpushed: %+v err=%v", status, err)
	}
	if head := git(t, remote, "rev-parse", "refs/heads/"+initial.Branch); head != remoteHead {
		t.Fatalf("pull pushed the local commit: remote HEAD=%s", head)
	}
	writeFile(t, root, "remote.txt", "uncommitted edit\n")
	writeFile(t, root, "untracked.txt", "untracked\n")
	status, err = Push(ctx, repo)
	if err != nil || status.Head != localHead || status.Ahead != 0 || status.Unstaged != 1 || status.Untracked != 1 {
		t.Fatalf("push must preserve uncommitted files: %+v err=%v", status, err)
	}
	if head := git(t, remote, "rev-parse", "refs/heads/"+initial.Branch); head != localHead {
		t.Fatalf("push did not publish the existing commit: remote HEAD=%s", head)
	}
	content, err = os.ReadFile(filepath.Join(root, "remote.txt"))
	if err != nil || string(content) != "uncommitted edit\n" {
		t.Fatalf("push changed the working file: %q err=%v", content, err)
	}

	git(t, peer, "pull", "--ff-only")
	writeFile(t, peer, "peer.txt", "another remote commit\n")
	git(t, peer, "add", ".")
	git(t, peer, "commit", "-m", "peer diverges")
	git(t, peer, "push")
	status, err = Commit(ctx, repo, "local diverges", true)
	if err != nil {
		t.Fatal(err)
	}
	localHead = status.Head
	if _, err := Pull(ctx, repo); ErrorCode(err) != CodePullFailed || !strings.Contains(err.Error(), "Pull failed:") {
		t.Fatalf("diverged pull must report its failed operation: %v", err)
	}
	if head := git(t, root, "rev-parse", "HEAD"); head != localHead {
		t.Fatalf("failed fast-forward pull changed HEAD: %s", head)
	}
	if _, err := Push(ctx, repo); ErrorCode(err) != CodePushFailed || !strings.Contains(err.Error(), "Push failed:") {
		t.Fatalf("non-fast-forward push must report its failed operation: %v", err)
	}

	git(t, remote, "update-ref", "-d", "refs/heads/"+initial.Branch)
	status, err = Fetch(ctx, repo)
	if err != nil || !status.UpstreamMissing || status.Upstream != "fork/"+initial.Branch || status.Head != localHead {
		t.Fatalf("fetch must report a pruned upstream without changing its target or local HEAD: %+v err=%v", status, err)
	}
	status, err = Push(ctx, repo)
	if err != nil || status.UpstreamMissing || status.Upstream != "fork/"+initial.Branch || status.Ahead != 0 || status.Behind != 0 {
		t.Fatalf("push must restore the original upstream: %+v err=%v", status, err)
	}
	if head := git(t, remote, "rev-parse", "refs/heads/"+initial.Branch); head != localHead {
		t.Fatalf("push did not restore the tracked remote branch: %s", head)
	}
	if branches := git(t, origin, "for-each-ref", "--format=%(refname)", "refs/heads/"); branches != "" {
		t.Fatalf("push unexpectedly published to origin: %s", branches)
	}
}

func TestRemoteOperationsRequireConfiguredTargets(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	root := newRepository(t)
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		name string
		run  func(context.Context, Repository) (Status, error)
		code string
	}{{"fetch", Fetch, CodeRemoteUnavailable}, {"pull", Pull, CodeNoUpstream}, {"push", Push, CodeNoUpstream}} {
		t.Run(check.name, func(t *testing.T) {
			if _, err := check.run(ctx, repo); ErrorCode(err) != check.code {
				t.Fatalf("operation without a target: %v, want %s", err, check.code)
			}
		})
	}
}

func TestBranchManagement(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	root := newRepository(t)
	writeFile(t, root, "tracked.txt", "base\n")
	git(t, root, "add", "tracked.txt")
	git(t, root, "commit", "-m", "initial")
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	original, err := ReadStatus(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	status, err := CreateBranch(ctx, repo, "feature/test")
	if err != nil || status.Branch != "feature/test" {
		t.Fatalf("create branch: status=%+v err=%v", status, err)
	}
	status, err = RenameCurrentBranch(ctx, repo, "feature/renamed")
	if err != nil || status.Branch != "feature/renamed" {
		t.Fatalf("rename branch: status=%+v err=%v", status, err)
	}
	status, err = SwitchBranch(ctx, repo, original.Branch)
	if err != nil || status.Branch != original.Branch {
		t.Fatalf("switch branch: status=%+v err=%v", status, err)
	}
	branches, err := ListBranches(ctx, repo)
	if err != nil || len(branches) != 2 {
		t.Fatalf("list branches: branches=%+v err=%v", branches, err)
	}
	if branches[0].Name != "feature/renamed" || branches[1].Name != original.Branch {
		t.Fatalf("branches should keep name order: %+v", branches)
	}
	status, err = DeleteBranch(ctx, repo, "feature/renamed")
	if err != nil || status.Branch != original.Branch {
		t.Fatalf("delete branch: status=%+v err=%v", status, err)
	}
	branches, err = ListBranches(ctx, repo)
	if err != nil || len(branches) != 1 {
		t.Fatalf("branches after delete: branches=%+v err=%v", branches, err)
	}
}

func statusIsClean(status Status) bool {
	return len(status.Files) == 0 && status.Staged == 0 && status.Unstaged == 0 && status.Untracked == 0 && status.Conflicted == 0
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
}

func newRepository(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "--quiet")
	git(t, root, "config", "core.autocrlf", "false")
	git(t, root, "config", "user.name", "Pudding Test")
	git(t, root, "config", "user.email", "pudding@example.test")
	return root
}

func git(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeFile(t *testing.T, root, path, content string) {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
