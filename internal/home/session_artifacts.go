package home

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const mcpScreenshotsDir = "mcp-screenshots"

const localAgentDir = "local-agents"
const localAgentWorkspaces = "workspaces"

func LocalAgentWorkspacePath(dir, sessionID string) string {
	return filepath.Join(dir, localAgentDir, localAgentWorkspaces, sessionID)
}

// OpenLocalAgentWorkspace opens only this chat's existing private directory.
func OpenLocalAgentWorkspace(dir, sessionID string) (*os.Root, error) {
	if dir == "" || !filepath.IsLocal(sessionID) || filepath.Base(sessionID) != sessionID || sessionID == "." {
		return nil, os.ErrNotExist
	}
	return OpenExistingArtifactRoot(dir, localAgentDir, localAgentWorkspaces, sessionID)
}

// OpenMCPScreenshots opens the session's export directory under the folder
// external clients can connect for local image reads.
func OpenMCPScreenshots(dir, sessionID string) (*os.Root, string, error) {
	return sessionTempArea(dir, sessionID, mcpScreenshotsDir, true)
}

func RemoveMCPScreenshots(dir, sessionID string) error {
	return removeSessionTempArea(dir, sessionID, mcpScreenshotsDir)
}

// OpenSessionArtifacts opens the current session's persistent analysis area.
// It stays in Pudding home when the session's system temp directory is removed.
func OpenSessionArtifacts(dir, sessionID string) (*os.Root, string, error) {
	return sessionArtifactsRoot(dir, sessionID, true)
}

// ExistingSessionArtifacts validates an existing area without creating one.
func ExistingSessionArtifacts(dir, sessionID string) (string, bool, error) {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return "", false, nil
	}
	root, path, err := sessionArtifactsRoot(dir, sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	return path, true, nil
}

func RemoveSessionArtifacts(dir, sessionID string) error {
	return removeSessionTempArea(dir, sessionID, "session-artifacts")
}

func removeSessionTempArea(dir, sessionID, area string) error {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	base, _, err := sessionTempBase(dir, area, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer base.Close()
	return base.RemoveAll(safePathComponent(strings.TrimSpace(sessionID)))
}

func sessionArtifactsRoot(dir, sessionID string, create bool) (*os.Root, string, error) {
	return sessionTempArea(dir, sessionID, "session-artifacts", create)
}

func sessionTempArea(dir, sessionID, area string, create bool) (*os.Root, string, error) {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(sessionID) == "" {
		return nil, "", errors.New("home: session artifacts require home and session id")
	}
	base, path, err := sessionTempBase(dir, area, create)
	if err != nil {
		return nil, "", err
	}
	defer base.Close()
	component := safePathComponent(strings.TrimSpace(sessionID))
	root, err := openArtifactDirectory(base, component, create)
	return root, filepath.Join(path, component), err
}

func sessionTempBase(dir, area string, create bool) (*os.Root, string, error) {
	resolvedHome, err := filepath.EvalSymlinks(strings.TrimSpace(dir))
	if err != nil {
		return nil, "", err
	}
	resolvedHome, err = filepath.Abs(resolvedHome)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(resolvedHome)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	temp, err := openArtifactDirectory(root, "temp", create)
	if err != nil {
		return nil, "", err
	}
	defer temp.Close()
	base, err := openArtifactDirectory(temp, area, create)
	return base, filepath.Join(TempPath(resolvedHome), area), err
}

// OpenExistingArtifactRoot pins each named directory without following symlinks.
func OpenExistingArtifactRoot(base string, components ...string) (*os.Root, error) {
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for _, name := range components {
		child, err := openArtifactDirectory(root, name, false)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = child
	}
	return root, nil
}

// Validate each managed component before opening it. Root-relative operations
// keep creation and cleanup confined if a path is replaced concurrently.
func openArtifactDirectory(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("home: session artifact component %q must be a directory, not a symlink", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, errors.New("home: session artifact directory changed while opening")
	}
	return root, nil
}

// NewScratchRoot isolates concurrent daemons and separate Pudding profiles.
// Only the session child, never this parent, is granted to commands.
func NewScratchRoot() (string, error) {
	base, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	base, err = filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(base, "pudding-")
}

func PrepareSessionScratch(base, sessionID string) (string, error) {
	parent, err := OpenExistingArtifactRoot(filepath.Dir(base), filepath.Base(base))
	if err != nil {
		return "", err
	}
	defer parent.Close()
	name := safePathComponent(sessionID)
	root, err := openArtifactDirectory(parent, name, true)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return filepath.Join(base, name), nil
}

func RemoveSessionScratch(base, sessionID string) error {
	parent, err := OpenExistingArtifactRoot(filepath.Dir(base), filepath.Base(base))
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.RemoveAll(safePathComponent(sessionID))
}

// Command outputs survive scratch cleanup and are removed with the session.
func OpenSessionCommandOutputs(dir, sessionID string) (*os.Root, string, error) {
	artifacts, path, err := OpenSessionArtifacts(dir, sessionID)
	if err != nil {
		return nil, "", err
	}
	defer artifacts.Close()
	root, err := openArtifactDirectory(artifacts, "command-output", true)
	return root, filepath.Join(path, "command-output"), err
}
