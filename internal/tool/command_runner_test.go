package tool

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type recordingCommandRunner struct {
	mu          sync.Mutex
	specs       []commandSpec
	sandboxed   bool
	sandboxKind string
}

func TestCommandEnvironmentIncludesDesktopToolchainPaths(t *testing.T) {
	t.Setenv("PATH", filepath.Join(t.TempDir(), "custom-bin"))
	env, err := commandEnvironment(nil)
	if err != nil {
		t.Fatal(err)
	}
	pathValue := executableEnvValue(env, "PATH")
	parts := filepath.SplitList(pathValue)
	if len(parts) == 0 || parts[0] != os.Getenv("PATH") {
		t.Fatalf("original PATH must remain first: %q", pathValue)
	}
	if runtime.GOOS != "windows" && !slices.Contains(parts, "/usr/local/go/bin") {
		t.Fatalf("PATH is missing the standard Go install directory: %q", pathValue)
	}
	for _, want := range commonExecutableDirs() {
		if !slices.Contains(parts, want) {
			t.Fatalf("PATH %q does not contain %q", pathValue, want)
		}
	}
	if len(parts) != len(slices.Compact(slices.Sorted(slices.Values(parts)))) {
		t.Fatalf("PATH contains duplicate directories: %q", pathValue)
	}
}

func TestDirectCommandRunnerResolvesExecutableFromCommandEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell script")
	}
	binDir := t.TempDir()
	executable := filepath.Join(binDir, "pudding-path-fixture")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf resolved"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	env, err := commandEnvironment(map[string]string{"PATH": binDir})
	if err != nil {
		t.Fatal(err)
	}
	execution, err := newDirectCommandRunner().Prepare(commandSpec{
		Executable: "pudding-path-fixture",
		CWD:        t.TempDir(),
		Env:        env,
	})
	if err != nil {
		t.Fatal(err)
	}
	output, err := execution.Cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(output) != "resolved" {
		t.Fatalf("output = %q, want resolved", output)
	}
}

func TestResolveExecutableFromEnvDoesNotFallBackToProcessPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX executable")
	}
	processBin := t.TempDir()
	executable := filepath.Join(processBin, "pudding-process-path-fixture")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", processBin)

	if _, err := resolveExecutableFromEnv("pudding-process-path-fixture", t.TempDir(), []string{"PATH=" + t.TempDir()}); err == nil {
		t.Fatal("expected supplied command environment to exclude the process PATH")
	}
}

func TestCompareVersionNamesUsesNumericOrder(t *testing.T) {
	if compareVersionNames("v20.18.0", "v9.22.1") <= 0 {
		t.Fatal("expected Node 20 to sort before Node 9")
	}
	if compareVersionNames("v20.10.0", "v20.9.0") <= 0 {
		t.Fatal("expected Node 20.10 to sort before Node 20.9")
	}
}

func (r *recordingCommandRunner) Prepare(spec commandSpec) (*commandExecution, error) {
	r.mu.Lock()
	r.specs = append(r.specs, commandSpec{
		SessionID:   spec.SessionID,
		Executable:  spec.Executable,
		Args:        append([]string(nil), spec.Args...),
		CWD:         spec.CWD,
		Env:         append([]string(nil), spec.Env...),
		ProjectDirs: append([]string(nil), spec.ProjectDirs...),
		SandboxMode: spec.SandboxMode,
		StateKey:    spec.StateKey,
	})
	r.mu.Unlock()
	execution, err := newDirectCommandRunner().Prepare(spec)
	if execution != nil {
		execution.Sandboxed = r.sandboxed
		execution.SandboxKind = r.sandboxKind
	}
	return execution, err
}

func TestHostProcessQueryOnlyAllowsSingleProcessMetadata(t *testing.T) {
	const query = "ps -p 42 -o pid=,ppid=,lstart=,etime=,stat=,ucomm="
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{query, true},
		{"/bin/ps -p 42 -o pid,etime", true},
		{"./ps -p 42 -o pid", false},
		{"ps -p 42 -o pid=,ppid=,lstart=,etime=,stat=,command=", false},
		{"ps -p 42 -o args", false},
		{"ps -p 42 -o env", false},
		{"ps -p 42 -o pid=label", false},
		{"ps -p 0 -o pid", false},
		{"ps -p 42,43 -o pid", false},
		{"ps -p $PID -o pid", false},
		{"ps -p $(id) -o pid", false},
		{"ps aux", false},
		{"env " + query, false},
		{"LANG=C " + query, false},
		{query + " && lsof -a -p 42 -d txt -Fni", false},
		{query + " | sh", false},
		{query + " > temp", false},
		{query + "\nkill 42", false},
		{"python3 -c 'print(1)'", false},
		{"swift test", false},
	} {
		raw, _ := json.Marshal(commandRunArgs{Scope: "project", Execution: CommandExecutionHost, HostAccessReason: "check process", Command: tc.cmd})
		risk, ok := ClassifyToolCall(CommandRun, raw)
		if !ok || risk.LowRisk || risk.AutoHostQuery != (runtime.GOOS == "darwin" && tc.want) {
			t.Errorf("%q: classified=%v, lowRisk=%v, eligible=%v", tc.cmd, ok, risk.LowRisk, risk.AutoHostQuery)
		}
	}
	for _, modify := range []func(*commandRunArgs){
		func(a *commandRunArgs) { a.Env = map[string]string{"PATH": "."} },
		func(a *commandRunArgs) { a.MutationPaths = []string{"file"} },
		func(a *commandRunArgs) { a.Background = true },
		func(a *commandRunArgs) { a.Execution = CommandExecutionSandbox; a.HostAccessReason = "" },
	} {
		args := commandRunArgs{Scope: "project", Execution: CommandExecutionHost, HostAccessReason: "check process", Command: query}
		modify(&args)
		raw, _ := json.Marshal(args)
		if risk, _ := ClassifyToolCall(CommandRun, raw); risk.AutoHostQuery {
			t.Errorf("unexpected auto approval for %s", raw)
		}
	}
}

func TestHostProcessQueryLaunchesPinnedBinary(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS system ps")
	}
	runner := NewBuiltinRunner()
	defer runner.Close()
	recording := &recordingCommandRunner{}
	runner.setCommandRunner(recording)
	pid := strconv.Itoa(os.Getpid())
	raw, _ := json.Marshal(commandRunArgs{Scope: "project", Command: "ps -p " + pid + " -o pid=,ppid=,lstart=,etime=,stat=,ucomm=", Execution: CommandExecutionHost, HostAccessReason: "check process"})
	call := Call{Name: CommandRun, Args: raw, CommandSandbox: CommandSandboxHostQuery, ProjectDirs: []string{t.TempDir()}}
	result := runner.Call(context.Background(), call)
	var reply struct {
		Stdout, Shell string
		ExitCode      int
	}
	if !result.Ok || json.Unmarshal([]byte(result.Content), &reply) != nil || reply.ExitCode != 0 || reply.Shell != "direct" || !strings.HasPrefix(strings.TrimSpace(reply.Stdout), pid+" ") {
		t.Fatalf("unexpected direct query result: %s", result.Content)
	}
	specs := recording.snapshot()
	if len(specs) != 1 || specs[0].Executable != "/bin/ps" || !slices.Equal(specs[0].Args, []string{"-p", pid, "-o", "pid=,ppid=,lstart=,etime=,stat=,ucomm="}) || !slices.Equal(specs[0].Env, []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}) {
		t.Fatalf("unexpected host launch: %+v", specs)
	}
	call.Args = json.RawMessage(`{"scope":"project","command":"ps -p 42 -o args","execution":"host","host_access_reason":"check"}`)
	if res := runner.Call(context.Background(), call); res.Ok || len(recording.snapshot()) != 1 {
		t.Fatal("invalid host query reached the runner")
	}
}

func TestCommandResultsExposeSandboxMetadata(t *testing.T) {
	runner := NewBuiltinRunner()
	defer runner.Close()
	runner.setCommandRunner(&recordingCommandRunner{sandboxed: true, sandboxKind: "test-sandbox"})
	root := t.TempDir()

	raw, _ := json.Marshal(map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("sandbox-denied"),
	})
	foreground := runner.Call(context.Background(), Call{
		CallID:      "call_sandbox_metadata",
		Name:        CommandRun,
		Args:        raw,
		ProjectDirs: []string{root},
	})
	payload := decodeCommandPayload(t, foreground)
	if payload.Execution != "sandbox" || payload.SandboxKind != "test-sandbox" || !payload.SandboxDenied || payload.Reason != "non_zero_exit" {
		t.Fatalf("foreground sandbox metadata missing: %+v", payload)
	}

	background := backgroundToolCall(runner, "sess_sandbox_metadata", root, CommandRun, map[string]any{
		"scope":      "project",
		"command":    commandHelperCommand("sleep", "100"),
		"background": true,
	})
	started := decodeBackgroundProcessPayload(t, background)
	if started.Execution != "sandbox" || started.SandboxKind != "test-sandbox" {
		t.Fatalf("background sandbox metadata missing: %+v", started)
	}

	deniedBackground := backgroundToolCall(runner, "sess_sandbox_metadata", root, CommandRun, map[string]any{
		"scope":      "project",
		"command":    commandHelperCommand("sandbox-denied"),
		"background": true,
	})
	deniedStarted := decodeBackgroundProcessPayload(t, deniedBackground)
	deniedPoll, _ := pollCommandUntilFinished(t, context.Background(), runner, "sess_sandbox_metadata", deniedStarted.ProcessID)
	deniedFinished := decodeBackgroundProcessPayload(t, deniedPoll)
	if deniedFinished.Running || !deniedFinished.SandboxDenied || deniedFinished.Reason != "non_zero_exit" {
		t.Fatalf("background sandbox denial metadata missing: %+v", deniedFinished)
	}
}

func (r *recordingCommandRunner) snapshot() []commandSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]commandSpec(nil), r.specs...)
}

func TestForegroundAndBackgroundCommandsShareRunner(t *testing.T) {
	runner := NewBuiltinRunner()
	t.Cleanup(func() { _ = runner.Close() })
	recording := &recordingCommandRunner{}
	runner.setCommandRunner(recording)
	root := t.TempDir()

	raw, _ := json.Marshal(map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("report"),
	})
	foreground := runner.Call(context.Background(), Call{
		SessionID:   "sess_runner",
		CallID:      "call_foreground_runner",
		Name:        CommandRun,
		Args:        raw,
		ProjectDirs: []string{root},
	})
	if !foreground.Ok {
		t.Fatalf("foreground command failed: %+v", foreground)
	}

	background := backgroundToolCall(runner, "sess_runner", root, CommandRun, map[string]any{
		"scope":      "project",
		"command":    commandHelperCommand("report"),
		"background": true,
	})
	if !background.Ok {
		t.Fatalf("background command failed: %+v", background)
	}

	specs := recording.snapshot()
	if len(specs) != 2 {
		t.Fatalf("shared runner prepared %d commands, want 2", len(specs))
	}
	for _, spec := range specs {
		if spec.SessionID != "sess_runner" {
			t.Fatalf("runner lost session artifact authority: %q", spec.SessionID)
		}
		if len(spec.ProjectDirs) != 1 || spec.ProjectDirs[0] != root {
			t.Fatalf("runner lost project authorization snapshot: %+v", spec.ProjectDirs)
		}
		if spec.SandboxMode != CommandSandboxEnforce {
			t.Fatalf("runner lost sandbox policy snapshot: %q", spec.SandboxMode)
		}
	}
}
