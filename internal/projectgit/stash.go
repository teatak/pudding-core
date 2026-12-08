package projectgit

import (
	"context"
	"os"
	"regexp"
	"strings"
)

var stashRefPattern = regexp.MustCompile(`^stash@\{[0-9]+\}$`)

type StashEntry struct {
	Ref       string `json:"ref"`
	Message   string `json:"message"`
	CreatedAt string `json:"createdAt"`
}

func ListStashes(ctx context.Context, repo Repository) ([]StashEntry, error) {
	commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	result := run(commandCtx, repo.Root, metadataLimitBytes,
		"stash", "list", "--no-color", "--format=%gd%x1f%gs%x1f%aI%x1e",
	)
	if result.err != nil {
		return nil, commandError(commandCtx, CodeStashFailed, result)
	}
	records := strings.Split(result.stdout, "\x1e")
	entries := make([]StashEntry, 0, len(records))
	for _, record := range records {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		fields := strings.SplitN(record, "\x1f", 3)
		if len(fields) != 3 {
			continue
		}
		entries = append(entries, StashEntry{
			Ref:       fields[0],
			Message:   fields[1],
			CreatedAt: fields[2],
		})
	}
	return entries, nil
}

func CreateStash(ctx context.Context, repo Repository, message string, includeUntracked bool) (Status, error) {
	message = strings.TrimSpace(message)
	if len(message) > commitMaxMessageBytes || strings.ContainsRune(message, '\x00') {
		return Status{}, newError(CodeInvalidRequest, "Stash message is invalid", nil)
	}
	var status Status
	err := withRepositoryLock(repo.Root, func() error {
		before, err := ReadStatus(ctx, repo)
		if err != nil {
			return err
		}
		if before.Conflicted > 0 || before.Merging {
			return newError(CodeConflicts, "Finish or abort the current merge before stashing changes", nil)
		}
		if len(before.Files) == 0 {
			return newError(CodeStashFailed, "No local changes to stash", nil)
		}
		commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		args := []string{
			"-c", "core.hooksPath=" + os.DevNull,
			"-c", "gc.auto=0",
			"stash", "push",
		}
		if includeUntracked {
			args = append(args, "--include-untracked")
		}
		if message != "" {
			args = append(args, "-m", message)
		}
		result := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes, args...)
		if result.err != nil {
			return commandError(commandCtx, CodeStashFailed, result)
		}
		status, err = ReadStatus(ctx, repo)
		return err
	})
	return status, err
}

func ApplyStash(ctx context.Context, repo Repository, ref string, pop bool) (Status, error) {
	ref = strings.TrimSpace(ref)
	if !stashRefPattern.MatchString(ref) {
		return Status{}, newError(CodeInvalidRequest, "Stash reference is invalid", nil)
	}
	var status Status
	err := withRepositoryLock(repo.Root, func() error {
		before, err := ReadStatus(ctx, repo)
		if err != nil {
			return err
		}
		if before.Conflicted > 0 {
			return newError(CodeConflicts, "Resolve Git conflicts before applying a stash", nil)
		}
		commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		subcmd := "apply"
		if pop {
			subcmd = "pop"
		}
		result := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes,
			"-c", "core.hooksPath="+os.DevNull,
			"-c", "gc.auto=0",
			"stash", subcmd, ref,
		)
		after, readErr := ReadStatus(ctx, repo)
		if result.err != nil {
			if readErr == nil && after.Conflicted > 0 {
				status = after
				return nil
			}
			return commandError(commandCtx, CodeStashFailed, result)
		}
		if readErr != nil {
			return readErr
		}
		status = after
		return nil
	})
	return status, err
}

func DropStash(ctx context.Context, repo Repository, ref string) (Status, error) {
	ref = strings.TrimSpace(ref)
	if !stashRefPattern.MatchString(ref) {
		return Status{}, newError(CodeInvalidRequest, "Stash reference is invalid", nil)
	}
	var status Status
	err := withRepositoryLock(repo.Root, func() error {
		commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		result := run(commandCtx, repo.Root, metadataLimitBytes,
			"-c", "core.hooksPath="+os.DevNull,
			"-c", "gc.auto=0",
			"stash", "drop", ref,
		)
		if result.err != nil {
			return commandError(commandCtx, CodeStashFailed, result)
		}
		var err error
		status, err = ReadStatus(ctx, repo)
		return err
	})
	return status, err
}
