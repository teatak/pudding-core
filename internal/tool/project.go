package tool

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/teatak/pudding-core/internal/projectpath"
)

type invalidScopeError struct {
	Field   string
	Allowed []string
}

func (e *invalidScopeError) Error() string {
	return e.Field + " must be one of: " + strings.Join(e.Allowed, ", ")
}

var (
	errProjectDirsRequired         = projectpath.ErrRootsRequired
	errProjectAbsolutePathRequired = projectpath.ErrAbsolutePathRequired
	errProjectPathNotAllowed       = projectpath.ErrPathNotAllowed
	errProjectFilePathRequired     = projectpath.ErrFileRequired
)

func projectPathErrorReason(err error) string {
	switch {
	case errors.Is(err, errProjectDirsRequired):
		return "project_dirs_required"
	case errors.Is(err, errProjectAbsolutePathRequired):
		return "absolute_path_required"
	case errors.Is(err, errProjectPathNotAllowed):
		return "path_not_authorized"
	case errors.Is(err, errProjectFilePathRequired):
		return "path_not_allowed"
	case errors.Is(err, os.ErrNotExist):
		return "path_not_found"
	default:
		return "path_unavailable"
	}
}

func projectPathErrorRoots(err error) []string {
	var required *projectpath.AbsolutePathRequiredError
	if errors.As(err, &required) {
		return required.Roots
	}
	return nil
}

func normalizeProjectDirs(dirs []string) []string {
	return projectpath.NormalizeRoots(dirs)
}

func resolveProjectPath(roots []string, rawPath string, allowRoot, allowMissing bool) (string, string, string, error) {
	return projectpath.Resolve(roots, rawPath, allowRoot, allowMissing)
}

func pathInsideRoot(path, root string) bool {
	return projectpath.Inside(path, root)
}

func resolveExistingParent(path string) (string, error) {
	return projectpath.ResolveExistingParent(path)
}

type sharedTempPathNotAllowedError struct {
	err error
}

func (e *sharedTempPathNotAllowedError) Error() string { return e.err.Error() }
func (e *sharedTempPathNotAllowedError) Unwrap() error { return e.err }

func isSharedSystemTempRoot(dir string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	switch filepath.Clean(strings.TrimSpace(dir)) {
	case "/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp":
		return true
	default:
		return false
	}
}

func isSharedSystemTempPath(rawPath string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	cleaned := filepath.Clean(strings.TrimSpace(rawPath))
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return false
	}
	if isSharedSystemTempRoot(cleaned) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		if isSharedSystemTempRoot(resolved) {
			return true
		}
		if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
			return false
		}
	}
	if parent, err := resolveExistingParent(cleaned); err == nil {
		return isSharedSystemTempRoot(parent)
	}
	return false
}

func validateReadOnlyRoot(entry ReadOnlyRoot) (string, bool) {
	root := filepath.Clean(strings.TrimSpace(entry.Root))
	if root == "" || !filepath.IsAbs(root) {
		return "", false
	}
	if boundary := strings.TrimSpace(entry.BoundaryDir); boundary != "" {
		boundary = filepath.Clean(boundary)
		if !filepath.IsAbs(boundary) {
			return "", false
		}
		rel, err := filepath.Rel(boundary, root)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", false
		}
		current := boundary
		for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
			if part == "" || part == "." {
				continue
			}
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return "", false
			}
		}
		canonicalBoundary, err := filepath.EvalSymlinks(boundary)
		if err != nil {
			return "", false
		}
		canonicalRoot, err := filepath.EvalSymlinks(root)
		if err != nil || canonicalRoot == canonicalBoundary || !pathInsideRoot(canonicalRoot, canonicalBoundary) {
			return "", false
		}
		return canonicalRoot, true
	}
	info, err := os.Lstat(root)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	return canonicalRoot, true
}

func resolveReadOnlyProjectPath(entries []ReadOnlyRoot, rawPath string, allowRoot, allowMissing bool) (string, string, string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rawPath))
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return "", "", "", errProjectPathNotAllowed
	}
	roots := make([]string, 0, len(entries))
	for _, entry := range entries {
		if canonical, ok := validateReadOnlyRoot(entry); ok {
			roots = append(roots, canonical)
		}
	}
	if len(roots) == 0 {
		return "", "", "", errProjectPathNotAllowed
	}
	return resolveProjectPath(roots, cleaned, allowRoot, allowMissing)
}

func isPathInReadOnlyRoots(entries []ReadOnlyRoot, rawPath string) bool {
	if len(entries) == 0 {
		return false
	}
	_, _, _, err := resolveReadOnlyProjectPath(entries, rawPath, true, false)
	return err == nil
}

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"ok":false,"reason":"encode_error"}`
	}
	return string(b)
}
