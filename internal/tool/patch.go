package tool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	formatdiff "github.com/go-git/go-git/v5/plumbing/format/diff"
	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/teatak/pudding-core/internal/widget"
)

const (
	patchMaxFiles         = 16
	patchMaxHunksPerFile  = 64
	patchMaxFileBytes     = 512 << 10
	patchMaxTotalBytes    = 2 << 20
	patchMaxDiffBytes     = 256 << 10
	patchPreparedTTL      = 2 * time.Hour
	patchMaxPreparedItems = 128
)

type wireFilePatchArgs struct {
	Scope             *string            `json:"scope,omitempty"`
	ItemID            string             `json:"widget_id,omitempty"`
	ExpectedDraftHash string             `json:"expectedDraftHash,omitempty"`
	Files             []wirePatchFileArg `json:"files,omitempty"`
	Diff              *string            `json:"diff,omitempty"`
	Relocate          *bool              `json:"relocate,omitempty"`
	Path              *string            `json:"path,omitempty"`
	OldText           *string            `json:"old_text,omitempty"`
	NewText           *string            `json:"new_text,omitempty"`
	Hunks             []patchHunkArg     `json:"hunks,omitempty"`
	StartLine         *int               `json:"start_line,omitempty"`
}

type wirePatchFileArg struct {
	Path         string         `json:"path"`
	Action       string         `json:"action"`
	Content      *string        `json:"content,omitempty"`
	ExpectedHash string         `json:"expected_hash,omitempty"`
	Hunks        []patchHunkArg `json:"hunks,omitempty"`
	OldText      *string        `json:"old_text,omitempty"`
	NewText      *string        `json:"new_text,omitempty"`
	StartLine    *int           `json:"start_line,omitempty"`
	Relocate     *bool          `json:"relocate,omitempty"`
}

type filePatchArgs struct {
	Scope             string         `json:"scope"`
	ItemID            string         `json:"widget_id,omitempty"`
	ExpectedDraftHash string         `json:"expectedDraftHash,omitempty"`
	Files             []patchFileArg `json:"files"`
	Diff              *string        `json:"diff,omitempty"`
	Relocate          *bool          `json:"relocate,omitempty"`
	scopeOmitted      bool
}

type patchFileArg struct {
	Path          string         `json:"path"`
	Action        string         `json:"action"`
	Content       *string        `json:"content,omitempty"`
	ExpectedHash  string         `json:"expected_hash,omitempty"`
	Hunks         []patchHunkArg `json:"hunks,omitempty"`
	deleteContent *string        // Unified deletions must match the entire source.
}

type patchHunkArg struct {
	StartLine  *int      `json:"start_line,omitempty"`
	Relocate   *bool     `json:"relocate,omitempty"`
	OldLines   *[]string `json:"old_lines,omitempty"`
	NewLines   *[]string `json:"new_lines,omitempty"`
	OldText    *string   `json:"old_text,omitempty"`
	NewText    *string   `json:"new_text,omitempty"`
	oldEndings []string  // Non-nil only for unified diff; JSON hunks preserve existing endings.
	newEndings []string
	location   *contextPatchLocation // Only set by the context diff parser.
}

func (h patchHunkArg) requestedStartLine() int {
	if h.StartLine == nil {
		return 0
	}
	return *h.StartLine
}

func (h patchHunkArg) allowsRelocation() bool {
	return h.Relocate == nil || *h.Relocate
}

type preparedPatch struct {
	Scope             string
	ItemID            string
	ExpectedDraftHash string
	SessionID         string
	CallID            string
	ArgsHash          string
	ProjectRoot       string
	Files             []preparedPatchFile
	Diff              string
	Additions         int
	Deletions         int
	CreatedAt         time.Time
	ExpiresAt         time.Time
}

type preparedPatchFile struct {
	Path        string
	Target      string
	Operation   string
	Existed     bool
	Delete      bool
	OldText     string
	NewText     string
	OldHash     string
	Mode        os.FileMode
	Additions   int
	Deletions   int
	LineRanges  []patchLineRange
	Relocations []patchHunkRelocation
}

type patchFileView struct {
	Path        string                `json:"path"`
	Operation   string                `json:"operation"`
	Additions   int                   `json:"additions"`
	Deletions   int                   `json:"deletions"`
	LineRanges  []patchLineRange      `json:"lineRanges"`
	Relocations []patchHunkRelocation `json:"relocations,omitempty"`
}

// Moved hunks and hunks located without a line hint are reported. Coordinates
// refer to the pre-patch file; an omitted requestedStartLine means no hint was
// supplied. Hunk is one-based in the caller's original hunk array.
type patchHunkRelocation struct {
	Hunk               int `json:"hunk"`
	RequestedStartLine int `json:"requestedStartLine,omitempty"`
	StartLine          int `json:"startLine"`
}

// Coordinates refer to the resulting file. A zero-length range marks the
// post-patch deletion boundary, including one past EOF; deleted files have none.
type patchLineRange struct {
	StartLine int `json:"startLine"`
	LineCount int `json:"lineCount"`
}

type patchError struct {
	reason           string
	detail           string
	currentDraftHash string
	recovery         *patchHunkRecovery
	path             error
}

type patchLimitError struct {
	reason string
	detail string
	metric string
	unit   string
	actual int64
	limit  int64
}

func (e *patchError) Error() string {
	return e.detail
}

func (e *patchLimitError) Error() string {
	return e.detail
}

func newPatchError(reason, detail string) error {
	return &patchError{reason: reason, detail: detail}
}

func newPatchLimitError(reason, detail, metric, unit string, actual, limit int64) *patchLimitError {
	return &patchLimitError{reason: reason, detail: detail, metric: metric, unit: unit, actual: actual, limit: limit}
}

func splitPatchHunkText(text string) []string {
	if text == "" {
		return []string{}
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.TrimSuffix(normalized, "\n")
	return strings.Split(normalized, "\n")
}

func normalizeFilePatchHunks(args *filePatchArgs) *toolArgumentError {
	for fileIndex := range args.Files {
		file := &args.Files[fileIndex]
		for hunkIndex := range file.Hunks {
			hunk := &file.Hunks[hunkIndex]
			hunkField := "files[" + strconv.Itoa(fileIndex) + "].hunks[" + strconv.Itoa(hunkIndex) + "]"
			if hunk.OldText != nil && hunk.OldLines != nil {
				return &toolArgumentError{kind: "conflicting_fields", field: hunkField + ".old_text", detail: "old_text and old_lines are mutually exclusive", hint: "Provide either old_text or old_lines, not both."}
			}
			if hunk.NewText != nil && hunk.NewLines != nil {
				return &toolArgumentError{kind: "conflicting_fields", field: hunkField + ".new_text", detail: "new_text and new_lines are mutually exclusive", hint: "Provide either new_text or new_lines, not both."}
			}
			if hunk.OldText != nil {
				lines := splitPatchHunkText(*hunk.OldText)
				hunk.OldLines = &lines
				hunk.OldText = nil
			}
			if hunk.NewText != nil {
				lines := splitPatchHunkText(*hunk.NewText)
				hunk.NewLines = &lines
				hunk.NewText = nil
			}
		}
	}
	return nil
}

func decodeFilePatchArgs(raw json.RawMessage) (filePatchArgs, *toolArgumentError) {
	var wire wireFilePatchArgs
	if err := decodeToolArgumentObject(raw, &wire); err != nil {
		return filePatchArgs{}, err
	}
	scope := managedScopeProject
	if wire.Scope != nil {
		scope = strings.TrimSpace(*wire.Scope)
	} else if strings.TrimSpace(wire.ItemID) != "" || strings.TrimSpace(wire.ExpectedDraftHash) != "" {
		scope = managedScopeWidget
	}
	args := filePatchArgs{
		Scope:             scope,
		scopeOmitted:      wire.Scope == nil,
		ItemID:            wire.ItemID,
		ExpectedDraftHash: wire.ExpectedDraftHash,
		Diff:              wire.Diff,
		Relocate:          wire.Relocate,
	}
	hasShortcut := wire.Path != nil || wire.OldText != nil || wire.NewText != nil || wire.Hunks != nil || wire.StartLine != nil
	var err *toolArgumentError
	switch {
	case wire.Diff != nil && wire.Files != nil:
		err = &toolArgumentError{kind: "conflicting_fields", field: "diff", detail: "files and diff are mutually exclusive", hint: "Provide either files or diff, not both."}
	case hasShortcut && (wire.Files != nil || wire.Diff != nil):
		err = &toolArgumentError{kind: "conflicting_fields", field: "path", detail: "top-level path/hunks/old_text/new_text cannot be combined with files or diff", hint: "Use either the single-file shortcut (path with old_text/new_text or hunks) or files/diff, not both."}
	case hasShortcut:
		switch {
		case wire.Path == nil || strings.TrimSpace(*wire.Path) == "":
			err = &toolArgumentError{kind: "path_required", field: "path", expected: "non-empty string", detail: "patch file path is required", hint: "Set a project file path and retry."}
		case wire.Hunks != nil && (wire.OldText != nil || wire.NewText != nil):
			err = &toolArgumentError{kind: "conflicting_fields", field: "hunks", detail: "top-level hunks cannot be combined with old_text/new_text", hint: "Provide either hunks or old_text/new_text, not both."}
		case wire.Hunks != nil:
			if wire.StartLine != nil {
				err = &toolArgumentError{kind: "invalid_value", field: "start_line", detail: "top-level start_line applies only to old_text/new_text shortcut", hint: "Set start_line on individual entries inside hunks."}
			} else if wire.Relocate != nil {
				err = &toolArgumentError{kind: "invalid_value", field: "relocate", detail: "top-level relocate applies only to diff or old_text/new_text shortcut", hint: "Set relocate on individual entries inside hunks."}
			} else {
				args.Files = []patchFileArg{{Path: *wire.Path, Action: "edit", Hunks: wire.Hunks}}
				err = normalizeFilePatchHunks(&args)
			}
		case wire.OldText != nil || wire.NewText != nil:
			if wire.OldText == nil {
				err = &toolArgumentError{kind: "hunk_old_lines_required", field: "old_text", expected: "string", detail: "old_text is required", hint: "Provide exact original old_text, or empty text with start_line to insert."}
			} else if wire.NewText == nil {
				err = &toolArgumentError{kind: "hunk_new_lines_required", field: "new_text", expected: "string", detail: "new_text is required", hint: "Provide replacement new_text, or empty text to delete old_text."}
			} else {
				args.Files = []patchFileArg{{Path: *wire.Path, Action: "edit", Hunks: []patchHunkArg{{StartLine: wire.StartLine, Relocate: wire.Relocate, OldText: wire.OldText, NewText: wire.NewText}}}}
				err = normalizeFilePatchHunks(&args)
			}
		default:
			err = &toolArgumentError{kind: "missing_field", field: "old_text", expected: "string", detail: "path shortcut requires old_text/new_text or hunks", hint: "Provide old_text and new_text (or hunks) for the target path."}
		}
	case wire.Diff != nil:
		args.Files, err = parsePatchDiff(*wire.Diff, wire.Relocate == nil || *wire.Relocate)
	case wire.Relocate != nil:
		err = &toolArgumentError{kind: "invalid_value", field: "relocate", detail: "top-level relocate applies only to diff or old_text/new_text shortcut", hint: "For files input, set relocate on individual hunks."}
	case wire.Files == nil:
		err = &toolArgumentError{kind: "missing_field", field: "files", expected: "array", detail: "files, diff, or path shortcut is required", hint: "Use path with old_text/new_text or hunks, files for a batch, or diff for a context patch or unified diff."}
	default:
		args.Files = make([]patchFileArg, 0, len(wire.Files))
		for i, f := range wire.Files {
			prefix := "files[" + strconv.Itoa(i) + "]"
			hasInline := f.OldText != nil || f.NewText != nil || f.StartLine != nil || f.Relocate != nil
			if hasInline {
				switch {
				case f.Hunks != nil:
					err = &toolArgumentError{kind: "conflicting_fields", field: prefix + ".hunks", detail: "old_text/new_text cannot be combined with hunks", hint: "Provide either hunks or old_text/new_text, not both."}
				case f.Content != nil:
					err = &toolArgumentError{kind: "conflicting_fields", field: prefix + ".content", detail: "old_text/new_text cannot be combined with content", hint: "Use old_text/new_text for partial edits or content for create/replace, not both."}
				case strings.TrimSpace(f.Action) != "" && strings.TrimSpace(f.Action) != "edit":
					action := strings.TrimSpace(f.Action)
					err = &toolArgumentError{kind: "invalid_file_operation", field: prefix, detail: "action=" + action + " does not accept old_text/new_text", hint: "Use old_text/new_text only for edit (or omit action).", expected: "action=edit or omitted action"}
				case f.OldText == nil:
					err = &toolArgumentError{kind: "hunk_old_lines_required", field: prefix + ".old_text", expected: "string", detail: "old_text is required", hint: "Provide exact original old_text, or empty text with start_line to insert."}
				case f.NewText == nil:
					err = &toolArgumentError{kind: "hunk_new_lines_required", field: prefix + ".new_text", expected: "string", detail: "new_text is required", hint: "Provide replacement new_text, or empty text to delete old_text."}
				default:
					args.Files = append(args.Files, patchFileArg{
						Path:         f.Path,
						Action:       "edit",
						ExpectedHash: f.ExpectedHash,
						Hunks:        []patchHunkArg{{StartLine: f.StartLine, Relocate: f.Relocate, OldText: f.OldText, NewText: f.NewText}},
					})
				}
				if err != nil {
					break
				}
				continue
			}
			action := f.Action
			if strings.TrimSpace(action) == "" && len(f.Hunks) > 0 && f.Content == nil {
				action = "edit"
			}
			args.Files = append(args.Files, patchFileArg{
				Path:         f.Path,
				Action:       action,
				Content:      f.Content,
				ExpectedHash: f.ExpectedHash,
				Hunks:        f.Hunks,
			})
		}
		if err == nil {
			err = normalizeFilePatchHunks(&args)
		}
	}
	if err != nil {
		err.receivedBytes = len(raw)
	}
	return args, err
}

func validateFilePatchArgs(args filePatchArgs) *toolArgumentError {
	if args.Scope != managedScopeProject && args.Scope != managedScopeWidget && args.Scope != managedScopeTemp {
		return &toolArgumentError{
			kind:     "invalid_scope",
			detail:   "scope must be project, temp or widget",
			hint:     "Set scope to project, temp or widget and retry.",
			field:    "scope",
			expected: "project, temp or widget",
		}
	}
	if args.Scope == managedScopeWidget && (strings.TrimSpace(args.ItemID) == "" || strings.TrimSpace(args.ExpectedDraftHash) == "" || len(args.Files) != 1) {
		return &toolArgumentError{kind: "invalid_widget_patch", detail: "widget patches require widget_id, expectedDraftHash, and exactly one file", field: "files", expected: "one widget source file"}
	}
	if len(args.Files) == 0 {
		return &toolArgumentError{
			kind:     "empty_files",
			detail:   "files must contain at least one entry",
			hint:     "Add at least one file change and retry.",
			field:    "files",
			expected: "non-empty array",
		}
	}
	for index, file := range args.Files {
		fieldPrefix := "files[" + strconv.Itoa(index) + "]"
		if strings.TrimSpace(file.Path) == "" {
			return &toolArgumentError{kind: "path_required", detail: "patch file path is required", hint: "Set a project file path and retry.", field: fieldPrefix + ".path", expected: "non-empty string"}
		}
		action := strings.TrimSpace(file.Action)
		if file.ExpectedHash != "" && (action != "replace" || len(file.ExpectedHash) != 64 || strings.Trim(file.ExpectedHash, "0123456789abcdef") != "") {
			return &toolArgumentError{kind: "invalid_value", field: fieldPrefix + ".expected_hash", detail: "expected_hash is supported only for replace and must be the SHA-256 contentHash from builtin_file_slice with include_hash=true", hint: "Use builtin_file_slice with include_hash=true and pass its contentHash for a whole-file replacement."}
		}
		switch action {
		case "create", "replace":
			if file.Content == nil || len(file.Hunks) > 0 {
				return &toolArgumentError{kind: "invalid_file_operation", detail: "action=" + action + " requires content and does not accept hunks", hint: "Provide content only for this file action.", field: fieldPrefix, expected: "content without hunks"}
			}
		case "edit":
			if file.Content != nil || len(file.Hunks) == 0 {
				return &toolArgumentError{kind: "invalid_file_operation", detail: "action=edit requires hunks and does not accept content", hint: "Provide one or more hunks and omit content.", field: fieldPrefix, expected: "non-empty hunks without content"}
			}
			for hunkIndex, hunk := range file.Hunks {
				hunkField := fieldPrefix + ".hunks[" + strconv.Itoa(hunkIndex) + "]"
				if hunk.StartLine != nil && *hunk.StartLine < 1 {
					return &toolArgumentError{kind: "hunk_line_invalid", detail: "hunk start_line must be at least 1", hint: "Use a one-based line number from the original file.", field: hunkField + ".start_line", expected: "integer >= 1"}
				}
				if hunk.NewLines == nil {
					return &toolArgumentError{kind: "hunk_new_lines_required", detail: "hunk new_lines or new_text is required", hint: "Provide replacement new_text or new_lines, or empty text/array to delete old content.", field: hunkField + ".new_lines", expected: "array"}
				}
				if hunk.OldLines == nil {
					return &toolArgumentError{kind: "hunk_old_lines_required", detail: "hunk old_lines or old_text is required", hint: "Provide exact original old_text or old_lines, or empty text/array to insert new content.", field: hunkField + ".old_lines", expected: "array"}
				}
				if hunk.location == nil && hunk.StartLine == nil && (len(*hunk.OldLines) == 0 || !hunk.allowsRelocation()) {
					return &toolArgumentError{kind: "hunk_line_required", detail: "start_line is required for an insertion without source context or when relocate=false", hint: "Provide a one-based start_line, or supply non-empty old_text/old_lines with relocation enabled.", field: hunkField + ".start_line", expected: "integer >= 1"}
				}
				if len(*hunk.OldLines) == 0 && len(*hunk.NewLines) == 0 {
					return &toolArgumentError{kind: "empty_hunk", detail: "hunk old_text/old_lines and new_text/new_lines cannot both be empty", hint: "Provide old content to remove or new content to insert.", field: hunkField, expected: "a non-empty old_lines or new_lines array"}
				}
				for _, line := range append(append([]string(nil), (*hunk.OldLines)...), (*hunk.NewLines)...) {
					if strings.Contains(line, "\n") || (hunk.newEndings == nil && strings.Contains(line, "\r")) {
						return &toolArgumentError{kind: "hunk_line_contains_newline", detail: "hunk line entries must not contain newline characters", hint: "Use old_text/new_text for multi-line blocks. For line arrays put each line in a separate element and use an empty string for a blank line.", field: hunkField, expected: "line arrays without newline characters"}
					}
					if !isToolText([]byte(line)) {
						return &toolArgumentError{kind: "binary_file", detail: "hunk lines must be UTF-8 text without NUL bytes", hint: "Use text line values only.", field: hunkField, expected: "UTF-8 text lines"}
					}
				}
			}
		case "delete":
			if file.Content != nil || len(file.Hunks) > 0 {
				return &toolArgumentError{kind: "invalid_file_operation", detail: "action=delete does not accept content or hunks", hint: "Remove content and hunks from this file entry.", field: fieldPrefix, expected: "path and action only"}
			}
		default:
			return &toolArgumentError{kind: "invalid_action", detail: "patch action must be create, replace, edit, or delete", hint: "Set a supported action and retry.", field: fieldPrefix + ".action", expected: "create, replace, edit, or delete"}
		}
	}
	return nil
}

func preparePatch(call Call, args filePatchArgs) (*preparedPatch, error) {
	if argumentErr := validateFilePatchArgs(args); argumentErr != nil {
		argumentErr.receivedBytes = len(call.Args)
		return nil, argumentErr
	}
	if strings.TrimSpace(call.SessionID) == "" {
		return nil, newPatchError("session_required", "session id is required for project patches")
	}
	if len(args.Files) > patchMaxFiles {
		return nil, newPatchLimitError("too_many_files", "patches support at most 16 files; split the change into smaller batches", "files", "files", int64(len(args.Files)), patchMaxFiles)
	}

	patch := &preparedPatch{
		Scope:     args.Scope,
		SessionID: call.SessionID,
		CallID:    call.CallID,
		ArgsHash:  patchContentHash(bytes.TrimSpace(call.Args)),
		CreatedAt: time.Now(),
	}
	patch.ExpiresAt = patch.CreatedAt.Add(patchPreparedTTL)
	files, root, err := resolvePatchFiles(call, args)
	if err != nil {
		return nil, err
	}
	patch.ProjectRoot = root
	totalBytes := 0
	var diffs strings.Builder
	for _, requested := range files {
		file, err := preparePatchFile(requested)
		if err != nil {
			return nil, err
		}
		if file.Existed && !file.Delete && file.OldText == file.NewText {
			continue
		}
		totalBytes += len(file.OldText) + len(file.NewText)
		if totalBytes > patchMaxTotalBytes {
			return nil, newPatchLimitError("patch_too_large", "patch source and destination text exceeds 2 MiB", "combined_source_destination_bytes", "bytes", int64(totalBytes), patchMaxTotalBytes)
		}
		fileDiff, additions, deletions, ranges, err := buildUnifiedFileDiff(file)
		if err != nil {
			return nil, newPatchError("diff_failed", err.Error())
		}
		file.Additions = additions
		file.Deletions = deletions
		file.LineRanges = ranges
		diffs.WriteString(fileDiff)
		if diffs.Len() > patchMaxDiffBytes {
			return nil, newPatchLimitError("patch_diff_too_large", "review diff exceeds 256 KiB; split the change into smaller batches", "review_diff_bytes", "bytes", int64(diffs.Len()), patchMaxDiffBytes)
		}
		patch.Files = append(patch.Files, file)
		patch.Additions += additions
		patch.Deletions += deletions
	}
	if len(patch.Files) == 0 {
		return nil, newPatchError("no_changes", "patch does not change any files")
	}
	patch.Diff = diffs.String()
	return patch, nil
}

type resolvedPatchFile struct {
	patchFileArg
	target string
}

// Resolve every path before grouping so aliases share one source snapshot and
// one approval diff. All hunks still refer to the original file.
func resolvePatchFiles(call Call, args filePatchArgs) ([]resolvedPatchFile, string, error) {
	files := make([]resolvedPatchFile, 0, len(args.Files))
	seen := make(map[string]int, len(args.Files))
	var projectRoot string
	for _, requested := range args.Files {
		root, target, rel, err := resolveProjectEntryPath(call.ProjectDirs, requested.Path, false, true)
		if args.Scope == managedScopeTemp && (errors.Is(err, errProjectPathNotAllowed) || reservedTempPath(rel) || validateManagedRelativePath(managedScopeTemp, rel, true) != nil) {
			return nil, "", scratchPatchPathError()
		}
		if err != nil {
			return nil, "", &patchError{reason: patchPathReason(err), detail: err.Error(), path: err}
		}
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, "", newPatchError("project_root_unavailable", err.Error())
		}
		if projectRoot == "" {
			projectRoot = resolvedRoot
		} else if filepath.Clean(projectRoot) != filepath.Clean(resolvedRoot) {
			return nil, "", newPatchError("cross_root_patch", "all patch files must be inside the same authorized project root")
		}
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			target = filepath.Join(resolvedRoot, filepath.FromSlash(rel))
		}
		requested.Path = filepath.ToSlash(rel)
		requested.Action = strings.TrimSpace(requested.Action)
		if i, ok := seen[target]; ok {
			if call.Name != FilePatch || args.Diff != nil || files[i].Action != "edit" || requested.Action != "edit" {
				return nil, "", newPatchError("duplicate_path", "only files[] edit entries can share a path: "+requested.Path)
			}
			files[i].Hunks = append(files[i].Hunks, requested.Hunks...)
			continue
		}
		seen[target] = len(files)
		files = append(files, resolvedPatchFile{patchFileArg: requested, target: target})
	}
	return files, projectRoot, nil
}

func preparePatchFile(requested resolvedPatchFile) (preparedPatchFile, error) {
	if len(requested.Hunks) > patchMaxHunksPerFile {
		return preparedPatchFile{}, newPatchLimitError("too_many_hunks", "patch files support at most 64 hunks: "+requested.Path, "hunks", "hunks", int64(len(requested.Hunks)), patchMaxHunksPerFile)
	}
	target, action := requested.target, requested.Action
	file := preparedPatchFile{Path: requested.Path, Target: target, Delete: action == "delete", Mode: 0o600}
	info, statErr := os.Lstat(target)
	switch {
	case statErr == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return preparedPatchFile{}, newPatchError("symlink_unsupported", "patches do not support symlink files: "+file.Path)
		}
		if !info.Mode().IsRegular() {
			return preparedPatchFile{}, newPatchError("regular_file_required", "patch path must be a regular file: "+file.Path)
		}
		if info.Size() > patchMaxFileBytes {
			return preparedPatchFile{}, newPatchLimitError("file_too_large", "patch files must not exceed 512 KiB: "+file.Path, "source_file_bytes", "bytes", info.Size(), patchMaxFileBytes)
		}
		data, err := os.ReadFile(target)
		if err != nil {
			return preparedPatchFile{}, newPatchError("read_failed", err.Error())
		}
		if !isToolText(data) {
			return preparedPatchFile{}, newPatchError("binary_file", "patches support UTF-8 text files only: "+file.Path)
		}
		file.Existed = true
		file.OldText = string(data)
		file.OldHash = patchContentHash(data)
		file.Mode = info.Mode().Perm()
		if action == "replace" {
			if requested.ExpectedHash == "" {
				return preparedPatchFile{}, newPatchError("file_version_required", "Use builtin_file_slice with include_hash=true and pass its contentHash as expected_hash before replacing: "+file.Path)
			}
			if file.OldHash != requested.ExpectedHash {
				return preparedPatchFile{}, newPatchError("file_conflict", "The file changed since it was read; reread and merge your changes before retrying: "+file.Path)
			}
		}
		if action == "create" {
			return preparedPatchFile{}, newPatchError("file_exists", "cannot create an existing file: "+file.Path)
		}
	case errors.Is(statErr, os.ErrNotExist):
		if action == "replace" && requested.ExpectedHash != "" {
			return preparedPatchFile{}, newPatchError("file_conflict", "The file was removed since it was read: "+file.Path)
		}
		if action == "delete" {
			return preparedPatchFile{}, newPatchError("file_not_found", "cannot delete a missing file: "+file.Path)
		}
		if action != "create" {
			return preparedPatchFile{}, newPatchError("file_not_found", "action="+action+" requires an existing file: "+file.Path)
		}
		file.OldHash = patchContentHash(nil)
	default:
		return preparedPatchFile{}, newPatchError("stat_failed", statErr.Error())
	}
	if action == "delete" {
		if requested.deleteContent != nil && file.OldText != *requested.deleteContent {
			return preparedPatchFile{}, newPatchError("hunk_lines_mismatch", "delete diff does not match the complete current file: "+file.Path)
		}
		file.Operation = "delete"
	} else if action == "edit" {
		next, relocations, err := applyPatchHunks(file.OldText, file.Path, requested.Hunks)
		if err != nil {
			return preparedPatchFile{}, err
		}
		file.NewText = next
		file.Relocations = relocations
		file.Operation = "update"
	} else {
		file.NewText = *requested.Content
		if len(file.NewText) > patchMaxFileBytes {
			return preparedPatchFile{}, newPatchLimitError("file_too_large", "patched file text must not exceed 512 KiB: "+file.Path, "destination_file_bytes", "bytes", int64(len(file.NewText)), patchMaxFileBytes)
		}
		if !isToolText([]byte(file.NewText)) {
			return preparedPatchFile{}, newPatchError("binary_file", "patched file content must be UTF-8 text without NUL bytes: "+file.Path)
		}
		if action == "replace" {
			file.Operation = "update"
		} else {
			file.Operation = "create"
		}
	}
	return file, nil
}

type patchTextLine struct {
	text   string
	ending string
}

// A structured one-line substitution can inherit a missing tab prefix on both
// sides. Count every indentation variant, including a flush-left copy, before
// choosing a line. Inferred tabs never relocate an explicitly positioned hunk.
func restorePatchLineTabs(hunk patchHunkArg, lines []patchTextLine, filePath string, index int) (patchHunkArg, error) {
	if hunk.oldEndings != nil || !hunk.allowsRelocation() || len(*hunk.OldLines) != 1 || len(*hunk.NewLines) != 1 {
		return hunk, nil
	}
	old, next := (*hunk.OldLines)[0], (*hunk.NewLines)[0]
	body := strings.TrimLeft(old, "\t")
	givenTabs := len(old) - len(body)
	if body == "" || body[0] == ' ' || next == "" {
		return hunk, nil
	}
	requested := hunk.requestedStartLine()
	if requested > 0 && requested <= len(lines) && lines[requested-1].text == old {
		return hunk, nil
	}

	matches, tabbedLine := 0, -1
	for i, line := range lines {
		sourceBody := strings.TrimLeft(line.text, " \t")
		if sourceBody != body {
			continue
		}
		matches++
		indent := line.text[:len(line.text)-len(body)]
		if len(indent) > givenTabs && strings.Contains(indent, "\t") {
			tabbedLine = i
		}
	}
	if tabbedLine < 0 {
		return hunk, nil
	}
	if matches > 1 {
		return hunk, newPatchError("hunk_ambiguous_indentation", fmt.Sprintf("hunk %d matches %d lines ignoring indentation in %s. Include exact surrounding lines to identify the target.", index+1, matches, filePath))
	}
	source := lines[tabbedLine].text
	nextBody := strings.TrimLeft(next, "\t")
	if (requested > 0 && requested != tabbedLine+1) || strings.TrimLeft(source, "\t") != body ||
		nextBody == "" || nextBody[0] == ' ' || len(next)-len(nextBody) != givenTabs {
		return hunk, nil
	}
	tabs := strings.TrimSuffix(source, old)
	hunk.OldLines = &[]string{source}
	hunk.NewLines = &[]string{tabs + next}
	return hunk, nil
}

func commonLeadingWhitespace(lines []string) (string, bool) {
	prefix := ""
	hasNonBlank := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		leadingLen := 0
		for leadingLen < len(line) && (line[leadingLen] == ' ' || line[leadingLen] == '\t') {
			leadingLen++
		}
		leading := line[:leadingLen]
		if !hasNonBlank {
			prefix = leading
			hasNonBlank = true
			continue
		}
		n := min(len(prefix), len(leading))
		i := 0
		for i < n && prefix[i] == leading[i] {
			i++
		}
		prefix = prefix[:i]
	}
	return prefix, hasNonBlank
}

// restorePatchBlockIndentation shifts a unique multi-line block whose relative
// indentation matches verbatim but whose shared outer indentation differs.
func restorePatchBlockIndentation(hunk patchHunkArg, lines []patchTextLine, filePath string, index int) (patchHunkArg, error) {
	if hunk.oldEndings != nil || !hunk.allowsRelocation() || len(*hunk.OldLines) < 2 {
		return hunk, nil
	}
	oldLines := *hunk.OldLines
	newLines := *hunk.NewLines
	requested := hunk.requestedStartLine()
	if requested > 0 && requested-1+len(oldLines) <= len(lines) {
		exactAtStart := true
		for offset, expected := range oldLines {
			if lines[requested-1+offset].text != expected {
				exactAtStart = false
				break
			}
		}
		if exactAtStart {
			return hunk, nil
		}
	}
	if _, exactCount := patchExactCandidateLines(lines, oldLines); exactCount > 0 {
		return hunk, nil
	}
	oldCommon, ok := commonLeadingWhitespace(oldLines)
	if !ok {
		return hunk, nil
	}
	for _, line := range newLines {
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, oldCommon) {
			return hunk, nil
		}
	}
	deindentedOld := make([]string, len(oldLines))
	for i, line := range oldLines {
		if strings.TrimSpace(line) != "" {
			deindentedOld[i] = strings.TrimPrefix(line, oldCommon)
		}
	}
	window := make([]string, len(oldLines))
	matches, matchStart, matchSrcCommon := 0, -1, ""
	for i := 0; i+len(oldLines) <= len(lines); i++ {
		blankMismatch := false
		for j := range oldLines {
			if (strings.TrimSpace(lines[i+j].text) == "") != (strings.TrimSpace(oldLines[j]) == "") {
				blankMismatch = true
				break
			}
			window[j] = lines[i+j].text
		}
		if blankMismatch {
			continue
		}
		srcCommon, ok := commonLeadingWhitespace(window)
		if !ok {
			continue
		}
		matched := true
		for j := range oldLines {
			if strings.TrimSpace(oldLines[j]) == "" {
				continue
			}
			if strings.TrimPrefix(window[j], srcCommon) != deindentedOld[j] {
				matched = false
				break
			}
		}
		if matched {
			matches++
			matchStart = i
			matchSrcCommon = srcCommon
		}
	}
	if matches == 0 {
		return hunk, nil
	}
	if matches > 1 {
		return hunk, newPatchError("hunk_ambiguous_indentation", fmt.Sprintf("hunk %d matches %d blocks ignoring leading indentation in %s. Include exact surrounding lines and indentation to identify the target.", index+1, matches, filePath))
	}
	if (requested > 0 && requested != matchStart+1) || matchSrcCommon == oldCommon {
		return hunk, nil
	}
	matchedOld := make([]string, len(oldLines))
	for j := range oldLines {
		matchedOld[j] = lines[matchStart+j].text
	}
	reindentedNew := make([]string, len(newLines))
	for j, line := range newLines {
		if strings.TrimSpace(line) == "" {
			reindentedNew[j] = line
			continue
		}
		reindentedNew[j] = matchSrcCommon + strings.TrimPrefix(line, oldCommon)
	}
	hunk.OldLines = &matchedOld
	hunk.NewLines = &reindentedNew
	return hunk, nil
}

func applyPatchHunks(content, filePath string, hunks []patchHunkArg) (string, []patchHunkRelocation, error) {
	if len(hunks) == 0 || len(hunks) > patchMaxHunksPerFile {
		return "", nil, newPatchError("invalid_hunks", "patch hunks must contain between 1 and 64 entries: "+filePath)
	}
	type resolvedHunk struct {
		index      int
		start      int
		end        int
		newLines   []string
		newEndings []string
	}
	lines := splitPatchTextLines(content)
	resolved := make([]resolvedHunk, 0, len(hunks))
	var relocations []patchHunkRelocation
	for index, hunk := range hunks {
		if hunk.location != nil {
			start, err := locateContextHunk(lines, filePath, index, hunk)
			if err != nil {
				return "", nil, err
			}
			relocations = append(relocations, patchHunkRelocation{Hunk: index + 1, StartLine: start + 1})
			resolved = append(resolved, resolvedHunk{index: index, start: start, end: start + len(*hunk.OldLines), newLines: *hunk.NewLines})
			continue
		}
		hunk, err := restorePatchLineTabs(hunk, lines, filePath, index)
		if err != nil {
			return "", nil, err
		}
		hunk, err = restorePatchBlockIndentation(hunk, lines, filePath, index)
		if err != nil {
			return "", nil, err
		}
		oldLines := *hunk.OldLines
		requestedStart := hunk.requestedStartLine()
		start := requestedStart - 1
		var matchErr *patchError
		if hunk.StartLine == nil {
			matchErr = newPatchHunkError("hunk_lines_mismatch", "hunk "+strconv.Itoa(index+1)+" old_lines must match exactly once when start_line is omitted: "+filePath, filePath, index, hunk, lines, -1)
		} else if start > len(lines) || len(oldLines) > len(lines)-start {
			matchErr = newPatchHunkError("hunk_line_out_of_range", "hunk "+strconv.Itoa(index+1)+" range is outside the original file: "+filePath, filePath, index, hunk, lines, -1)
		} else {
			for offset, expected := range oldLines {
				if lines[start+offset].text != expected || (hunk.oldEndings != nil && lines[start+offset].ending != hunk.oldEndings[offset]) {
					matchErr = newPatchHunkError("hunk_lines_mismatch", "hunk "+strconv.Itoa(index+1)+" old_lines do not match at start_line "+strconv.Itoa(requestedStart)+": "+filePath, filePath, index, hunk, lines, offset)
					break
				}
			}
		}
		if matchErr != nil {
			if !hunk.allowsRelocation() || len(oldLines) == 0 || matchErr.recovery.ExactMatchCount != 1 {
				return "", nil, matchErr
			}
			start = matchErr.recovery.Candidates[0].StartLine - 1
			relocations = append(relocations, patchHunkRelocation{Hunk: index + 1, RequestedStartLine: requestedStart, StartLine: start + 1})
		}
		end := start + len(oldLines)
		resolved = append(resolved, resolvedHunk{index: index, start: start, end: end, newLines: *hunk.NewLines, newEndings: hunk.newEndings})
	}
	sort.Slice(resolved, func(i, j int) bool {
		if resolved[i].start == resolved[j].start {
			return resolved[i].end < resolved[j].end
		}
		return resolved[i].start < resolved[j].start
	})
	for index := 1; index < len(resolved); index++ {
		previous := resolved[index-1]
		current := resolved[index]
		if current.start < previous.end || (current.start == previous.start && (current.start == current.end || previous.start == previous.end)) {
			return "", nil, newPatchError("hunk_overlap", "hunks "+strconv.Itoa(resolved[index-1].index+1)+" and "+strconv.Itoa(resolved[index].index+1)+" overlap in the original file: "+filePath)
		}
	}
	defaultEnding := patchDefaultLineEnding(lines)
	for index := len(resolved) - 1; index >= 0; index-- {
		hunk := resolved[index]
		replacement := make([]patchTextLine, len(hunk.newLines))
		terminalEnding := defaultEnding
		if hunk.end > hunk.start {
			terminalEnding = lines[hunk.end-1].ending
		} else if hunk.start == len(lines) && hunk.newEndings == nil {
			terminalEnding = ""
			if len(lines) > 0 {
				last := len(lines) - 1
				if lines[last].ending == "" {
					lines[last].ending = defaultEnding
				} else {
					terminalEnding = lines[last].ending
				}
			}
		}
		for lineIndex, line := range hunk.newLines {
			ending := defaultEnding
			if lineIndex == len(hunk.newLines)-1 {
				ending = terminalEnding
			}
			if hunk.newEndings != nil {
				ending = hunk.newEndings[lineIndex]
			}
			replacement[lineIndex] = patchTextLine{text: line, ending: ending}
		}
		next := make([]patchTextLine, 0, len(lines)-(hunk.end-hunk.start)+len(replacement))
		next = append(next, lines[:hunk.start]...)
		next = append(next, replacement...)
		next = append(next, lines[hunk.end:]...)
		lines = next
	}
	var nextBytes int64
	for index, line := range lines {
		if line.ending == "" && index != len(lines)-1 {
			return "", nil, newPatchError("invalid_diff", "an unterminated line would occur before the end of the file: "+filePath)
		}
		nextBytes += int64(len(line.text)) + int64(len(line.ending))
	}
	if nextBytes > patchMaxFileBytes {
		return "", nil, newPatchLimitError("file_too_large", "edited file text must not exceed 512 KiB: "+filePath, "destination_file_bytes", "bytes", nextBytes, patchMaxFileBytes)
	}
	var next strings.Builder
	for _, line := range lines {
		next.WriteString(line.text)
		next.WriteString(line.ending)
	}
	return next.String(), relocations, nil
}

func splitPatchTextLines(content string) []patchTextLine {
	if content == "" {
		return nil
	}
	lines := make([]patchTextLine, 0, strings.Count(content, "\n")+1)
	for len(content) > 0 {
		newline := strings.IndexByte(content, '\n')
		if newline < 0 {
			lines = append(lines, patchTextLine{text: content})
			break
		}
		text := content[:newline]
		ending := "\n"
		if strings.HasSuffix(text, "\r") {
			text = strings.TrimSuffix(text, "\r")
			ending = "\r\n"
		}
		lines = append(lines, patchTextLine{text: text, ending: ending})
		content = content[newline+1:]
	}
	return lines
}

func patchDefaultLineEnding(lines []patchTextLine) string {
	for _, line := range lines {
		if line.ending != "" {
			return line.ending
		}
	}
	return "\n"
}

func (r *BuiltinRunner) filePatch(call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	args, argumentErr := decodeFilePatchArgs(call.Args)
	if argumentErr != nil {
		return toolArgumentFailure(out, argumentErr)
	}
	if argumentErr := validateFilePatchArgs(args); argumentErr != nil {
		argumentErr.receivedBytes = len(call.Args)
		return toolArgumentFailure(out, argumentErr)
	}
	if len(args.Files) > patchMaxFiles {
		return patchLimitFailure(out, newPatchLimitError("too_many_files", "patches support at most 16 files; split the change into smaller batches", "files", "files", int64(len(args.Files)), patchMaxFiles))
	}
	patch, err := r.takePreparedPatch(call)
	if err != nil {
		return patchFailure(out, err)
	}
	if patch.Scope == managedScopeWidget {
		return r.applyWidgetPatchResult(out, call, patch)
	}
	if patch.Scope == managedScopeTemp {
		scratch, err := r.SessionScratch(call.SessionID)
		if err != nil || scratch != patch.ProjectRoot {
			return patchFailure(out, scratchPatchPathError())
		}
		return applyPreparedPatchResult(out, []string{scratch}, patch)
	}
	return applyPreparedPatchResult(out, call.ProjectDirs, patch)
}

func applyPreparedPatchResult(out Result, projectDirs []string, patch *preparedPatch) Result {
	warnings, err := applyPreparedPatch(projectDirs, patch)
	if err != nil {
		return patchFailure(out, err)
	}
	payload := patchPayload(patch)
	payload["ok"] = true
	payload["status"] = "applied"
	payload["warnings"] = warnings
	// Scratch files have no project Turn Diff. Keep the diff on the tool card.
	if patch.Scope != managedScopeTemp {
		delete(payload, "diff")
	}
	return withResultSummary(toolJSON(out, true, payload), SummaryChangedLines, patch.Additions+patch.Deletions)
}

func patchLimitFailure(out Result, limitErr *patchLimitError) Result {
	hint := "Split independent changes into smaller logical batches and retry."
	if limitErr.metric == "source_file_bytes" || limitErr.metric == "destination_file_bytes" {
		hint = "Each source and destination file must fit within the per-file limit."
	}
	payload := map[string]any{
		"ok":     false,
		"reason": limitErr.reason,
		"detail": limitErr.detail,
		"metric": limitErr.metric,
		"actual": limitErr.actual,
		"limit":  limitErr.limit,
		"unit":   limitErr.unit,
		"hint":   hint,
	}
	if limitErr.unit == "files" || limitErr.unit == "hunks" {
		payload["count"] = limitErr.actual
	}
	out.Content = jsonString(payload)
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = len(payload)
	return out
}

func (r *BuiltinRunner) ApprovalDetails(ctx context.Context, call Call) (map[string]any, error) {
	switch call.Name {
	case CommandRun:
		return r.commandApprovalDetails(ctx, call)
	case FileCopy:
		return r.fileCopyApprovalDetails(ctx, call)
	case GitStage, GitUnstage, GitCommit:
		return r.gitWriteApprovalDetails(ctx, call)
	case FilePatch:
		// Continue below and prepare the exact filesystem snapshot shown for approval.
	case ComputerUseApp:
		return computerUseAppApprovalDetails(call)
	case ComputerQuitApp:
		return computerQuitAppApprovalDetails(r.computer, call)
	case ComputerObserve:
		return computerObserveApprovalDetails(call)
	case ComputerAct:
		return computerActApprovalDetails(call)
	default:
		return nil, newPatchError("approval_details_unsupported", "approval details are not available for this tool")
	}
	args, argumentErr := decodeFilePatchArgs(call.Args)
	if argumentErr != nil {
		return nil, argumentErr
	}
	if argumentErr := validateFilePatchArgs(args); argumentErr != nil {
		argumentErr.receivedBytes = len(call.Args)
		return nil, argumentErr
	}
	var patch *preparedPatch
	var err error
	if args.Scope == managedScopeWidget {
		patch, err = r.prepareWidgetPatch(call, args)
	} else {
		patch, err = r.prepareFilePatch(call, args)
	}
	if err != nil {
		return nil, err
	}
	r.storePreparedPatch(call, patch)
	payload := patchPayload(patch)
	paths := make([]string, 0, len(patch.Files))
	for _, file := range patch.Files {
		paths = append(paths, file.Path)
	}
	payload["paths"] = paths
	return payload, nil
}

func preparedPatchKey(call Call) string {
	sessionID := strings.TrimSpace(call.SessionID)
	callID := strings.TrimSpace(call.CallID)
	if sessionID == "" || callID == "" {
		return ""
	}
	return sessionID + "\x00" + callID
}

func (r *BuiltinRunner) storePreparedPatch(call Call, patch *preparedPatch) {
	key := preparedPatchKey(call)
	if key == "" || patch == nil {
		return
	}
	r.patchMu.Lock()
	defer r.patchMu.Unlock()
	r.cleanupPreparedPatchesLocked(time.Now())
	if len(r.preparedPatches) >= patchMaxPreparedItems {
		var oldestKey string
		var oldest time.Time
		for candidateKey, candidate := range r.preparedPatches {
			if oldestKey == "" || candidate.CreatedAt.Before(oldest) {
				oldestKey = candidateKey
				oldest = candidate.CreatedAt
			}
		}
		delete(r.preparedPatches, oldestKey)
	}
	r.preparedPatches[key] = patch
}

func (r *BuiltinRunner) takePreparedPatch(call Call) (*preparedPatch, error) {
	key := preparedPatchKey(call)
	if key == "" {
		return nil, newPatchError("patch_not_prepared", "patch approval details are unavailable; prepare and approve the patch again")
	}
	r.patchMu.Lock()
	defer r.patchMu.Unlock()
	now := time.Now()
	patch := r.preparedPatches[key]
	delete(r.preparedPatches, key)
	if patch == nil {
		r.cleanupPreparedPatchesLocked(now)
		return nil, newPatchError("patch_not_prepared", "patch approval details are unavailable; prepare and approve the patch again")
	}
	if !patch.ExpiresAt.After(now) {
		r.cleanupPreparedPatchesLocked(now)
		return nil, newPatchError("patch_approval_expired", "patch approval details expired; prepare and approve the patch again")
	}
	if patch.ArgsHash != patchContentHash(bytes.TrimSpace(call.Args)) {
		return nil, newPatchError("patch_arguments_changed", "patch arguments changed after approval; prepare and approve the patch again")
	}
	r.cleanupPreparedPatchesLocked(now)
	return patch, nil
}

func (r *BuiltinRunner) cleanupPreparedPatchesLocked(now time.Time) {
	for key, patch := range r.preparedPatches {
		if !patch.ExpiresAt.After(now) {
			delete(r.preparedPatches, key)
		}
	}
}

func patchPayload(patch *preparedPatch) map[string]any {
	files := make([]patchFileView, 0, len(patch.Files))
	destructive := false
	for _, file := range patch.Files {
		destructive = destructive || file.Delete
		files = append(files, patchFileView{
			Path:        file.Path,
			Operation:   file.Operation,
			Additions:   file.Additions,
			Deletions:   file.Deletions,
			LineRanges:  file.LineRanges,
			Relocations: file.Relocations,
		})
	}
	payload := map[string]any{
		"projectRoot": patch.ProjectRoot,
		"files":       files,
		"fileCount":   len(files),
		"additions":   patch.Additions,
		"deletions":   patch.Deletions,
		"destructive": destructive,
		"diff":        patch.Diff,
	}
	if patch.Scope == managedScopeWidget {
		delete(payload, "projectRoot")
		payload["widgetID"] = patch.ItemID
		payload["expectedDraftHash"] = patch.ExpectedDraftHash
	} else if patch.Scope == managedScopeTemp {
		delete(payload, "projectRoot")
		payload["scope"] = managedScopeTemp
	}
	return payload
}

func (r *BuiltinRunner) prepareWidgetPatch(call Call, args filePatchArgs) (*preparedPatch, error) {
	if !widgetSourcePath(args.Files[0].Path) {
		return nil, newPatchError("invalid_widget_path", "patch path must be a widget source file")
	}
	widget.DraftMu.Lock()
	defer widget.DraftMu.Unlock()
	draft, root, err := r.widgetDraftForCall(call, args.ItemID)
	if err != nil {
		return nil, err
	}
	if draft.DraftHash != args.ExpectedDraftHash {
		return nil, &patchError{reason: "draft_conflict", detail: "widget draft changed", currentDraftHash: draft.DraftHash}
	}
	projectCall := call
	projectCall.ProjectDirs = []string{root}
	projectArgs := args
	projectArgs.Scope = managedScopeProject
	projectArgs.Files = append([]patchFileArg(nil), args.Files...)
	if file := &projectArgs.Files[0]; file.Action == "replace" && file.ExpectedHash == "" {
		// The caller already supplied the whole-draft version. Bind replacement
		// to that verified snapshot without requiring a second widget version.
		if content, exists := draft.Files[filepath.ToSlash(filepath.Clean(file.Path))]; exists {
			file.ExpectedHash = patchContentHash([]byte(content))
		}
	}
	patch, err := preparePatch(projectCall, projectArgs)
	if err != nil {
		return nil, err
	}
	patch.Scope = managedScopeWidget
	patch.ItemID = args.ItemID
	patch.ExpectedDraftHash = args.ExpectedDraftHash
	patch.ProjectRoot = ""
	return patch, nil
}

func (r *BuiltinRunner) applyWidgetPatchResult(out Result, call Call, patch *preparedPatch) Result {
	widget.DraftMu.Lock()
	defer widget.DraftMu.Unlock()
	draft, _, err := r.widgetDraftForCall(call, patch.ItemID)
	if err != nil {
		return patchFailure(out, err)
	}
	if draft.DraftHash != patch.ExpectedDraftHash {
		return toolJSON(out, false, map[string]any{"ok": false, "reason": "draft_conflict", "currentDraftHash": draft.DraftHash})
	}
	file := patch.Files[0]
	if !widgetSourcePath(file.Path) || patchContentHash([]byte(draft.Files[file.Path])) != file.OldHash {
		return patchFailure(out, newPatchError("source_changed", "widget source changed after patch preparation"))
	}
	var content *string
	if !file.Delete {
		content = &file.NewText
	}
	updated, err := widget.WriteDraftFile(r.homeDir, patch.ItemID, file.Path, content, patch.ExpectedDraftHash)
	if err != nil {
		return patchFailure(out, err)
	}
	payload := patchPayload(patch)
	payload["ok"] = true
	payload["status"] = "applied"
	payload["draftHash"] = updated.DraftHash
	delete(payload, "diff")
	return withResultSummary(toolJSON(out, true, payload), SummaryChangedLines, patch.Additions+patch.Deletions)
}

func patchFailure(out Result, err error) Result {
	var argumentErr *toolArgumentError
	if errors.As(err, &argumentErr) {
		return toolArgumentFailure(out, argumentErr)
	}
	var limitErr *patchLimitError
	if errors.As(err, &limitErr) {
		return patchLimitFailure(out, limitErr)
	}
	var patchErr *patchError
	if errors.As(err, &patchErr) {
		payload := map[string]any{"ok": false, "reason": patchErr.reason, "detail": patchErr.detail}
		if patchErr.currentDraftHash != "" {
			payload["currentDraftHash"] = patchErr.currentDraftHash
		}
		if patchErr.path != nil {
			payload = projectPathErrorPayload(patchErr.path)
			payload["reason"] = patchErr.reason
		}
		if patchErr.recovery != nil {
			payload["recovery"] = patchErr.recovery
			payload["hint"] = patchErr.recovery.hint()
		}
		out = toolJSON(out, false, payload)
		out.SummaryKind = SummaryReturnedFields
		out.SummaryCount = len(payload)
		return out
	}
	return toolJSONError(out, "patch_failed", err.Error())
}

func patchPathReason(err error) string {
	if errors.Is(err, errProjectFilePathRequired) {
		return "path_required"
	}
	return projectPathErrorReason(err)
}

func patchContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func buildUnifiedFileDiff(file preparedPatchFile) (string, int, int, []patchLineRange, error) {
	dmp := diffmatchpatch.New()
	left, right, lines := dmp.DiffLinesToChars(file.OldText, file.NewText)
	diffs := dmp.DiffCharsToLines(dmp.DiffMain(left, right, false), lines)
	chunks := make([]formatdiff.Chunk, 0, len(diffs))
	additions := 0
	deletions := 0
	ranges := make([]patchLineRange, 0)
	newLine := 1
	changing := false
	for _, item := range diffs {
		count := patchLineCount(item.Text)
		operation := formatdiff.Equal
		if item.Type != diffmatchpatch.DiffEqual && !changing {
			ranges = append(ranges, patchLineRange{StartLine: newLine})
			changing = true
		}
		switch item.Type {
		case diffmatchpatch.DiffInsert:
			operation = formatdiff.Add
			additions += count
			ranges[len(ranges)-1].LineCount += count
			newLine += count
		case diffmatchpatch.DiffDelete:
			operation = formatdiff.Delete
			deletions += count
		case diffmatchpatch.DiffEqual:
			newLine += count
			changing = false
		}
		chunks = append(chunks, patchDiffChunk{content: item.Text, operation: operation})
	}
	mode := filemode.Regular
	if file.Mode&0o111 != 0 {
		mode = filemode.Executable
	}
	var from formatdiff.File
	var to formatdiff.File
	if file.Existed {
		from = patchDiffFile{path: file.Path, hash: plumbing.ComputeHash(plumbing.BlobObject, []byte(file.OldText)), mode: mode}
	}
	if !file.Delete {
		to = patchDiffFile{path: file.Path, hash: plumbing.ComputeHash(plumbing.BlobObject, []byte(file.NewText)), mode: mode}
	}
	patch := patchDiffPatch{files: []formatdiff.FilePatch{patchDiffFilePatch{from: from, to: to, chunks: chunks}}}
	var output strings.Builder
	if err := formatdiff.NewUnifiedEncoder(&output, formatdiff.DefaultContextLines).Encode(patch); err != nil {
		return "", 0, 0, nil, err
	}
	if file.Delete {
		ranges = []patchLineRange{}
	}
	return output.String(), additions, deletions, ranges, nil
}

func patchLineCount(text string) int {
	if text == "" {
		return 0
	}
	count := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		count++
	}
	return count
}

type patchDiffPatch struct {
	files []formatdiff.FilePatch
}

func (p patchDiffPatch) FilePatches() []formatdiff.FilePatch { return p.files }
func (patchDiffPatch) Message() string                       { return "" }

type patchDiffFilePatch struct {
	from   formatdiff.File
	to     formatdiff.File
	chunks []formatdiff.Chunk
}

func (patchDiffFilePatch) IsBinary() bool { return false }
func (p patchDiffFilePatch) Files() (formatdiff.File, formatdiff.File) {
	return p.from, p.to
}
func (p patchDiffFilePatch) Chunks() []formatdiff.Chunk { return p.chunks }

type patchDiffFile struct {
	path string
	hash plumbing.Hash
	mode filemode.FileMode
}

func (f patchDiffFile) Path() string            { return f.path }
func (f patchDiffFile) Hash() plumbing.Hash     { return f.hash }
func (f patchDiffFile) Mode() filemode.FileMode { return f.mode }

type patchDiffChunk struct {
	content   string
	operation formatdiff.Operation
}

func (c patchDiffChunk) Content() string            { return c.content }
func (c patchDiffChunk) Type() formatdiff.Operation { return c.operation }

func ApprovalDetailsFailure(call Call, err error) Result {
	if call.Name == FileCopy {
		return fileCopyFailure(Result{CallID: call.CallID, Name: call.Name}, err)
	}
	if call.Name == CommandRun {
		out := Result{CallID: call.CallID, Name: call.Name}
		var shellErr *commandShellError
		if errors.As(err, &shellErr) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return commandShellFailure(out, err)
		}
		if _, argumentErr := decodeCommandRunArgs(call.Args); argumentErr != nil {
			var scopeErr *invalidScopeError
			if errors.As(argumentErr, &scopeErr) {
				return filePathError(out, managedScopeProject, argumentErr)
			}
			return toolJSONError(out, "invalid_arguments", argumentErr.Error())
		}
		return commandCWDFailure(out, err)
	}
	var writeErr *gitWriteError
	if errors.As(err, &writeErr) {
		return gitWriteFailure(Result{CallID: call.CallID, Name: call.Name}, writeErr)
	}
	return patchFailure(Result{CallID: call.CallID, Name: call.Name}, err)
}
