package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/sessionworkspace"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/turnfiles"
)

// ACP may deliver the diff before a status-only completion. Keep it local to
// this prompt, separate from permission requests and the original tool result.
type acpFileCall struct {
	before turnfiles.TextBaselines
	diffs  []turnfiles.TextEdit
}

func acpEditPath(cwd, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(cwd, path)
}

func acpFileDiffs(cwd string, content json.RawMessage) []turnfiles.TextEdit {
	var blocks []struct {
		Type, Path       string
		OldText, NewText *string
	}
	if len(content) == 0 || json.Unmarshal(content, &blocks) != nil {
		return nil
	}
	var diffs []turnfiles.TextEdit
	for _, block := range blocks {
		if block.Type == "diff" && block.Path != "" && block.NewText != nil {
			diffs = append(diffs, turnfiles.TextEdit{Path: acpEditPath(cwd, block.Path), OldText: block.OldText, NewText: *block.NewText})
		}
	}
	return diffs
}

// Inputs only identify candidates for a pre-write snapshot. Only completed
// diff blocks can add files to the card.
func acpEditTargets(cwd string, args json.RawMessage, diffs []turnfiles.TextEdit) []string {
	var paths []string
	for _, diff := range diffs {
		paths = append(paths, diff.Path)
	}
	var input struct {
		Path, FilePath string
		SnakePath      string `json:"file_path"`
	}
	if len(paths) == 0 && json.Unmarshal(args, &input) == nil {
		if path := cmp.Or(input.Path, input.FilePath, input.SnakePath); path != "" {
			paths = append(paths, acpEditPath(cwd, path))
		}
	}
	return paths
}

func (e *Engine) trackACPFiles(ctx context.Context, turn *LocalHostTurn, cwd string, pending map[string]*acpFileCall, call tool.Call, update acp.Update) {
	if update.Status == "failed" || (call.ToolKind != "edit" && call.ToolKind != "" && call.ToolKind != "other") {
		delete(pending, call.CallID)
		return
	}
	entry := pending[call.CallID]
	diffs := acpFileDiffs(cwd, update.Content)
	if entry == nil {
		if len(diffs) == 0 && call.ToolKind != "edit" {
			return
		}
		entry = &acpFileCall{}
	}
	if len(diffs) > 0 {
		entry.diffs = diffs
	}
	var paths []string
	if update.Status == "completed" {
		delete(pending, call.CallID)
		if len(entry.diffs) == 0 {
			return
		}
	} else {
		pending[call.CallID] = entry
		paths = acpEditTargets(cwd, call.Args, diffs)
		if len(paths) == 0 {
			return
		}
	}

	session, err := e.store.GetSession(ctx, turn.SessionID)
	if err != nil {
		slog.WarnContext(ctx, "engine: read ACP edit mode failed", "turnID", turn.TurnID, "err", err)
		return
	}
	if e.LocalHostMode(turn, session.ActiveMode) != store.ModeCode {
		return
	}
	workspace, err := e.SessionWorkspace(ctx, turn.SessionID, turn.TurnID, sessionworkspace.ScratchExisting)
	if err != nil {
		slog.WarnContext(ctx, "engine: resolve ACP file change scope failed", "turnID", turn.TurnID, "callID", call.CallID, "err", err)
		return
	}
	if update.Status == "completed" {
		e.turnFiles.RecordTextEdits(turn.TurnID, workspace.RootDirs, entry.before, entry.diffs)
	} else {
		entry.before.Capture(workspace.RootDirs, paths)
	}
}
