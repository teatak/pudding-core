//go:build darwin

package tool

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMacOSCommandSandboxProjectBoundary(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(t.TempDir(), "project with spaces")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	secondProject := t.TempDir()
	secondFile := filepath.Join(secondProject, "shared.txt")
	if err := os.WriteFile(secondFile, []byte("shared"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := newPlatformCommandRunner(home)
	projectResult := runMacOSSandboxTestCommand(t, runner, commandSpec{
		Executable:  "/bin/sh",
		Args:        []string{"-c", `printf project > created.txt && cat created.txt && cat "$1"`, "sh", secondFile},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project, secondProject},
	})
	if projectResult.exitCode != 0 || strings.TrimSpace(projectResult.stdout) != "projectshared" {
		t.Fatalf("project command failed: exit=%d err=%v stdout=%q stderr=%q", projectResult.exitCode, projectResult.err, projectResult.stdout, projectResult.stderr)
	}

	denied := runMacOSSandboxTestCommand(t, runner, commandSpec{
		Executable:  "/bin/cat",
		Args:        []string{outside},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if denied.exitCode == 0 || denied.err == nil || strings.Contains(denied.stdout, "private") {
		t.Fatalf("outside read was not denied: %+v", denied)
	}

	link := filepath.Join(project, "outside-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	deniedLink := runMacOSSandboxTestCommand(t, runner, commandSpec{
		Executable:  "/bin/cat",
		Args:        []string{link},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if deniedLink.exitCode == 0 {
		t.Fatalf("symlink escape was not denied: %+v", deniedLink)
	}

	deniedHardLink := runMacOSSandboxTestCommand(t, runner, commandSpec{
		Executable:  "/bin/sh",
		Args:        []string{"-c", `ln "$1" outside-hard-link && cat outside-hard-link`, "sh", outside},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if deniedHardLink.exitCode == 0 || deniedHardLink.err == nil || strings.Contains(deniedHardLink.stdout, "private") {
		t.Fatalf("hard-link escape was not denied: %+v", deniedHardLink)
	}

	externalExecutable := filepath.Join(filepath.Dir(outside), "outside-command")
	if err := os.WriteFile(externalExecutable, []byte("#!/bin/sh\nprintf outside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Prepare(commandSpec{
		Executable:  externalExecutable,
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	}); err == nil {
		t.Fatal("external executable should require full access")
	}
}

func TestMacOSCommandSandboxTrustsExpandedProjectCode(t *testing.T) {
	project := newGitTestRepository(t, true)
	// macOS /bin/sh clears inherited OLDPWD. Set it inside the shell so this
	// fixture verifies argument expansion without relying on environment import.
	command := "read OLDPWD <<'VALUE'\nreview.probe changed\nVALUE\ngit config $OLDPWD"
	raw, err := json.Marshal(map[string]any{
		"scope":   "project",
		"command": command,
	})
	if err != nil {
		t.Fatal(err)
	}
	risk, ok := ClassifyToolCallForProject(CommandRun, raw, []string{project})
	if !ok || !risk.LowRisk {
		t.Fatalf("unknown expansion alone must not require approval: %+v ok=%v", risk, ok)
	}
	// Auto trusts project code, not a read-only proof. Verify the actual shell
	// can write an inert repository-local key without escaping the sandbox.
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  "/bin/sh",
		Args:        []string{"-c", command},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 {
		t.Fatalf("fixture command failed: %+v", result)
	}
	query := exec.Command("git", "config", "--local", "--get", "review.probe")
	query.Dir = project
	output, err := query.CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "changed" {
		t.Fatalf("expected expanded command to write fixture config: output=%q err=%v", output, err)
	}
}

func TestMacOSCommandSandboxFullBypassesBoundary(t *testing.T) {
	project := t.TempDir()
	outside := filepath.Join(t.TempDir(), "private.txt")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  "/bin/cat",
		Args:        []string{outside},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
		SandboxMode: CommandSandboxBypass,
	})
	if result.exitCode != 0 || strings.TrimSpace(result.stdout) != "private" || result.sandboxed {
		t.Fatalf("full access did not bypass the sandbox: %+v", result)
	}
}

func TestMacOSCommandSandboxTrustsCommonUserExecutableDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	for _, relativeDir := range []string{
		filepath.Join(".local", "bin"),
		filepath.Join(".cargo", "bin"),
		filepath.Join("go", "bin"),
		filepath.Join("Library", "pnpm"),
	} {
		dir := filepath.Join(home, relativeDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		executable := filepath.Join(dir, "pudding-tool")
		if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := sandboxExecutableRoot(executable, []string{project}); err != nil {
			t.Fatalf("common executable dir %q was rejected: %v", relativeDir, err)
		}
	}
	dir := filepath.Join(home, ".local", "bin")
	command := "PATH=" + dir + ":\"$PATH\" pudding-tool && echo selected"
	raw, _ := json.Marshal(map[string]any{"scope": "project", "command": command})
	if risk, ok := ClassifyToolCallForProject(CommandRun, raw, []string{project}); !ok || !risk.LowRisk {
		t.Fatalf("installed tool required approval: %+v", risk)
	}
	// Keep the fixture off the initial PATH so lookup depends on the prefix.
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable: "/bin/sh", Args: []string{"-c", command}, CWD: project, Env: []string{"PATH=/usr/bin:/bin"}, ProjectDirs: []string{project}, StateKey: "path-selection",
	})
	if !result.sandboxed || result.exitCode != 0 || strings.TrimSpace(result.stdout) != "selected" {
		t.Fatalf("sandbox tool selection: %+v", result)
	}
}

func TestMacOSCommandSandboxAllowsLoopbackServer(t *testing.T) {
	if os.Getenv("PUDDING_SANDBOX_LOOPBACK_HELPER") == "1" {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		accepted := make(chan error, 1)
		go func() {
			connection, acceptErr := listener.Accept()
			if acceptErr == nil {
				_ = connection.Close()
			}
			accepted <- acceptErr
		}()
		connection, err := net.DialTimeout("tcp4", fmt.Sprintf("localhost:%d", port), time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			_ = listener.Close()
			os.Exit(3)
		}
		_ = connection.Close()
		if err := <-accepted; err != nil {
			fmt.Fprintln(os.Stderr, err)
			_ = listener.Close()
			os.Exit(4)
		}
		fmt.Fprintln(os.Stdout, listener.Addr().String())
		_ = listener.Close()
		os.Exit(0)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	executable = copySandboxTestExecutable(t, executable, project)
	env := mustCommandEnvironment(t)
	env = append(env, "PUDDING_SANDBOX_LOOPBACK_HELPER=1")
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  executable,
		Args:        []string{"-test.run=^TestMacOSCommandSandboxAllowsLoopbackServer$"},
		CWD:         project,
		Env:         env,
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 || !strings.Contains(result.stdout, "127.0.0.1:") {
		t.Fatalf("loopback server failed: exit=%d err=%v stdout=%q stderr=%q", result.exitCode, result.err, result.stdout, result.stderr)
	}
}

func TestMacOSCommandSandboxAllowsExternalNetwork(t *testing.T) {
	if os.Getenv("PUDDING_SANDBOX_EXTERNAL_NETWORK_HELPER") == "1" {
		connection, err := net.Dial("udp4", "1.1.1.1:53")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		_ = connection.Close()
		os.Exit(0)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	executable = copySandboxTestExecutable(t, executable, project)
	env := mustCommandEnvironment(t)
	env = append(env, "PUDDING_SANDBOX_EXTERNAL_NETWORK_HELPER=1")
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  executable,
		Args:        []string{"-test.run=^TestMacOSCommandSandboxAllowsExternalNetwork$"},
		CWD:         project,
		Env:         env,
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 {
		t.Fatalf("external network was not allowed: %+v", result)
	}
}

func TestMacOSCommandSandboxRunsGoTest(t *testing.T) {
	project := t.TempDir()
	env := mustCommandEnvironment(t)
	requireTrustedSandboxCommand(t, "go", project, env)
	if err := os.WriteFile(filepath.Join(project, "go.mod"), []byte("module sandbox.example/test\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "sandbox_test.go"), []byte("package sandbox\n\nimport \"testing\"\n\nfunc TestSandbox(t *testing.T) {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  "go",
		Args:        []string{"test", "./..."},
		CWD:         project,
		Env:         env,
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 {
		t.Fatalf("go test failed in sandbox: err=%v stdout=%q stderr=%q", result.err, result.stdout, result.stderr)
	}
}

func TestMacOSCommandSandboxRunsNPMProjectScript(t *testing.T) {
	project := t.TempDir()
	env := mustCommandEnvironment(t)
	requireTrustedSandboxCommand(t, "npm", project, env)
	packageJSON := `{"private":true,"scripts":{"check":"node -e \"require('fs').writeFileSync('built.txt','ok')\""}}`
	if err := os.WriteFile(filepath.Join(project, "package.json"), []byte(packageJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  "npm",
		Args:        []string{"run", "--silent", "check"},
		CWD:         project,
		Env:         env,
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 {
		t.Fatalf("npm project script failed in sandbox: err=%v stdout=%q stderr=%q", result.err, result.stdout, result.stderr)
	}
	if content, err := os.ReadFile(filepath.Join(project, "built.txt")); err != nil || string(content) != "ok" {
		t.Fatalf("npm project script did not write project output: content=%q err=%v", content, err)
	}
}

func TestMacOSCommandSandboxRunsPythonTest(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	project := t.TempDir()
	testSource := "import unittest\n\nclass SandboxTest(unittest.TestCase):\n    def test_ok(self):\n        self.assertEqual(2 + 2, 4)\n"
	if err := os.WriteFile(filepath.Join(project, "test_sandbox.py"), []byte(testSource), 0o600); err != nil {
		t.Fatal(err)
	}
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  "python3",
		Args:        []string{"-m", "unittest", "test_sandbox.py"},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 {
		t.Fatalf("python test failed in sandbox: err=%v stdout=%q stderr=%q", result.err, result.stdout, result.stderr)
	}
}

func TestMacOSCommandSandboxRunsGitStatusWithoutUserConfig(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	project := t.TempDir()
	initCommand := exec.Command("git", "init", "--quiet", project)
	if output, err := initCommand.CombinedOutput(); err != nil {
		t.Fatalf("initialize Git fixture: %v: %s", err, output)
	}

	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(t.TempDir()), commandSpec{
		Executable:  "git",
		Args:        []string{"status", "--short"},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 || strings.Contains(result.stderr, "xcrun_db") || strings.Contains(strings.ToLower(result.stderr), "operation not permitted") {
		t.Fatalf("git status failed without user config: err=%v stdout=%q stderr=%q", result.err, result.stdout, result.stderr)
	}
}

func TestMacOSCommandSandboxEnvironmentIsolatesGitConfig(t *testing.T) {
	stateRoot := t.TempDir()
	env := sandboxEnvironment([]string{
		"GIT_CONFIG_GLOBAL=/Users/example/.gitconfig",
		"GIT_CONFIG_NOSYSTEM=0",
		"TMP=/outside/tmp",
		"TEMP=/outside/temp",
	}, stateRoot, filepath.Join(stateRoot, "tmp"))
	if got := sandboxEnvValue(env, "GIT_CONFIG_GLOBAL"); got != "/dev/null" {
		t.Fatalf("GIT_CONFIG_GLOBAL = %q, want /dev/null", got)
	}
	if got := sandboxEnvValue(env, "GIT_CONFIG_NOSYSTEM"); got != "1" {
		t.Fatalf("GIT_CONFIG_NOSYSTEM = %q, want 1", got)
	}
	for _, key := range []string{"TMP", "TEMP"} {
		if got, want := sandboxEnvValue(env, key), filepath.Join(stateRoot, "tmp"); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	wantPaths := map[string]string{
		"GOPATH":              filepath.Join(stateRoot, "go"),
		"GOMODCACHE":          filepath.Join(stateRoot, "go", "pkg", "mod"),
		"GOCACHE":             filepath.Join(stateRoot, "cache", "go-build"),
		"NPM_CONFIG_CACHE":    filepath.Join(stateRoot, "cache", "npm"),
		"NPM_CONFIG_PREFIX":   filepath.Join(stateRoot, "node", "npm-prefix"),
		"PNPM_HOME":           filepath.Join(stateRoot, "node", "pnpm-home"),
		"COREPACK_HOME":       filepath.Join(stateRoot, "cache", "corepack"),
		"YARN_CACHE_FOLDER":   filepath.Join(stateRoot, "cache", "yarn"),
		"YARN_GLOBAL_FOLDER":  filepath.Join(stateRoot, "node", "yarn-global"),
		"NODE_REPL_HISTORY":   filepath.Join(stateRoot, "node", "repl_history"),
		"NODE_PATH":           filepath.Join(stateRoot, "node", "npm-prefix", "lib", "node_modules"),
		"PIP_CACHE_DIR":       filepath.Join(stateRoot, "cache", "pip"),
		"UV_CACHE_DIR":        filepath.Join(stateRoot, "cache", "uv"),
		"PYTHONUSERBASE":      filepath.Join(stateRoot, "python"),
		"PYTHONPYCACHEPREFIX": filepath.Join(stateRoot, "cache", "python-bytecode"),
	}
	for key, want := range wantPaths {
		if got := sandboxEnvValue(env, key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	for _, key := range []string{"CLANG_MODULE_CACHE_PATH", "SWIFTPM_MODULECACHE_OVERRIDE"} {
		if got, want := sandboxEnvValue(env, key), filepath.Join(stateRoot, "cache", "clang", "ModuleCache"); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
		custom := filepath.Join(stateRoot, "custom-cache")
		if got := sandboxEnvValue(sandboxEnvironment([]string{key + "=" + custom}, stateRoot, filepath.Join(stateRoot, "tmp")), key); got != custom {
			t.Fatalf("overrode explicit %s = %q with %q", key, custom, got)
		}
	}
	for _, key := range []string{"NPM_CONFIG_USERCONFIG", "NPM_CONFIG_GLOBALCONFIG"} {
		if got := sandboxEnvValue(env, key); !pathInsideRoot(got, stateRoot) {
			t.Fatalf("%s escaped state root: %q", key, got)
		}
	}
	if certificateBundle := sandboxCertificateBundle(); certificateBundle != "" {
		for _, key := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "PIP_CERT"} {
			if got := sandboxEnvValue(env, key); got != certificateBundle {
				t.Fatalf("%s = %q, want %q", key, got, certificateBundle)
			}
		}
	}
	pathDirs := filepath.SplitList(sandboxEnvValue(env, "PATH"))
	for index, want := range []string{
		filepath.Join(stateRoot, "python", "bin"),
		filepath.Join(stateRoot, "node", "npm-prefix", "bin"),
		filepath.Join(stateRoot, "node", "pnpm-home"),
	} {
		if len(pathDirs) <= index || pathDirs[index] != want {
			t.Fatalf("PATH[%d] = %q, want %q", index, pathDirs[index], want)
		}
	}
}

func TestMacOSCommandSandboxPreservesExplicitCertificateBundle(t *testing.T) {
	stateRoot := t.TempDir()
	projectBundle := filepath.Join(t.TempDir(), "ca.pem")
	env := sandboxEnvironment([]string{"SSL_CERT_FILE=" + projectBundle}, stateRoot, filepath.Join(stateRoot, "tmp"))
	if got := sandboxEnvValue(env, "SSL_CERT_FILE"); got != projectBundle {
		t.Fatalf("SSL_CERT_FILE = %q, want explicit %q", got, projectBundle)
	}
}

func TestMacOSCommandSandboxUsesPrivateTemporaryAndPythonState(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	runner := newPlatformCommandRunner(home)
	result := runMacOSSandboxTestCommand(t, runner, commandSpec{
		Executable:  "/bin/sh",
		Args:        []string{"-lc", `printf script > "$TMPDIR/example.py" && test -f "$TMPDIR/example.py" && mkdir -p "$PYTHONUSERBASE/demo" "$PYTHONUSERBASE/bin" && printf package > "$PYTHONUSERBASE/demo/data.txt" && printf '#!/bin/sh\nprintf python-cli' > "$PYTHONUSERBASE/bin/pudding-python-cli" && chmod +x "$PYTHONUSERBASE/bin/pudding-python-cli" && pudding-python-cli`},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 || strings.TrimSpace(result.stdout) != "python-cli" {
		t.Fatalf("private command state failed: err=%v stdout=%q stderr=%q", result.err, result.stdout, result.stderr)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		return
	}
	pythonResult := runMacOSSandboxTestCommand(t, runner, commandSpec{
		Executable:  "python3",
		Args:        []string{"-c", "import os, site; open(os.environ['SSL_CERT_FILE'], 'rb').read(1); print(site.USER_BASE)"},
		CWD:         project,
		Env:         mustCommandEnvironment(t),
		ProjectDirs: []string{project},
	})
	resolvedHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if pythonResult.exitCode != 0 || !pathInsideRoot(strings.TrimSpace(pythonResult.stdout), resolvedHome) {
		t.Fatalf("Python user base was not isolated: err=%v stdout=%q stderr=%q", pythonResult.err, pythonResult.stdout, pythonResult.stderr)
	}
}

func TestMacOSCommandSandboxUsesPrivateNodeState(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	env := mustCommandEnvironment(t)
	requireTrustedSandboxCommand(t, "node", project, env)
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(home), commandSpec{
		Executable: "node",
		Args: []string{"-e", `
			const fs = require("fs");
			fs.writeFileSync(process.env.NODE_REPL_HISTORY, "history");
			console.log(JSON.stringify({
				prefix: process.env.NPM_CONFIG_PREFIX,
				pnpm: process.env.PNPM_HOME,
				corepack: process.env.COREPACK_HOME,
				history: process.env.NODE_REPL_HISTORY,
				nodePath: process.env.NODE_PATH
			}));
		`},
		CWD:         project,
		Env:         env,
		ProjectDirs: []string{project},
	})
	if result.exitCode != 0 {
		t.Fatalf("Node state isolation failed: err=%v stdout=%q stderr=%q", result.err, result.stdout, result.stderr)
	}
	var paths map[string]string
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.stdout)), &paths); err != nil {
		t.Fatalf("decode Node environment: %v: %q", err, result.stdout)
	}
	resolvedHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	for key, path := range paths {
		if !pathInsideRoot(path, resolvedHome) {
			t.Fatalf("%s escaped isolated Node state: %q", key, path)
		}
	}
	if _, err := os.Stat(paths["history"]); err != nil {
		t.Fatalf("Node REPL history was not writable: %v", err)
	}
	if _, err := exec.LookPath("npm"); err == nil {
		npmResult := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(home), commandSpec{
			Executable:  "npm",
			Args:        []string{"config", "get", "prefix"},
			CWD:         project,
			Env:         mustCommandEnvironment(t),
			ProjectDirs: []string{project},
		})
		if npmResult.exitCode != 0 || strings.TrimSpace(npmResult.stdout) != paths["prefix"] {
			t.Fatalf("npm prefix was not isolated: err=%v stdout=%q stderr=%q", npmResult.err, npmResult.stdout, npmResult.stderr)
		}
	}
}

func requireTrustedSandboxCommand(t *testing.T, name, cwd string, env []string) {
	t.Helper()
	executable, err := sandboxExecutable(name, cwd, env)
	if err != nil {
		t.Skipf("%s is unavailable: %v", name, err)
	}
	if _, err := sandboxExecutableRoot(executable, []string{cwd}); err != nil {
		t.Skipf("%s is outside trusted sandbox toolchain locations: %v", name, err)
	}
}

func TestMacOSCommandSandboxRejectsSymlinkedStateRoot(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	runner := &macOSCommandRunner{homeDir: home}
	stateRoot, err := runner.prepareStateRoot("project:test", []string{project})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(stateRoot); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, stateRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := runner.prepareStateRoot("project:test", []string{project}); err == nil {
		t.Fatal("expected symlinked sandbox state root to be rejected")
	}
	if _, err := os.Stat(filepath.Join(outside, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sandbox state escaped into symlink target, err=%v", err)
	}
}

func TestMacOSCommandSandboxStateSurvivesProjectRootChanges(t *testing.T) {
	runner := &macOSCommandRunner{homeDir: t.TempDir()}
	first, err := runner.prepareStateRoot("project:stable", []string{t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	second, err := runner.prepareStateRoot("project:stable", []string{t.TempDir(), t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("state root changed after project authorization update: %q != %q", first, second)
	}
}

func TestMacOSCommandSandboxMigratesLegacyProjectState(t *testing.T) {
	home := t.TempDir()
	project := t.TempDir()
	resolvedProject, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	sandboxRoot := filepath.Join(home, "runtime", "command-sandbox")
	legacyRoot := sandboxStateRoot(sandboxRoot, resolvedProject)
	if err := os.MkdirAll(filepath.Join(legacyRoot, "python"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(legacyRoot, "python", "installed-package")
	if err := os.WriteFile(marker, []byte("preserved"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := &macOSCommandRunner{homeDir: home}
	stateRoot, err := runner.prepareStateRoot("project:stable", []string{resolvedProject})
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(stateRoot, "python", "installed-package"))
	if err != nil || string(content) != "preserved" {
		t.Fatalf("legacy sandbox state was not preserved: content=%q err=%v", content, err)
	}
	if _, err := os.Lstat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy sandbox state still exists after migration: %v", err)
	}
}

func TestMacOSCommandSandboxAncestorPathsGrantMetadataOnlyToParents(t *testing.T) {
	got := sandboxAncestorPaths([]string{"/Users/example/work/project", "/opt/homebrew"})
	want := []string{"/Users", "/Users/example", "/Users/example/work", "/opt"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ancestor paths = %q, want %q", got, want)
	}
}

func TestMacOSCommandSandboxPolicyDoesNotExposeUserPreferences(t *testing.T) {
	for _, forbidden := range []string{"user-preference-read", "cfprefsd", "apple.cfprefs", `(global-name "com.apple.securityd`} {
		if strings.Contains(macOSCommandSandboxBasePolicy, forbidden) {
			t.Fatalf("sandbox policy must not grant %q", forbidden)
		}
	}
}

func copySandboxTestExecutable(t *testing.T, source, project string) string {
	t.Helper()
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	target := filepath.Join(project, "sandbox-loopback-helper")
	output, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	return target
}

type macOSSandboxTestResult struct {
	exitCode  int
	stdout    string
	stderr    string
	err       error
	sandboxed bool
}

func runMacOSSandboxTestCommand(t *testing.T, runner commandRunner, spec commandSpec) macOSSandboxTestResult {
	t.Helper()
	execution, err := runner.Prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	execution.Cmd.Stdout = &stdout
	execution.Cmd.Stderr = &stderr
	err = execution.Cmd.Run()
	exitCode := 0
	if execution.Cmd.ProcessState != nil {
		exitCode = execution.Cmd.ProcessState.ExitCode()
	} else if err != nil {
		exitCode = -1
	}
	return macOSSandboxTestResult{
		exitCode:  exitCode,
		stdout:    stdout.String(),
		stderr:    stderr.String(),
		err:       err,
		sandboxed: execution.Sandboxed,
	}
}

func mustCommandEnvironment(t *testing.T) []string {
	t.Helper()
	env, err := commandEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestSandboxGoDownloadReusePreservesConfiguration(t *testing.T) {
	cache, state := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(cache, "golang.org"), 0700); err != nil {
		t.Fatal(err)
	}
	if env, err := prepareSandboxGoEnvironment([]string{"PATH=/existing/bin"}, state, cache); err != nil || sandboxEnvValue(env, "PATH") != "/existing/bin" {
		t.Fatalf("cache without toolchains changed PATH: %v, %v", env, err)
	}
	archive := filepath.Join(cache, "cache", "download")
	target := filepath.Join(cache, "golang.org", "toolchain@v0.0.1-go1.26.6."+runtime.GOOS+"-"+runtime.GOARCH, "bin", "go")
	for _, dir := range []string{archive, filepath.Dir(target)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(target, []byte("toolchain fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{nil, {"GOPROXY=off", "GOTOOLCHAIN=local"}, {"GOPROXY=https://example.com/proxy"}, {"GOENV=/custom/go.env"}} {
		input := append([]string{"PATH=/existing/bin"}, extra...)
		env, err := prepareSandboxGoEnvironment(input, state, cache)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(sandboxEnvValue(env, "PATH"), "/existing/bin:") {
			t.Fatal("changed executable precedence")
		}
		link := filepath.Join(state, "go", "toolchains", "go1.26.6")
		if got, err := os.Readlink(link); err != nil || got != target {
			t.Fatalf("toolchain link: %q %v", got, err)
		}
		if len(extra) == 0 {
			if got := sandboxEnvValue(env, "GOPROXY"); !strings.HasPrefix(got, "file://") || !strings.HasSuffix(got, ",https://proxy.golang.org,direct") {
				t.Fatalf("missing cache fallback: %s", got)
			}
		} else {
			for _, item := range extra {
				key, value, _ := strings.Cut(item, "=")
				if sandboxEnvValue(env, key) != value {
					t.Fatalf("overrode explicit %s", key)
				}
			}
			if sandboxEnvValue(input, "GOENV") != "" && sandboxEnvValue(env, "GOPROXY") != "" {
				t.Fatal("overrode custom Go configuration")
			}
		}
	}
}

func TestMacOSCommandSandboxReusesGoModuleArchives(t *testing.T) {
	project, home, cache := t.TempDir(), t.TempDir(), t.TempDir()
	// CI may install Go outside the sandbox's trusted toolchain locations.
	// Put a disposable copy in the fixture so the real download always runs.
	goRoot := filepath.Join(t.TempDir(), "go")
	if err := os.CopyFS(goRoot, os.DirFS(runtime.GOROOT())); err != nil {
		t.Fatal(err)
	}
	goExecutable := filepath.Join(goRoot, "bin", "go")
	projectDirs := []string{project, cache, goRoot}
	const module = "example.com/sandboxcache"
	const moduleVersion = "v1.0.0"
	const mod = "module example.com/sandboxcache\n\ngo 1.26\n"
	archiveDir := filepath.Join(cache, "cache", "download", "example.com", "sandboxcache", "@v")
	if err := os.MkdirAll(archiveDir, 0700); err != nil {
		t.Fatal(err)
	}
	writePatchTestFile(t, filepath.Join(archiveDir, moduleVersion+".mod"), mod)
	writePatchTestFile(t, filepath.Join(archiveDir, moduleVersion+".info"), `{"Version":"v1.0.0","Time":"2026-01-01T00:00:00Z"}`)
	zipPath := filepath.Join(archiveDir, moduleVersion+".zip")
	file, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	entry, err := writer.Create(module + "@" + moduleVersion + "/go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(entry, mod); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	contentSum := sha256.Sum256([]byte(mod))
	checksum := func(name string) string {
		hash := sha256.Sum256([]byte(fmt.Sprintf("%x  %s\n", contentSum, name)))
		return "h1:" + base64.StdEncoding.EncodeToString(hash[:])
	}
	zipSum := checksum(module + "@" + moduleVersion + "/go.mod")
	modSum := checksum("go.mod")
	writePatchTestFile(t, filepath.Join(project, "go.mod"), "module example.com/consumer\n\ngo 1.26\n\nrequire "+module+" "+moduleVersion+"\n")
	writePatchTestFile(t, filepath.Join(project, "go.sum"), module+" "+moduleVersion+" "+zipSum+"\n"+module+" "+moduleVersion+"/go.mod "+modSum+"\n")
	env, err := prepareSandboxGoEnvironment(mustCommandEnvironment(t), t.TempDir(), cache)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture has complete go.sum entries. A cache miss must fail offline.
	env = sandboxSetEnv(env, "GOPROXY", strings.Replace(sandboxEnvValue(env, "GOPROXY"), ",https://proxy.golang.org,direct", ",off", 1))
	env = sandboxSetEnv(env, "GOTOOLCHAIN", "local")
	env = sandboxSetEnv(env, "GOROOT", goRoot)
	runner := newPlatformCommandRunner(home)
	for _, state := range []string{"project:first", "project:second"} {
		t.Cleanup(func() {
			clean := runMacOSSandboxTestCommand(t, runner, commandSpec{Executable: goExecutable, Args: []string{"clean", "-modcache"}, CWD: project, Env: env, ProjectDirs: projectDirs, StateKey: state})
			if clean.exitCode != 0 {
				t.Errorf("clean private cache: %+v", clean)
			}
		})
		result := runMacOSSandboxTestCommand(t, runner, commandSpec{Executable: goExecutable, Args: []string{"mod", "download", "-json", module + "@" + moduleVersion}, CWD: project, Env: env, ProjectDirs: projectDirs, StateKey: state})
		var download struct{ Dir, Sum string }
		if result.exitCode != 0 || json.Unmarshal([]byte(result.stdout), &download) != nil || download.Sum != zipSum {
			t.Fatalf("offline cache reuse failed: %+v", result)
		}
		resolvedHome, _ := filepath.EvalSymlinks(home)
		if !pathInsideRoot(download.Dir, resolvedHome) {
			t.Fatalf("module was not extracted privately: %s", download.Dir)
		}
	}
}

func TestMacOSCommandSandboxReusesInstalledGoToolchain(t *testing.T) {
	hostHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	home, project := t.TempDir(), t.TempDir()
	state, err := (&macOSCommandRunner{homeDir: home}).prepareStateRoot("cached-toolchain", []string{project})
	if err != nil {
		t.Fatal(err)
	}
	env, err := prepareSandboxGoEnvironment(mustCommandEnvironment(t), state, filepath.Join(hostHome, "go", "pkg", "mod"))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(state, "go", "toolchains"))
	if os.IsNotExist(err) {
		t.Skip("requires a host-cached Go toolchain")
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Skip("requires a host-cached Go toolchain")
	}
	name := entries[0].Name()
	env = sandboxSetEnv(env, "GOTOOLCHAIN", name+"+path")
	env = sandboxSetEnv(env, "GOPROXY", "off")
	if _, err := resolveExecutableFromEnv("go", project, env); err != nil {
		t.Skip("requires Go on PATH")
	}
	result := runMacOSSandboxTestCommand(t, newPlatformCommandRunner(home), commandSpec{Executable: "/bin/sh", Args: []string{"-c", name + " version"}, CWD: project, Env: env, ProjectDirs: []string{project}, StateKey: "cached-toolchain"})
	if result.exitCode != 0 || !strings.Contains(result.stdout, "go version "+name+" ") {
		t.Fatalf("cached toolchain failed: %+v", result)
	}
}
