package projectgit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func ReadStatus(ctx context.Context, repo Repository) (Status, error) {
	commandCtx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	result := runWithoutExternalFilters(commandCtx, repo.Root, metadataLimitBytes,
		"status", "--porcelain=v2", "--branch", "--ahead-behind", "-z", "--untracked-files=all")
	if result.err != nil {
		return Status{}, commandError(commandCtx, CodeStatusFailed, result)
	}
	if result.truncated {
		return Status{}, newError(CodeOutputTooLarge, "Git status output exceeded the safety limit", nil)
	}
	status, err := ParseStatus(result.stdout)
	if err != nil {
		return Status{}, newError(CodeParseFailed, err.Error(), err)
	}
	hash := sha256.New()
	hash.Write([]byte(result.stdout))
	for _, file := range status.Files {
		if file.WorktreeStatus == "." || file.WorktreeStatus == "D" {
			continue
		}
		name := filepath.Join(repo.Root, filepath.FromSlash(file.Path))
		info, err := os.Lstat(name)
		if err != nil {
			return Status{}, newError(CodeStatusFailed, "Unable to inspect changed file", err)
		}
		fmt.Fprintf(hash, "\x00%s\x00%s\x00%d\x00", file.Path, info.Mode(), info.Size())
		switch {
		case info.Mode().IsRegular():
			f, err := os.Open(name)
			if err != nil {
				return Status{}, newError(CodeStatusFailed, "Unable to read changed file", err)
			}
			_, err = io.Copy(hash, f)
			f.Close()
			if err != nil {
				return Status{}, newError(CodeStatusFailed, "Unable to hash changed file", err)
			}
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(name)
			if err != nil {
				return Status{}, newError(CodeStatusFailed, "Unable to read changed link", err)
			}
			hash.Write([]byte(target))
		case info.IsDir():
			head := run(commandCtx, name, metadataLimitBytes, "rev-parse", "--verify", "--quiet", "HEAD")
			if head.err != nil && exitCode(head.err) != 1 {
				return Status{}, commandError(commandCtx, CodeStatusFailed, head)
			}
			hash.Write([]byte(head.stdout))
		}
	}
	if mergeHead := gitPath(commandCtx, repo.Root, "MERGE_HEAD"); mergeHead != "" {
		if _, err := os.Stat(mergeHead); err == nil {
			status.Merging = true
			if mergeMsgPath := gitPath(commandCtx, repo.Root, "MERGE_MSG"); mergeMsgPath != "" {
				if data, err := os.ReadFile(mergeMsgPath); err == nil {
					msg := strings.TrimSpace(string(data))
					if len(msg) > commitMaxMessageBytes {
						msg = msg[:commitMaxMessageBytes]
					}
					status.MergeMessage = msg
				}
			}
		}
	}
	if status.Merging {
		hash.Write([]byte("\x00merging=1"))
	}
	status.Revision = hex.EncodeToString(hash.Sum(nil))
	return status, nil
}

func gitPath(ctx context.Context, root, rel string) string {
	res := run(ctx, root, metadataLimitBytes, "rev-parse", "--git-path", rel)
	if res.err != nil {
		return ""
	}
	p := strings.TrimSpace(res.stdout)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	return p
}

func ParseStatus(raw string) (Status, error) {
	var snapshot Status
	var hasUpstreamCounts bool
	records := strings.Split(raw, "\x00")
	for i := 0; i < len(records); i++ {
		record := records[i]
		if record == "" {
			continue
		}
		switch {
		case strings.HasPrefix(record, "# branch.oid "):
			oid := strings.TrimPrefix(record, "# branch.oid ")
			if oid != "(initial)" {
				snapshot.Head = oid
			}
		case strings.HasPrefix(record, "# branch.head "):
			head := strings.TrimPrefix(record, "# branch.head ")
			if head == "(detached)" {
				snapshot.Detached = true
			} else {
				snapshot.Branch = head
			}
		case strings.HasPrefix(record, "# branch.upstream "):
			snapshot.Upstream = strings.TrimPrefix(record, "# branch.upstream ")
		case strings.HasPrefix(record, "# branch.ab "):
			if _, err := fmt.Sscanf(strings.TrimPrefix(record, "# branch.ab "), "+%d -%d", &snapshot.Ahead, &snapshot.Behind); err != nil {
				return snapshot, fmt.Errorf("parse branch divergence: %w", err)
			}
			hasUpstreamCounts = true
		case strings.HasPrefix(record, "1 "):
			fields := strings.SplitN(record, " ", 9)
			if len(fields) != 9 || len(fields[1]) != 2 {
				return snapshot, errors.New("malformed ordinary Git status entry")
			}
			snapshot.Files = append(snapshot.Files, newStatusFile(fields[8], "", fields[1], false))
		case strings.HasPrefix(record, "2 "):
			fields := strings.SplitN(record, " ", 10)
			if len(fields) != 10 || len(fields[1]) != 2 || i+1 >= len(records) {
				return snapshot, errors.New("malformed renamed Git status entry")
			}
			i++
			snapshot.Files = append(snapshot.Files, newStatusFile(fields[9], records[i], fields[1], false))
		case strings.HasPrefix(record, "u "):
			fields := strings.SplitN(record, " ", 11)
			if len(fields) != 11 || len(fields[1]) != 2 {
				return snapshot, errors.New("malformed conflicted Git status entry")
			}
			snapshot.Files = append(snapshot.Files, newStatusFile(fields[10], "", fields[1], true))
		case strings.HasPrefix(record, "? "):
			snapshot.Files = append(snapshot.Files, newStatusFile(strings.TrimPrefix(record, "? "), "", "??", false))
		case strings.HasPrefix(record, "! "):
			continue
		default:
			return snapshot, errors.New("unknown Git status entry")
		}
	}
	// Git keeps branch.upstream after its remote-tracking ref is pruned, but
	// omits branch.ab because there is no upstream commit to compare against.
	snapshot.UpstreamMissing = snapshot.Head != "" && snapshot.Upstream != "" && !hasUpstreamCounts
	for _, file := range snapshot.Files {
		switch file.Kind {
		case "untracked":
			snapshot.Untracked++
		case "conflicted":
			snapshot.Conflicted++
		default:
			if file.IndexStatus != "." {
				snapshot.Staged++
			}
			if file.WorktreeStatus != "." {
				snapshot.Unstaged++
			}
		}
	}
	return snapshot, nil
}

func newStatusFile(path, originalPath, status string, conflicted bool) StatusFile {
	indexStatus := status[:1]
	worktreeStatus := status[1:]
	return StatusFile{
		Path:           strings.ToValidUTF8(path, "�"),
		OriginalPath:   strings.ToValidUTF8(originalPath, "�"),
		Kind:           statusKind(indexStatus, worktreeStatus, conflicted),
		IndexStatus:    indexStatus,
		WorktreeStatus: worktreeStatus,
	}
}

func statusKind(indexStatus, worktreeStatus string, conflicted bool) string {
	if conflicted || strings.Contains(indexStatus+worktreeStatus, "U") {
		return "conflicted"
	}
	if indexStatus == "?" {
		return "untracked"
	}
	for _, candidate := range []struct {
		code string
		kind string
	}{{"R", "renamed"}, {"C", "copied"}, {"D", "deleted"}, {"A", "added"}, {"T", "type_changed"}, {"M", "modified"}} {
		if indexStatus == candidate.code || worktreeStatus == candidate.code {
			return candidate.kind
		}
	}
	return "changed"
}
