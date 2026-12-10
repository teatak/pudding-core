package projectgit

import (
	"context"
	"os"
	"strings"
)

// Merge merges the selected branch into the current branch.
// When Git stops with merge conflicts, Merge returns the updated status
// (Merging=true, Conflicted>0) with a nil error so the UI can enter conflict resolution.
func Merge(ctx context.Context, repo Repository, branchName string) (Status, error) {
	branchName = strings.TrimSpace(branchName)
	branches, err := ListBranches(ctx, repo)
	if err != nil {
		return Status{}, err
	}
	var selected *Branch
	for i := range branches {
		if branches[i].Name == branchName {
			selected = &branches[i]
			break
		}
	}
	if selected == nil {
		return Status{}, newError(CodeInvalidBranch, "Git branch is unavailable", nil)
	}
	if selected.Current {
		return ReadStatus(ctx, repo)
	}

	var status Status
	err = withRepositoryLock(repo.Root, func() error {
		before, err := ReadStatus(ctx, repo)
		if err != nil {
			return err
		}
		if before.Merging || before.Conflicted > 0 {
			return newError(CodeConflicts, "Finish or abort the current merge before merging another branch", nil)
		}
		if len(before.Files) > 0 {
			return newError(CodeMergeFailed, "Commit or discard local changes before merging", nil)
		}
		commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		result := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes,
			"-c", "core.hooksPath="+os.DevNull,
			"-c", "commit.gpgSign=false",
			"-c", "gc.auto=0",
			"merge", "--no-edit", "--no-verify", "--", selected.Name,
		)
		after, readErr := ReadStatus(ctx, repo)
		if result.err != nil {
			if readErr == nil && (after.Merging || after.Conflicted > 0) {
				status = after
				return nil
			}
			return commandError(commandCtx, CodeMergeFailed, result)
		}
		if readErr != nil {
			return readErr
		}
		status = after
		return nil
	})
	return status, err
}

// AbortMerge aborts an in-progress merge and restores the pre-merge worktree.
func AbortMerge(ctx context.Context, repo Repository) (Status, error) {
	var status Status
	err := withRepositoryLock(repo.Root, func() error {
		commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		result := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes,
			"-c", "core.hooksPath="+os.DevNull,
			"-c", "gc.auto=0",
			"merge", "--abort",
		)
		if result.err != nil {
			return commandError(commandCtx, CodeMergeAbortFailed, result)
		}
		var err error
		status, err = ReadStatus(ctx, repo)
		return err
	})
	return status, err
}

// ResolveConflicts resolves conflicted paths using either "ours" or "theirs" and stages them.
func ResolveConflicts(ctx context.Context, repo Repository, rawPaths []string, strategy string) (Status, error) {
	if strategy != "ours" && strategy != "theirs" {
		return Status{}, newError(CodeInvalidRequest, "Conflict strategy must be ours or theirs", nil)
	}
	paths, err := NormalizeDiffPaths(rawPaths)
	if err != nil {
		return Status{}, err
	}
	if len(paths) == 0 {
		return Status{}, newError(CodeInvalidPath, "At least one conflicted path is required", nil)
	}

	var status Status
	err = withRepositoryLock(repo.Root, func() error {
		before, err := ReadStatus(ctx, repo)
		if err != nil {
			return err
		}
		conflicted := make(map[string]StatusFile, before.Conflicted)
		for _, file := range before.Files {
			if file.Kind == "conflicted" {
				conflicted[file.Path] = file
			}
		}
		var keepPaths, removePaths []string
		for _, path := range paths {
			file, ok := conflicted[path]
			if !ok {
				return newError(CodeConflictResolveFailed, "File is not conflicted: "+path, nil)
			}
			// An unmerged path can lack the selected side when it was deleted
			// on that side or only added on the other side.
			conflict := file.IndexStatus + file.WorktreeStatus
			switch {
			case conflict == "DD",
				strategy == "ours" && (conflict == "DU" || conflict == "UA"),
				strategy == "theirs" && (conflict == "UD" || conflict == "AU"):
				removePaths = append(removePaths, path)
			default:
				keepPaths = append(keepPaths, path)
			}
		}
		commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		if len(keepPaths) > 0 {
			checkoutArgs := append([]string{"--literal-pathspecs", "checkout", "--" + strategy, "--"}, keepPaths...)
			result := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes, checkoutArgs...)
			if result.err != nil {
				return commandError(commandCtx, CodeConflictResolveFailed, result)
			}
			addArgs := append([]string{"--literal-pathspecs", "add", "--"}, keepPaths...)
			result = runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes, addArgs...)
			if result.err != nil {
				return commandError(commandCtx, CodeConflictResolveFailed, result)
			}
		}
		if len(removePaths) > 0 {
			rmArgs := append([]string{"--literal-pathspecs", "rm", "--"}, removePaths...)
			result := run(commandCtx, repo.Root, metadataLimitBytes, rmArgs...)
			if result.err != nil {
				return commandError(commandCtx, CodeConflictResolveFailed, result)
			}
		}
		status, err = ReadStatus(ctx, repo)
		return err
	})
	return status, err
}
