package home

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
)

// CleanupLegacyCommandTemp runs once per prepared home. Record completion even
// on a fresh install so later starts never sweep newly created tmp directories.
// TODO(2027-02-13): Remove this migration, the daemon hook and migration tests.
func CleanupLegacyCommandTemp(dir string, now time.Time) error {
	cutoff := time.Date(2027, time.February, 13, 0, 0, 0, 0, time.FixedZone("SGT", 8*60*60))
	if !now.Before(cutoff) {
		return nil
	}
	const marker = ".command-sandbox-tmp-cleaned"
	data, err := OpenExistingArtifactRoot(dir, "data")
	if err != nil {
		return err
	}
	defer data.Close()
	if _, err := data.Lstat(marker); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := cleanCommandSandboxDirs(dir); err != nil {
		return err
	}
	file, err := data.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func cleanCommandSandboxDirs(dir string) error {
	sandbox, err := OpenExistingArtifactRoot(dir, "runtime", "command-sandbox")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer sandbox.Close()
	entries, err := fs.ReadDir(sandbox.FS(), ".")
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		// Existing sandboxes use short or full lowercase hex directory names.
		name := entry.Name()
		if !entry.IsDir() || (len(name) != 16 && len(name) != 64) || strings.Trim(name, "0123456789abcdef") != "" {
			continue
		}
		if err := removeSandboxTemp(sandbox, name); err != nil {
			failures = append(failures, fmt.Errorf("sandbox %s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}

func removeSandboxTemp(sandbox *os.Root, name string) error {
	state, err := openArtifactDirectory(sandbox, name, false)
	if err != nil {
		return err
	}
	defer state.Close()
	info, err := state.Lstat("tmp")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	return state.RemoveAll("tmp")
}
