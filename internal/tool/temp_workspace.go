package tool

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/teatak/pudding-core/internal/home"
)

// SessionScratchProvider lets the engine classify absolute command operands
// against the same private directory that the runner gives to file tools.
type SessionScratchProvider interface {
	SessionScratch(sessionID string) (string, error)
}

func (r *BuiltinRunner) SessionScratch(sessionID string) (string, error) {
	r.scratchMu.Lock()
	defer r.scratchMu.Unlock()
	if strings.TrimSpace(sessionID) == "" {
		return "", errors.New("session temp directory requires a session id")
	}
	if r.scratchRoot == "" {
		root, err := home.NewScratchRoot()
		if err != nil {
			return "", err
		}
		r.scratchRoot = root
	}
	return home.PrepareSessionScratch(r.scratchRoot, sessionID)
}

// Check the lexical path first so a link inside scratch cannot redirect an
// implicitly scoped operation into a project or another session.
func (r *BuiltinRunner) isScratchPath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	r.scratchMu.Lock()
	defer r.scratchMu.Unlock()
	return r.scratchRoot != "" && pathInsideRoot(path, r.scratchRoot)
}

func (r *BuiltinRunner) cleanupSessionScratch(sessionID string) {
	r.scratchMu.Lock()
	defer r.scratchMu.Unlock()
	if r.scratchRoot != "" && sessionID != "" {
		if err := home.RemoveSessionScratch(r.scratchRoot, sessionID); err != nil {
			slog.Warn("tool: scratch cleanup failed", "sessionID", sessionID, "err", err)
		}
	}
}

func (r *BuiltinRunner) closeScratch() error {
	r.scratchMu.Lock()
	defer r.scratchMu.Unlock()
	if r.scratchRoot == "" {
		return nil
	}
	if err := os.RemoveAll(r.scratchRoot); err != nil {
		return err
	}
	r.scratchRoot = ""
	return nil
}

// Exported attachments and long command output have durable, session-qualified
// names. Keep them addressable without exposing the global Pudding temp tree.
func (r *BuiltinRunner) resolveTempPath(ctx context.Context, sessionID, path string, write, allowRoot, preserveEntry bool) (string, string, string, error) {
	path = filepath.Clean(path)
	switch firstPathComponent(path) {
	case "attachments":
		// Both aliases address one original, never a directory. Reuse the
		// export ownership check, including the message reference for pastes.
		if write {
			return "", "", "", errProjectPathNotAllowed
		}
		var root, key string
		switch filepath.Dir(path) {
		case "attachments":
			root, key = home.TempPath(r.homeDir), draftAttachmentPrefix+filepath.Base(path)
		case filepath.Join("attachments", "sessions", sessionID, "blobs"):
			root, key = r.homeDir, strings.TrimPrefix(filepath.ToSlash(path), "attachments/")
		default:
			return "", "", "", errProjectPathNotAllowed
		}
		source, owned, err := r.attachmentExportSource(ctx, sessionID, key)
		if err != nil {
			return "", "", "", err
		}
		if !owned {
			return "", "", "", errProjectPathNotAllowed
		}
		file, _, err := openAttachmentExportSource(r.homeDir, source)
		if err != nil {
			return "", "", "", err
		}
		file.Close()
		return root, source, filepath.ToSlash(path), nil
	case "session-artifacts":
		root, exists, err := home.ExistingSessionArtifacts(r.homeDir, sessionID)
		if err != nil {
			return "", "", "", err
		}
		prefix := filepath.Join("session-artifacts", filepath.Base(root))
		rel, err := filepath.Rel(prefix, path)
		if !exists || err != nil || !filepath.IsLocal(rel) {
			return "", "", "", errProjectPathNotAllowed
		}
		root, target, rel, err := resolveManagedPathAt(root, managedScopeTemp, rel, write, allowRoot, preserveEntry)
		if err != nil {
			return "", "", "", err
		}
		// The presentation tools open rel inside root. Return the same
		// session-qualified name used by the attachment and command receipts.
		return filepath.Dir(filepath.Dir(root)), target, filepath.ToSlash(filepath.Join(prefix, rel)), nil
	}
	root, err := r.SessionScratch(sessionID)
	if err != nil {
		return "", "", "", err
	}
	if filepath.IsAbs(path) {
		path, err = filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(path) {
			return "", "", "", errProjectPathNotAllowed
		}
	}
	root, target, rel, err := resolveManagedPathAt(root, managedScopeTemp, path, write, allowRoot, preserveEntry)
	if err == nil && reservedTempPath(rel) {
		return "", "", "", errProjectPathNotAllowed
	}
	return root, target, rel, err
}

func reservedTempPath(path string) bool {
	first := firstPathComponent(path)
	return first == "attachments" || first == "session-artifacts"
}

func scratchPatchPathError() error {
	return newPatchError("path_not_authorized", "Use scope=temp with a relative path inside this session's $TMPDIR. Do not mix temporary and project files in a batch.")
}

func (r *BuiltinRunner) prepareFilePatch(call Call, args filePatchArgs) (*preparedPatch, error) {
	if args.Scope != managedScopeTemp {
		for _, file := range args.Files {
			if r.isScratchPath(file.Path) {
				if !args.scopeOmitted {
					return nil, scratchPatchPathError()
				}
				args.Scope = managedScopeTemp
				break
			}
		}
	}
	if args.Scope != managedScopeTemp {
		return preparePatch(call, args)
	}
	scratch, err := r.SessionScratch(call.SessionID)
	if err != nil {
		return nil, scratchPatchPathError()
	}
	for i, file := range args.Files {
		rel := filepath.Clean(file.Path)
		if filepath.IsAbs(rel) {
			rel, err = filepath.Rel(scratch, rel)
		} else if args.scopeOmitted {
			// Relative paths with omitted scope denote project files.
			return nil, scratchPatchPathError()
		}
		if err != nil || rel == "." || !filepath.IsLocal(rel) || reservedTempPath(rel) || validateManagedRelativePath(managedScopeTemp, rel, true) != nil {
			return nil, scratchPatchPathError()
		}
		args.Files[i].Path = rel
	}
	call.ProjectDirs = []string{scratch}
	return preparePatch(call, args)
}

// Serialize commands and file/media operations that share session temp paths.
func UsesSessionArtifacts(call Call) bool {
	if call.Name == CommandRun || call.ScratchPatch {
		return true
	}
	if plan := call.FileCopyGrant; plan != nil {
		return plan.From.Scope == managedScopeTemp || plan.To.Scope == managedScopeTemp
	}
	var args struct {
		Scope string `json:"scope"`
		From  struct {
			Scope string `json:"scope"`
		} `json:"from"`
		To struct {
			Scope string `json:"scope"`
		} `json:"to"`
	}
	if json.Unmarshal(call.Args, &args) != nil {
		return false
	}
	return strings.TrimSpace(args.Scope) == managedScopeTemp || strings.TrimSpace(args.From.Scope) == managedScopeTemp || strings.TrimSpace(args.To.Scope) == managedScopeTemp
}
