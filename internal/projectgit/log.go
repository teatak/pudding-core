package projectgit

import (
	"context"
	"regexp"
	"strconv"
	"strings"
)

var commitHashPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

type CommitLogEntry struct {
	Hash       string `json:"hash"`
	ShortHash  string `json:"shortHash"`
	Subject    string `json:"subject"`
	Author     string `json:"author"`
	AuthoredAt string `json:"authoredAt"`
	Unpushed   bool   `json:"unpushed"`
}

type CommitDiffFile struct {
	Path         string `json:"path"`
	OriginalPath string `json:"originalPath,omitempty"`
	Kind         string `json:"kind"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Binary       bool   `json:"binary,omitempty"`
}

type CommitDiff struct {
	Hash       string           `json:"hash"`
	ShortHash  string           `json:"shortHash"`
	Subject    string           `json:"subject"`
	Author     string           `json:"author"`
	AuthoredAt string           `json:"authoredAt"`
	Files      []CommitDiffFile `json:"files"`
	Additions  int              `json:"additions"`
	Deletions  int              `json:"deletions"`
	Patch      string           `json:"patch"`
	Truncated  bool             `json:"truncated"`
}

func ReadLog(ctx context.Context, repo Repository, limit int) ([]CommitLogEntry, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	head := run(commandCtx, repo.Root, metadataLimitBytes, "rev-parse", "--verify", "HEAD")
	if head.err != nil {
		return []CommitLogEntry{}, nil
	}

	unpushedCount := -1
	upstream := run(commandCtx, repo.Root, metadataLimitBytes, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	if upstream.err == nil && strings.TrimSpace(upstream.stdout) != "" {
		ahead := run(commandCtx, repo.Root, metadataLimitBytes, "rev-list", "--count", "@{u}..HEAD")
		if ahead.err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(ahead.stdout)); err == nil && n >= 0 {
				unpushedCount = n
			}
		}
	}

	result := run(commandCtx, repo.Root, metadataLimitBytes,
		"log", "-n", strconv.Itoa(limit), "--no-color", "--format=%H%x1f%h%x1f%s%x1f%an%x1f%aI%x1e",
	)
	if result.err != nil {
		return nil, commandError(commandCtx, CodeStatusFailed, result)
	}

	records := strings.Split(result.stdout, "\x1e")
	entries := make([]CommitLogEntry, 0, len(records))
	for _, record := range records {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		fields := strings.SplitN(record, "\x1f", 5)
		if len(fields) != 5 {
			continue
		}
		idx := len(entries)
		unpushed := unpushedCount == -1 || idx < unpushedCount
		entries = append(entries, CommitLogEntry{
			Hash:       fields[0],
			ShortHash:  fields[1],
			Subject:    fields[2],
			Author:     fields[3],
			AuthoredAt: fields[4],
			Unpushed:   unpushed,
		})
	}
	return entries, nil
}

func ReadCommitDiff(ctx context.Context, repo Repository, hash string, patchLimit int) (CommitDiff, error) {
	hash = strings.TrimSpace(hash)
	if !commitHashPattern.MatchString(hash) {
		return CommitDiff{}, newError(CodeInvalidRequest, "Commit hash is invalid", nil)
	}
	commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	meta := run(commandCtx, repo.Root, metadataLimitBytes,
		"show", "-s", "--no-color", "--format=%H%x1f%h%x1f%s%x1f%an%x1f%aI", hash,
	)
	if meta.err != nil {
		return CommitDiff{}, commandError(commandCtx, CodeDiffFailed, meta)
	}
	fields := strings.SplitN(strings.TrimSpace(meta.stdout), "\x1f", 5)
	if len(fields) != 5 {
		return CommitDiff{}, newError(CodeParseFailed, "Unable to parse commit metadata", nil)
	}

	baseArgs := []string{"--literal-pathspecs", "show", "--no-ext-diff", "--no-textconv", "--no-color", "--find-renames=50%", "--format="}
	numstatArgs := append(append([]string(nil), baseArgs...), "--numstat", "-z", hash)
	stats := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes, numstatArgs...)
	if stats.err != nil {
		return CommitDiff{}, commandError(commandCtx, CodeDiffFailed, stats)
	}
	if stats.truncated {
		return CommitDiff{}, newError(CodeOutputTooLarge, "Git diff statistics exceeded the safety limit", nil)
	}
	files, additions, deletions, err := ParseNumstat(stats.stdout)
	if err != nil {
		return CommitDiff{}, newError(CodeParseFailed, err.Error(), err)
	}

	nameStatusArgs := append(append([]string(nil), baseArgs...), "--name-status", "-z", hash)
	nameStatus := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes, nameStatusArgs...)
	kindsByPath := parseNameStatus(nameStatus.stdout)

	commitFiles := make([]CommitDiffFile, 0, len(files))
	for _, file := range files {
		kind := kindsByPath[file.Path]
		if kind == "" {
			if file.OriginalPath != "" {
				kind = "renamed"
			} else {
				kind = "modified"
			}
		}
		commitFiles = append(commitFiles, CommitDiffFile{
			Path:         file.Path,
			OriginalPath: file.OriginalPath,
			Kind:         kind,
			Additions:    file.Additions,
			Deletions:    file.Deletions,
			Binary:       file.Binary,
		})
	}

	patchArgs := append(append([]string(nil), baseArgs...), "--src-prefix=a/", "--dst-prefix=b/", "--unified=3", hash)
	patch := runWithoutExternalFilters(commandCtx, repo.Root, patchLimit, patchArgs...)
	if patch.err != nil {
		return CommitDiff{}, commandError(commandCtx, CodeDiffFailed, patch)
	}

	return CommitDiff{
		Hash:       fields[0],
		ShortHash:  fields[1],
		Subject:    fields[2],
		Author:     fields[3],
		AuthoredAt: fields[4],
		Files:      commitFiles,
		Additions:  additions,
		Deletions:  deletions,
		Patch:      patch.stdout,
		Truncated:  patch.truncated,
	}, nil
}

func ReadCommitFileDiff(ctx context.Context, repo Repository, hash, rawPath, rawOriginalPath string, contentLimit int) (FileDiff, error) {
	hash = strings.TrimSpace(hash)
	if !commitHashPattern.MatchString(hash) {
		return FileDiff{}, newError(CodeInvalidRequest, "Commit hash is invalid", nil)
	}
	path, err := cleanGitPath(repo.Root, rawPath)
	if err != nil {
		return FileDiff{}, err
	}
	oldPath := path
	originalPath := ""
	if strings.TrimSpace(rawOriginalPath) != "" {
		originalPath, err = cleanGitPath(repo.Root, rawOriginalPath)
		if err != nil {
			return FileDiff{}, err
		}
		oldPath = originalPath
	}

	oldData, err := readGitObject(ctx, repo.Root, hash+"^:"+oldPath, contentLimit, true)
	if err != nil {
		return FileDiff{}, err
	}
	newData, err := readGitObject(ctx, repo.Root, hash+":"+path, contentLimit, true)
	if err != nil {
		return FileDiff{}, err
	}

	diff := FileDiff{
		Path:         path,
		OriginalPath: originalPath,
		TooLarge:     oldData.tooLarge || newData.tooLarge,
		Binary:       oldData.binary || newData.binary,
	}
	if !diff.TooLarge && !diff.Binary {
		diff.OldContent = string(oldData.content)
		diff.NewContent = string(newData.content)
	}
	return diff, nil
}

func parseNameStatus(raw string) map[string]string {
	out := make(map[string]string)
	tokens := strings.Split(raw, "\x00")
	for i := 0; i < len(tokens); i++ {
		code := strings.TrimSpace(tokens[i])
		if code == "" {
			continue
		}
		switch code[0] {
		case 'R', 'C':
			if i+2 < len(tokens) {
				out[tokens[i+2]] = "renamed"
				i += 2
			}
		case 'A':
			if i+1 < len(tokens) {
				out[tokens[i+1]] = "added"
				i++
			}
		case 'D':
			if i+1 < len(tokens) {
				out[tokens[i+1]] = "deleted"
				i++
			}
		default:
			if i+1 < len(tokens) {
				out[tokens[i+1]] = "modified"
				i++
			}
		}
	}
	return out
}
