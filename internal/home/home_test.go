package home

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCleanupLegacyCommandTempScope(t *testing.T) {
	dir := t.TempDir()
	if err := Prepare(dir); err != nil {
		t.Fatal(err)
	}
	sandbox := filepath.Join(dir, "runtime", "command-sandbox")
	state := filepath.Join(sandbox, strings.Repeat("a", 64))
	short := filepath.Join(sandbox, "0123456789abcdef")
	for _, root := range []string{state, short} {
		writeLayoutFile(t, filepath.Join(root, "tmp", "nested", "old"), "discard")
	}
	keep := []string{
		filepath.Join(state, "cache", "go-build", "tmp", "cached"),
		filepath.Join(state, "node", "package"),
		filepath.Join(state, "python", "package"),
		filepath.Join(state, "config", "npm-user.conf"),
		filepath.Join(sandbox, "unknown", "tmp", "file"),
		filepath.Join(sandbox, strings.Repeat("b", 64), "tmp"),
		filepath.Join(dir, "temp", "session-artifacts", "session", "output"),
	}
	for _, path := range keep {
		writeLayoutFile(t, path, "keep")
	}
	if err := CleanupLegacyCommandTemp(dir, time.Date(2027, 2, 12, 15, 59, 59, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{state, short} {
		if _, err := os.Lstat(filepath.Join(root, "tmp")); !os.IsNotExist(err) {
			t.Fatalf("legacy tmp retained under %s: %v", root, err)
		}
	}
	for _, path := range keep {
		if readLayoutFile(t, path) != "keep" {
			t.Fatalf("changed %s", path)
		}
	}
}

func TestCleanupLegacyCommandTempExpired(t *testing.T) {
	dir := t.TempDir()
	if err := Prepare(dir); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "runtime", "command-sandbox", strings.Repeat("a", 64), "tmp", "keep")
	writeLayoutFile(t, file, "keep")
	// Midnight in Singapore is 16:00 UTC on the previous day.
	cutoff := time.Date(2027, 2, 12, 16, 0, 0, 0, time.UTC)
	for _, now := range []time.Time{cutoff, cutoff.Add(24 * time.Hour)} {
		if err := CleanupLegacyCommandTemp(dir, now); err != nil {
			t.Fatal(err)
		}
		if readLayoutFile(t, file) != "keep" {
			t.Fatalf("expired cleanup changed files at %s", now)
		}
		if _, err := os.Lstat(filepath.Join(dir, "data", ".command-sandbox-tmp-cleaned")); !os.IsNotExist(err) {
			t.Fatalf("expired cleanup recorded completion: %v", err)
		}
	}
}

func TestCleanupLegacyCommandTempAvoidsSymlinksAndRetries(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := Prepare(dir); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	keep := filepath.Join(outside, id, "tmp", "keep")
	writeLayoutFile(t, keep, "keep")
	sandbox := filepath.Join(dir, "runtime", "command-sandbox")
	if err := os.MkdirAll(filepath.Dir(sandbox), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, sandbox); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := CleanupLegacyCommandTemp(dir, now); err == nil {
		t.Fatal("accepted symlinked sandbox root")
	}
	if err := os.Remove(sandbox); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(sandbox, id, "tmp")
	writeLayoutFile(t, filepath.Join(tmp, "file"), "discard")
	link := filepath.Join(sandbox, strings.Repeat("b", 64), "tmp")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, filepath.Join(tmp, "nested"), filepath.Join(sandbox, strings.Repeat("c", 64))} {
		if err := os.Symlink(filepath.Join(outside, id), path); err != nil {
			t.Fatal(err)
		}
	}
	if err := CleanupLegacyCommandTemp(dir, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("retry missed legacy tmp: %v", err)
	}
	if _, err := os.Readlink(link); err != nil || readLayoutFile(t, keep) != "keep" {
		t.Fatalf("cleanup affected symlink or its target: %v", err)
	}
}

func TestCodeScratchLifecycle(t *testing.T) {
	homeDir := t.TempDir()
	path, err := PrepareCodeScratch(homeDir, "sess_code_1")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(homeDir, "workspaces", "sess_code_1")
	want, err = filepath.EvalSymlinks(want)
	if err != nil {
		t.Fatal(err)
	}
	if path != want {
		t.Fatalf("scratch path = %q, want %q", path, want)
	}
	if err := os.WriteFile(filepath.Join(path, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSessionWorkspace(homeDir, "sess_code_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("scratch still exists after removal: %v", err)
	}
}

func TestCodeScratchSanitizesUnexpectedSessionID(t *testing.T) {
	homeDir := t.TempDir()
	path := SessionWorkspacePath(homeDir, "../outside")
	root := filepath.Join(homeDir, "workspaces")
	if path == "" || filepath.Dir(path) != root {
		t.Fatalf("unsafe scratch path: %q", path)
	}
}

func TestCodeScratchRejectsSymlinkedManagedRoot(t *testing.T) {
	homeDir := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(homeDir, "workspaces")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	outsideSession := filepath.Join(outside, "sess_code_1")
	if err := os.MkdirAll(outsideSession, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outsideSession, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := PrepareCodeScratch(homeDir, "sess_code_1"); err == nil {
		t.Fatal("symlinked scratch root should be rejected")
	}
	if err := RemoveSessionWorkspace(homeDir, "sess_code_1"); err == nil {
		t.Fatal("cleanup through a symlinked scratch root should be rejected")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("outside file changed: %q %v", data, err)
	}
}

func TestAgentAndCodeShareSessionWorkspace(t *testing.T) {
	dir := t.TempDir()
	const id = "sess_qoder"
	path, err := PrepareSessionWorkspace(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "workspaces", id) {
		t.Fatalf("inconsistent workspace: %q", path)
	}
	writeLayoutFile(t, filepath.Join(path, ".qoder", "settings.local.json"), "grant")
	writeLayoutFile(t, filepath.Join(path, "answer.txt"), "42")
	if _, ok, err := ExistingCodeScratch(dir, id); err != nil || ok {
		t.Fatalf("agent-only directory exposed to project tools: %v %v", ok, err)
	}
	code, err := PrepareCodeScratch(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"answer.txt": "42", ".qoder/settings.local.json": "grant"} {
		if got, err := os.ReadFile(filepath.Join(code, name)); err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	if existing, ok, err := ExistingCodeScratch(dir, id); err != nil || !ok || existing != code {
		t.Fatalf("reopen: %q %v %v", existing, ok, err)
	}
	if err := RemoveSessionWorkspace(dir, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("workspace retained: %v", err)
	}
}
