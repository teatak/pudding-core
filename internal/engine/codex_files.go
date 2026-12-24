package engine

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/sessionworkspace"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/turnfiles"
)

// A fileChange names the exact files the editor is touching. Never expand
// that scope from a diff header, the agent's cwd or a proposed grant.
func (t *codexToolTurn) trackFiles(ctx context.Context, item codexruntime.Item, completed bool) {
	id := "codex:" + item.ID
	if _, started := t.calls[item.ID]; !started {
		paths := codexFileChangePaths(item.Changes, true)
		if len(paths) == 0 {
			return
		}
		for i, path := range paths {
			if !filepath.IsAbs(path) {
				paths[i] = filepath.Join(t.cwd, path)
			}
		}
		workspace, err := t.engine.SessionWorkspace(ctx, t.sessionID, t.turnID, sessionworkspace.ScratchExisting)
		if err == nil {
			err = t.engine.turnFiles.BeginCallWithOrigin(t.turnID, id, workspace.RootDirs, nil, store.FileChangeOriginStructured, paths...)
		}
		if err != nil {
			slog.WarnContext(ctx, "engine: capture Codex file baseline failed", "turnID", t.turnID, "callID", id, "err", err)
			return
		}
	}
	if completed && item.Status == "completed" {
		// The matching turn/diff/updated follows item/completed. If omitted,
		// finish from disk before the next tool or at the end of this turn.
		t.pendingFileEdit = id
	}
}

func (t *codexToolTurn) finishFileEdit(diff string) {
	id := t.pendingFileEdit
	if id == "" {
		return
	}
	t.pendingFileEdit = ""
	if err := t.engine.turnFiles.EndFileEdit(t.turnID, id, codexTextPatches(t.cwd, diff)); err != nil {
		slog.Warn("engine: capture Codex file result failed", "turnID", t.turnID, "callID", id, "err", err)
	}
}

// The CLI can finish writing before item/started reaches us. Its cumulative
// diff includes both Git blob IDs, even outside repositories. Use them to
// verify both endpoints before supplying a missing baseline for this edit.
func codexTextPatches(cwd, diff string) []turnfiles.TextPatch {
	if diff == "" {
		return nil
	}
	if dir, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = dir
	}
	path := func(header, prefix string) string {
		if header == "/dev/null" {
			return ""
		}
		name := filepath.FromSlash(strings.TrimPrefix(header, prefix))
		if filepath.IsAbs(name) {
			return filepath.Clean(name)
		}
		return filepath.Join(cwd, name)
	}
	var result []turnfiles.TextPatch
	for _, block := range strings.Split("\n"+diff, "\ndiff --git ")[1:] {
		_, body, ok := strings.Cut(block, "\nindex ")
		if !ok {
			continue
		}
		hashes, body, ok := strings.Cut(body, "\n--- ")
		if !ok {
			continue
		}
		hashes, _, _ = strings.Cut(hashes, " ")
		oldHash, newHash, ok := strings.Cut(hashes, "..")
		if !ok || len(oldHash) != 40 || len(newHash) != 40 {
			continue
		}
		from, body, ok := strings.Cut(body, "\n+++ ")
		if !ok {
			continue
		}
		to, hunks, ok := strings.Cut(body, "\n")
		if !ok {
			continue
		}
		patch := turnfiles.TextPatch{OldPath: path(from, "a/"), NewPath: path(to, "b/")}
		if patch.NewPath == "" {
			switch {
			case strings.Contains(block, "\ndeleted file mode 100644\n"):
				patch.DeletedMode = 0644
			case strings.Contains(block, "\ndeleted file mode 100755\n"):
				patch.DeletedMode = 0755
			default:
				continue
			}
		}
		patch.Reverse = func(current string) (string, bool) {
			if !matchesCodexBlob(to, current, newHash) {
				return "", false
			}
			original, err := tool.ReverseUnifiedHunks(current, hunks)
			return original, err == nil && matchesCodexBlob(from, original, oldHash)
		}
		result = append(result, patch)
	}
	return result
}

func matchesCodexBlob(path, text, hash string) bool {
	if path == "/dev/null" {
		return text == "" && hash == plumbing.ZeroHash.String()
	}
	return plumbing.ComputeHash(plumbing.BlobObject, []byte(text)).String() == hash
}
