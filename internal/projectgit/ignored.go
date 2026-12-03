package projectgit

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// IgnoredPaths returns the untracked paths Git excludes. Its inputs are
// normalized, slash-separated file names relative to the captured project root.
// A grant can contain several working trees, each with its own index and rules.
func IgnoredPaths(ctx context.Context, root string, paths []string) ([]string, error) {
	dirs := map[string]string{".": "."}
	groups := make(map[string][]string)
	for _, name := range paths {
		dir := ignoreWorkDir(root, path.Dir(name), dirs)
		if dir != "" {
			groups[dir] = append(groups[dir], strings.TrimPrefix(name, dir+"/"))
		}
	}
	var ignored []string
	var errs []error
	for dir, names := range groups {
		matches, err := ignoredInWorkDir(ctx, filepath.Join(root, filepath.FromSlash(dir)), names)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, name := range matches {
			ignored = append(ignored, path.Join(dir, name))
		}
	}
	return ignored, errors.Join(errs...)
}

func ignoreWorkDir(root, dir string, cache map[string]string) string {
	if owner, ok := cache[dir]; ok {
		return owner
	}
	owner := ignoreWorkDir(root, path.Dir(dir), cache)
	if owner != "" {
		full := filepath.Join(root, filepath.FromSlash(dir))
		if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink != 0 {
			// A captured directory may have been replaced by a link.
			owner = ""
		} else if _, err := os.Lstat(filepath.Join(full, ".git")); err == nil {
			owner = dir
		}
	}
	cache[dir] = owner
	return owner
}

func ignoredInWorkDir(ctx context.Context, dir string, names []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	var input strings.Builder
	var hasGlob bool
	for _, name := range names {
		// ./ protects a leading colon from Git's pathspec magic. NUL keeps
		// spaces, quotes and line breaks part of the file name.
		input.WriteString("./")
		input.WriteString(name)
		input.WriteByte(0)
		hasGlob = hasGlob || strings.ContainsAny(name, "*?[\\")
	}
	args := []string{"check-ignore", "--stdin", "-z"}
	if hasGlob {
		// check-ignore's index match treats a literal bracket or star as a
		// wildcard. Query the index by exact name below for this batch.
		args = append(args, "--no-index")
	}
	result := runWithInput(ctx, dir, input.Len(), strings.NewReader(input.String()), args...)
	if result.err != nil {
		if exitCode(result.err) == 1 {
			return nil, nil // No matches.
		}
		err := DiscoveryError(ctx, result.err, result.stderr)
		if code := ErrorCode(err); code == CodeNotRepository || code == CodeGitUnavailable {
			return nil, nil // File tracking also works outside Git.
		}
		return nil, err
	}
	if result.truncated {
		return nil, newError(CodeOutputTooLarge, "Git ignore output exceeded the supplied path list", nil)
	}
	var indexed map[string]bool
	if hasGlob {
		tracked := run(ctx, dir, metadataLimitBytes, "ls-files", "--cached", "--ignored", "--exclude-standard", "-z", "--", ".")
		if tracked.err != nil {
			return nil, commandError(ctx, CodeStatusFailed, tracked)
		}
		if tracked.truncated {
			return nil, newError(CodeOutputTooLarge, "Git ignored index entries exceeded the safety limit", nil)
		}
		indexed = make(map[string]bool)
		for name := range strings.SplitSeq(tracked.stdout, "\x00") {
			indexed[name] = true
		}
	}
	var out []string
	for entry := range strings.SplitSeq(result.stdout, "\x00") {
		name := strings.TrimPrefix(entry, "./")
		if name != "" && !indexed[name] {
			out = append(out, name)
		}
	}
	return out, nil
}
