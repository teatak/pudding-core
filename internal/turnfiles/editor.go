package turnfiles

import (
	"os"

	"github.com/teatak/pudding-core/internal/projectpath"
	"github.com/teatak/pudding-core/internal/store"
)

// TextPatch describes a verified way to recover an editor's starting text
// when its start notification arrived after the write. An empty path means
// that side did not exist. Paths can only select already scoped exact files.
type TextPatch struct {
	OldPath, NewPath string
	DeletedMode      uint32
	Reverse          func(current string) (original string, ok bool)
}

func (call *callSnapshot) recoverOriginals(after map[fileKey]fileSnapshot, patches []TextPatch) {
	keys := make(map[string]fileKey, len(call.known))
	for _, key := range call.known {
		keys[key.absolutePath()] = key
	}
	remaining := int64(maxSnapshotTotalContentBytes)
	for _, file := range call.before {
		remaining -= int64(len(file.content) + len(file.data))
	}
	for _, patch := range patches {
		oldKey, oldKnown := keys[patch.OldPath]
		newKey, newKnown := keys[patch.NewPath]
		if (patch.OldPath != "" && !oldKnown) || (patch.NewPath != "" && !newKnown) {
			continue
		}
		current := after[newKey]
		if newKnown && (current.typeName != "file" || current.binary || current.tooLarge || current.digest == "") {
			continue
		}
		prior := call.before[oldKey]
		if oldKnown && prior.typeName != "" && (prior.typeName != "file" || prior.binary || prior.tooLarge || prior.digest == "") {
			continue
		}
		// Only recover missing endpoints or a start snapshot that already
		// contains the finished edit. Keep observed pre-write file metadata.
		if oldKey == newKey && prior.typeName != "" && !sameFileState(prior, current) {
			continue
		}
		original, verified := patch.Reverse(current.content)
		if !verified || len(original) > maxSnapshotContentBytes || int64(len(original)-len(prior.content)) > remaining {
			continue
		}
		if newKnown && newKey != oldKey && sameFileState(call.before[newKey], current) {
			delete(call.before, newKey)
			remaining += int64(len(current.content))
		}
		if oldKnown && (prior.typeName == "" || oldKey == newKey) {
			remaining += int64(len(prior.content))
			file := snapshotFromBytes([]byte(original), &remaining)
			file.typeName, file.mode, file.size = "file", current.mode, int64(len(original))
			if !newKnown {
				file.mode = patch.DeletedMode
			}
			call.before[oldKey] = file
		}
	}
}

// TextBaselines collects the first observed state of each exact file in one
// external tool call. An absent entry in before means we received no start
// notification. A captured, empty snapshot means the path did not exist.
type TextBaselines struct {
	before    map[string]fileSnapshot
	remaining int64
}

func (e *TextBaselines) Capture(roots, paths []string) {
	if e.before == nil {
		e.before = make(map[string]fileSnapshot)
		e.remaining = maxSnapshotTotalContentBytes
	}
	for _, path := range normalizeExactFiles(roots, paths) {
		if _, seen := e.before[path]; seen {
			continue
		}
		file, ok := readSnapshotFile(path, &e.remaining)
		if !ok {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				continue
			}
		}
		e.before[path] = file
	}
}

// TextEdit is a whole-file diff. A missing OldText alone cannot prove creation.
type TextEdit struct {
	Path    string
	OldText *string
	NewText string
}

type pendingTextEdit struct {
	before fileSnapshot
	next   string
}

func (f fileSnapshot) isText() bool {
	return f.typeName == "file" && f.digest != "" && !f.tooLarge && !f.binary
}

// RecordTextEdits accepts only completed edits whose reported result matches
// the file on disk. Reported text never authorizes a path or writes a file.
func (t *Tracker) RecordTextEdits(turnID string, roots []string, captured TextBaselines, edits []TextEdit) {
	roots = normalizeRoots(roots)
	remaining := int64(maxSnapshotTotalContentBytes)
	for _, edit := range edits {
		root, path, rel, err := projectpath.ResolveEntry(roots, edit.Path, false, false)
		if err != nil {
			continue
		}
		file, ok := readSnapshotFile(path, &remaining)
		if !ok || !file.isText() || len(edit.NewText) > maxSnapshotContentBytes {
			continue
		}
		prior, observed := captured.before[path]
		if !observed || sameFileState(prior, file) || (prior.isText() && prior.content == edit.NewText) {
			// A completion-only event can reconstruct an edit, but cannot
			// distinguish a newly created file from an unreported overwrite.
			prior, observed = file, false
			if edit.OldText != nil && len(*edit.OldText) <= maxSnapshotContentBytes {
				prior = snapshotFromBytes([]byte(*edit.OldText), &remaining)
				prior.typeName, prior.mode = "file", file.mode
				observed = true
			}
		}
		t.mu.Lock()
		state := t.ensureTurn(turnID, roots)
		// A fast peer can finish the next write before we read the first.
		// Only carry its original across an exact chain of completed diffs.
		if prev, ok := state.pendingText[path]; ok {
			if edit.OldText != nil && prev.next == *edit.OldText {
				prior, observed = prev.before, true
			}
			delete(state.pendingText, path)
		}
		if file.content == edit.NewText {
			state.mergeFile(fileKey{root: root, path: rel}, prior, file, store.FileChangeOriginStructured, true)
		} else if observed {
			if state.pendingText == nil {
				state.pendingText = make(map[string]pendingTextEdit)
			}
			state.pendingText[path] = pendingTextEdit{before: prior, next: edit.NewText}
		}
		t.mu.Unlock()
	}
}
