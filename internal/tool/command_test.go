package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type commandPayload struct {
	OK                 bool                `json:"ok"`
	Command            string              `json:"command"`
	Shell              string              `json:"shell"`
	CWD                string              `json:"cwd"`
	ExitCode           int                 `json:"exitCode"`
	Signal             string              `json:"signal"`
	Error              string              `json:"error"`
	Stdout             string              `json:"stdout"`
	Stderr             string              `json:"stderr"`
	StdoutTruncated    bool                `json:"stdoutTruncated"`
	StderrTruncated    bool                `json:"stderrTruncated"`
	TimedOut           bool                `json:"timedOut"`
	Cancelled          bool                `json:"cancelled"`
	Reason             string              `json:"reason"`
	VerificationKind   string              `json:"verificationKind"`
	VerificationStatus string              `json:"verificationStatus"`
	DiagnosticCount    int                 `json:"diagnosticCount"`
	Diagnostics        []commandDiagnostic `json:"diagnostics"`
	Execution          string              `json:"execution"`
	SandboxKind        string              `json:"sandboxKind"`
	SandboxDenied      bool                `json:"sandboxDenied"`
}

func TestCommandRunUsesProjectCWDAndCapturesOutput(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "nested")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	res := commandTestCall(context.Background(), root, map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("report"),
		"cwd":     "nested",
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || !payload.OK || payload.ExitCode != 0 || payload.Execution != "host" {
		t.Fatalf("command should succeed: result=%+v payload=%+v", res, payload)
	}
	if payload.VerificationKind != "" || payload.VerificationStatus != "" {
		t.Fatalf("ordinary command must not be marked as verification: %+v", payload)
	}
	resolvedCWD, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if payload.CWD != resolvedCWD || !strings.Contains(payload.Stdout, resolvedCWD) || !strings.Contains(payload.Stderr, "helper stderr") {
		t.Fatalf("unexpected command output: %+v", payload)
	}
}

func TestCommandRunExecutesShellPipeline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell syntax")
	}
	res := commandTestCall(context.Background(), t.TempDir(), map[string]any{
		"scope":   "project",
		"command": `printf "shell-out" | tr 'a-z' 'A-Z'; printf "shell-err" >&2`,
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || !payload.OK || payload.ExitCode != 0 || payload.Shell != "sh" || payload.Stdout != "SHELL-OUT" || payload.Stderr != "shell-err" {
		t.Fatalf("fixed shell script failed: result=%+v payload=%+v", res, payload)
	}
	if payload.Command == "" || payload.VerificationKind != "" {
		t.Fatalf("command result must preserve the shell command: %+v", payload)
	}
}

func TestCommandInvocationDoesNotUseLoginShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell invocation")
	}
	executable, args, shell, err := NewBuiltinRunner().commandInvocation(context.Background(), Call{}, commandRunArgs{Command: "printf ok"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if executable != "/bin/sh" || shell != "sh" {
		t.Fatalf("unexpected shell invocation: executable=%q shell=%q", executable, shell)
	}
	if len(args) != 2 || args[0] != "-c" || args[1] != "printf ok" {
		t.Fatalf("command must use a non-login shell: %q", args)
	}
}

func TestCommandRunRequiresCommandInput(t *testing.T) {
	root := t.TempDir()
	for _, args := range []map[string]any{
		{"scope": "project"},
		{"scope": "project", "argv": commandHelperArgs("report")},
		{"scope": "project", "script": "printf legacy"},
	} {
		res := commandTestCall(context.Background(), root, args)
		if res.Ok || !strings.Contains(res.Content, "command is required") {
			t.Fatalf("invalid command input must be rejected: args=%+v result=%+v", args, res)
		}
	}
}

func TestCommandRunStreamsStdoutAndStderr(t *testing.T) {
	var mu sync.Mutex
	progress := make([]Progress, 0, 2)
	ctx := WithProgressSink(context.Background(), func(item Progress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
	})
	res := commandTestCall(ctx, t.TempDir(), map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("report"),
	})
	if !res.Ok {
		t.Fatalf("command failed: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	var stdout, stderr string
	for _, item := range progress {
		switch item.Stream {
		case ProgressStdout:
			stdout += item.Content
		case ProgressStderr:
			stderr += item.Content
		}
	}
	if stdout == "" || stderr != "helper stderr" {
		t.Fatalf("missing live command output: %+v", progress)
	}
}

func TestCommandRunRejectsCWDOutsideProject(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	res := commandTestCall(context.Background(), root, map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("report"),
		"cwd":     outside,
	})
	if res.Ok || !strings.Contains(res.Content, `"reason":"path_not_authorized"`) {
		t.Fatalf("outside cwd must be rejected: %+v", res)
	}
}

func TestDecodeCommandExecutionBoundary(t *testing.T) {
	defaultArgs, err := decodeCommandRunArgs(json.RawMessage(`{"scope":"project","command":"go test ./..."}`))
	if err != nil || defaultArgs.Execution != CommandExecutionSandbox {
		t.Fatalf("default execution = %+v, err=%v", defaultArgs, err)
	}
	hostArgs, err := decodeCommandRunArgs(json.RawMessage(`{"scope":"project","command":"brew install jq","execution":"host","host_access_reason":"install a host package"}`))
	if err != nil || hostArgs.Execution != CommandExecutionHost || hostArgs.HostAccessReason == "" {
		t.Fatalf("host execution = %+v, err=%v", hostArgs, err)
	}
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"scope":"project","command":"brew install jq","execution":"host"}`),
		json.RawMessage(`{"scope":"project","command":"go test ./...","host_access_reason":"not needed"}`),
		json.RawMessage(`{"scope":"project","command":"go test ./...","execution":"unknown"}`),
	} {
		if _, err := decodeCommandRunArgs(raw); err == nil {
			t.Fatalf("invalid boundary arguments accepted: %s", raw)
		}
	}
}

func TestCommandRunReturnsExitCode(t *testing.T) {
	res := commandTestCall(context.Background(), t.TempDir(), map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("exit", "7"),
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || !payload.OK || payload.ExitCode != 7 || payload.Reason != "non_zero_exit" || !strings.Contains(payload.Stderr, "exit 7") {
		t.Fatalf("unexpected non-zero result: %+v", payload)
	}
}

func TestCommandRunUsesMinimalEnvironment(t *testing.T) {
	t.Setenv("PUDDING_COMMAND_SECRET", "do-not-inherit")
	res := commandTestCall(context.Background(), t.TempDir(), map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("report-env"),
		"env":     map[string]string{"PUDDING_VISIBLE": "visible"},
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || payload.Stdout != "visible|" {
		t.Fatalf("command environment leaked or custom env missing: %+v", payload)
	}
}

func TestCommandRunExecutesGoTest(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/commandtest\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "command_test.go"), []byte("package commandtest\n\nimport \"testing\"\n\nfunc TestPass(t *testing.T) {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := commandTestCall(context.Background(), root, map[string]any{
		"scope":      "project",
		"command":    "go test -json ./...",
		"timeout_ms": 30000,
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || payload.ExitCode != 0 || !strings.Contains(payload.Stdout, "example.com/commandtest") {
		t.Fatalf("go test command failed: %+v", payload)
	}
	if runtime.GOOS == "windows" {
		if payload.VerificationKind != "" || payload.VerificationStatus != "" || payload.DiagnosticCount != 0 {
			t.Fatalf("PowerShell used POSIX verification analysis: %+v", payload)
		}
		if fields := decodeToolResult(t, res); fields["testExecutionStatus"] != "ran" || fields["testFailureCount"] != float64(0) {
			t.Fatalf("PowerShell lost native Go test evidence: %s", res.Content)
		}
		return
	}
	if payload.VerificationKind != "test" || payload.VerificationStatus != "passed" || payload.DiagnosticCount != 0 {
		t.Fatalf("go test verification metadata missing: %+v", payload)
	}
	t.Run("unmatched filter does not claim tests passed", func(t *testing.T) {
		result := commandTestCall(context.Background(), root, map[string]any{"scope": "project", "command": "go test -json -run '^DoesNotExist$' ./...", "timeout_ms": 30000})
		fields := decodeToolResult(t, result)
		if !result.Ok || fields["exitCode"] != float64(0) || fields["verificationStatus"] != "no_tests" || fields["testExecutionStatus"] != "no_tests" {
			t.Fatalf("unmatched real Go test: %s", result.Content)
		}
	})
	for _, command := range []string{"go test -json=true ./... 1>&2", "go test -json -json=false -v ./..."} {
		t.Run(command, func(t *testing.T) {
			result := commandTestCall(context.Background(), root, map[string]any{"scope": "project", "command": command, "timeout_ms": 30000})
			fields := decodeToolResult(t, result)
			if !result.Ok || fields["exitCode"] != float64(0) || fields["verificationStatus"] != "passed" || fields["testExecutionStatus"] != "ran" {
				t.Fatalf("real Go output mode lost: %s", result.Content)
			}
		})
	}
	t.Run("directory prefix preserves test evidence and source locations", func(t *testing.T) {
		writeCommandTestFile(t, root, "nested/broken_test.go", "package nested\nimport \"testing\"\nfunc TestFails(t *testing.T) { t.Fatal(\"observed failure\") }\n")
		result := commandTestCall(context.Background(), root, map[string]any{"scope": "project", "command": "cd nested && go test -json ./...", "timeout_ms": 30000})
		fields := decodeToolResult(t, result)
		if !result.Ok || fields["exitCode"] == float64(0) || fields["verificationStatus"] != "failed" || fields["testExecutionStatus"] != "ran" {
			t.Fatalf("real chained Go test result: %s", result.Content)
		}
		failures := fields["testFailures"].([]any)
		if len(failures) == 0 || failures[0].(map[string]any)["relativePath"] != "nested/broken_test.go" {
			t.Fatalf("chained Go test lost failure location: %s", result.Content)
		}
	})
}

func TestCommandRunExecutesNodeTestWithPreloadAndStderr(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node with --import support (18.19+)")
	}
	root := t.TempDir()
	writeCommandTestFile(t, root, "preload.mjs", "globalThis.preloaded = true;\n")
	writeCommandTestFile(t, root, "check.test.mjs", "import test from 'node:test';\nimport assert from 'node:assert/strict';\ntest('preload', () => assert.equal(globalThis.preloaded, true));\ntest('known failure', () => assert.fail('observed assertion'));\n")
	invocation := quoteShellArg(node)
	if runtime.GOOS == "windows" {
		invocation = "& " + psQuote(node)
	}
	result := commandTestCall(context.Background(), root, map[string]any{
		"scope": "project", "timeout_ms": 30000,
		"command": invocation + " --import ./preload.mjs --test-reporter tap --test-reporter-destination stderr --test check.test.mjs",
	})
	fields := decodeToolResult(t, result)
	if !result.Ok || fields["exitCode"] != float64(1) || fields["testExecutionStatus"] != "ran" || fields["testFailureCount"] != float64(1) || !strings.Contains(fields["stderr"].(string), "TAP version 13") {
		t.Fatalf("real Node stderr report lost: %s", result.Content)
	}
	if runtime.GOOS == "windows" {
		if fields["verificationKind"] != nil || fields["verificationStatus"] != nil {
			t.Fatalf("PowerShell used POSIX verification analysis: %s", result.Content)
		}
	} else if fields["verificationStatus"] != "failed" {
		t.Fatalf("failed Node test metadata missing: %s", result.Content)
	}
	failure := fields["testFailures"].([]any)[0].(map[string]any)
	if failure["name"] != "known failure" || failure["relativePath"] != "check.test.mjs" {
		t.Fatalf("Node assertion location lost: %+v", failure)
	}
}

func TestCommandRunParsesFailedGoDiagnostics(t *testing.T) {
	root := t.TempDir()
	writeCommandTestFile(t, root, "go.mod", "module example.com/commanddiagnostic\n\ngo 1.24\n")
	writeCommandTestFile(t, root, "broken.go", "package commanddiagnostic\n\nfunc broken() { missingSymbol() }\n")
	res := commandTestCall(context.Background(), root, map[string]any{
		"scope":      "project",
		"command":    "go test ./...",
		"timeout_ms": 30000,
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || payload.ExitCode != 1 || !strings.Contains(payload.Stderr, "missingSymbol") {
		t.Fatalf("failed go test lost native failure output: %+v", payload)
	}
	if runtime.GOOS == "windows" {
		if payload.VerificationKind != "" || payload.VerificationStatus != "" {
			t.Fatalf("PowerShell used POSIX verification analysis: %+v", payload)
		}
	} else if payload.VerificationKind != "test" || payload.VerificationStatus != "failed" {
		t.Fatalf("failed go test metadata missing: %+v", payload)
	}
	if payload.DiagnosticCount != 1 || len(payload.Diagnostics) != 1 {
		t.Fatalf("go diagnostic not parsed: stdout=%q stderr=%q", payload.Stdout, payload.Stderr)
	}
	diagnostic := payload.Diagnostics[0]
	if diagnostic.RelativePath != "broken.go" || diagnostic.Line != 3 || diagnostic.Column != 17 || diagnostic.Severity != "error" || !strings.Contains(diagnostic.Message, "missingSymbol") || !strings.Contains(diagnostic.Excerpt, "func broken") {
		t.Fatalf("unexpected go diagnostic: %+v", diagnostic)
	}
}

func TestParseCommandDiagnosticsSupportsTypeScriptAndESLint(t *testing.T) {
	root := t.TempDir()
	writeCommandTestFile(t, root, "src/app.ts", "const first = 1;\nconst value: string = 2;\nconsole.log(value);\n")
	typescript := parseCommandDiagnostics("src/app.ts(2,7): error TS2322: Type 'number' is not assignable to type 'string'.", "", root, []string{root}, true)
	if len(typescript) != 1 || typescript[0].RelativePath != "src/app.ts" || typescript[0].Line != 2 || typescript[0].Column != 7 || typescript[0].Code != "TS2322" || typescript[0].Source != "typescript" {
		t.Fatalf("unexpected TypeScript diagnostics: %+v", typescript)
	}
	eslintOutput := filepath.Join(root, "src", "app.ts") + "\n  2:7  warning  Unexpected any  @typescript-eslint/no-explicit-any\n"
	eslint := parseCommandDiagnostics(eslintOutput, "", root, []string{root}, false)
	if len(eslint) != 1 || eslint[0].Severity != "warning" || eslint[0].Code != "@typescript-eslint/no-explicit-any" || eslint[0].Source != "eslint" {
		t.Fatalf("unexpected ESLint diagnostics: %+v", eslint)
	}
}

func TestCommandRunTruncatesStdoutAndStderr(t *testing.T) {
	res := commandTestCall(context.Background(), t.TempDir(), map[string]any{
		"scope":   "project",
		"command": commandHelperCommand("flood", strconv.Itoa(commandOutputLimitBytes*2)),
	})
	payload := decodeCommandPayload(t, res)
	if !res.Ok || !payload.StdoutTruncated || !payload.StderrTruncated {
		t.Fatalf("large output must be truncated: %+v", payload)
	}
	if !strings.Contains(payload.Stdout, "output truncated") || !strings.HasPrefix(payload.Stdout, "stdout-head") || !strings.HasSuffix(payload.Stdout, "stdout-tail") {
		t.Fatalf("stdout should preserve head and tail: %q", payload.Stdout)
	}
	if !strings.Contains(payload.Stderr, "output truncated") || !strings.HasPrefix(payload.Stderr, "stderr-head") || !strings.HasSuffix(payload.Stderr, "stderr-tail") {
		t.Fatalf("stderr should preserve head and tail: %q", payload.Stderr)
	}
}

func TestCommandRunTimeoutKillsProcessTree(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "child-finished")
	res := commandTestCall(context.Background(), root, map[string]any{
		"scope":      "project",
		"command":    commandHelperCommand("spawn-child", marker),
		"timeout_ms": 150,
	})
	payload := decodeCommandPayload(t, res)
	if res.Ok || !payload.TimedOut || payload.Reason != "timed_out" {
		t.Fatalf("command should time out: %+v", payload)
	}
	time.Sleep(900 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("child process survived group termination: %v", err)
	}
}

func TestCommandRunStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Result, 1)
	root := t.TempDir()
	go func() {
		done <- commandTestCall(ctx, root, map[string]any{
			"scope":   "project",
			"command": commandHelperCommand("sleep", "5000"),
		})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case res := <-done:
		payload := decodeCommandPayload(t, res)
		if res.Ok || !payload.Cancelled || payload.Reason != "cancelled" {
			t.Fatalf("command should be cancelled: %+v", payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled command did not stop")
	}
}

func TestCommandHelperProcess(t *testing.T) {
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || separator+1 >= len(os.Args) {
		return
	}
	args := os.Args[separator+1:]
	switch args[0] {
	case "report":
		cwd, _ := os.Getwd()
		fmt.Fprint(os.Stdout, cwd)
		fmt.Fprint(os.Stderr, "helper stderr")
	case "report-env":
		fmt.Fprintf(os.Stdout, "%s|%s", os.Getenv("PUDDING_VISIBLE"), os.Getenv("PUDDING_COMMAND_SECRET"))
	case "exit":
		code, _ := strconv.Atoi(args[1])
		fmt.Fprintf(os.Stderr, "exit %d", code)
		os.Exit(code)
	case "sandbox-denied":
		fmt.Fprint(os.Stderr, "sandbox: deny(1) file-read-data")
		os.Exit(1)
	case "permission-error":
		fmt.Fprint(os.Stderr, "xcrun_db: operation not permitted\nld: malformed file")
		os.Exit(1)
	case "sandbox-denied-wait":
		fmt.Fprint(os.Stderr, "sandbox: deny(1) file-read-data")
		time.Sleep(time.Minute)
	case "flood":
		size, _ := strconv.Atoi(args[1])
		fmt.Fprint(os.Stdout, "stdout-head"+strings.Repeat("o", size)+"stdout-tail")
		fmt.Fprint(os.Stderr, "stderr-head"+strings.Repeat("e", size)+"stderr-tail")
	case "recoverable-output", "delayed-output":
		if args[0] == "delayed-output" {
			time.Sleep(100 * time.Millisecond)
		}
		for _, stream := range []*os.File{os.Stdout, os.Stderr} {
			fmt.Fprint(stream, strings.Repeat("before\n", 10000)+"middle failure: 文件错误\n"+strings.Repeat("after\n", 12000))
		}
		os.Exit(1)
	case "sleep":
		ms, _ := strconv.Atoi(args[1])
		time.Sleep(time.Duration(ms) * time.Millisecond)
	case "foreground-once":
		f, err := os.OpenFile("runs.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		fmt.Fprintln(f, "started")
		f.Close()
		fmt.Fprintln(os.Stdout, "before wait")
		time.Sleep(250 * time.Millisecond)
		fmt.Fprintln(os.Stdout, "after wait")
		os.Exit(7)
	case "background-stream":
		fmt.Fprintln(os.Stdout, "ready")
		fmt.Fprintln(os.Stderr, "warning")
		time.Sleep(500 * time.Millisecond)
		fmt.Fprintln(os.Stdout, "done")
	case "stdin-line":
		var value string
		if _, err := fmt.Fscanln(os.Stdin, &value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Fprintln(os.Stdout, "received:"+value)
	case "http-server":
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Fprintln(os.Stdout, "LISTEN "+listener.Addr().String())
		_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
	case "spawn-child":
		child := exec.Command(os.Args[0], "-test.run=^TestCommandHelperProcess$", "--", "write-after", args[1])
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		_ = child.Wait()
	case "write-after":
		time.Sleep(700 * time.Millisecond)
		_ = os.WriteFile(args[1], []byte("finished"), 0o600)
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func commandTestCall(ctx context.Context, root string, args map[string]any) Result {
	raw, _ := json.Marshal(args)
	runner := NewBuiltinRunner()
	defer runner.Close()
	return runner.Call(ctx, Call{
		CallID:      "call_command",
		Name:        CommandRun,
		Args:        raw,
		ProjectDirs: []string{root},
	})
}

func writeCommandTestFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func commandHelperArgs(mode string, args ...string) []string {
	executable, _ := os.Executable()
	return append([]string{executable, "-test.run=^TestCommandHelperProcess$", "--", mode}, args...)
}

func commandHelperCommand(mode string, args ...string) string {
	if runtime.GOOS == "windows" {
		var quoted []string
		for _, arg := range commandHelperArgs(mode, args...) {
			quoted = append(quoted, "'"+strings.ReplaceAll(arg, "'", "''")+"'")
		}
		return "& " + strings.Join(quoted, " ")
	}
	return joinShellCommand(commandHelperArgs(mode, args...))
}

func decodeCommandPayload(t *testing.T, res Result) commandPayload {
	t.Helper()
	var payload commandPayload
	if err := json.Unmarshal([]byte(res.Content), &payload); err != nil {
		t.Fatalf("decode command payload: %v content=%q", err, res.Content)
	}
	return payload
}

func TestForegroundCommandYieldAndCompletion(t *testing.T) {
	root := t.TempDir()
	events := make(chan BackgroundProcessEvent, 4)
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()), WithBackgroundProcessEvents(func(event BackgroundProcessEvent) { events <- event }))
	t.Cleanup(func() { _ = runner.Close() })
	call := Call{SessionID: "foreground", TurnID: "turn", CallID: "run", Name: CommandRun, ProjectDirs: []string{root}, Args: resultJSON(map[string]any{"scope": "project", "command": commandHelperCommand("foreground-once"), "yield_ms": 0})}
	started := runner.Call(context.Background(), call)
	payload := decodeToolResult(t, started)
	id, _ := payload["processID"].(string)
	if !started.Ok || id == "" || payload["yielded"] != true || payload["running"] != true {
		t.Fatalf("expected running handle: %s", started.Content)
	}
	if _, exists := payload["exitCode"]; exists {
		t.Fatal("running command claimed an exit code")
	}
	if items, count := runner.ListCommandProcesses(call.SessionID, ExplicitBackgroundProcesses), runner.RunningCommandCount(call.SessionID, ExplicitBackgroundProcesses); len(items) != 0 || count != 0 {
		t.Fatalf("yielded foreground command entered the background panel: list=%+v count=%d", items, count)
	}
	foreign := runner.Call(context.Background(), Call{SessionID: "other", Name: CommandSession, Args: resultJSON(map[string]any{"action": "poll", "process_id": id})})
	if foreign.Ok {
		t.Fatal("cross-session process access")
	}
	polled, _ := pollCommandUntilFinished(t, context.Background(), runner, call.SessionID, id)
	final := decodeToolResult(t, polled)
	if !polled.Ok || final["running"] != false || final["exitCode"] != float64(7) || final["reason"] != "non_zero_exit" || !strings.Contains(final["stdout"].(string), "after wait") {
		t.Fatalf("lost completion: %s", polled.Content)
	}
	data, err := os.ReadFile(filepath.Join(root, "runs.log"))
	if err != nil || string(data) != "started\n" {
		t.Fatalf("command restarted: %q %v", data, err)
	}
	if runner.RunningCommandCount(call.SessionID, AllCommandProcesses) != 0 {
		t.Fatal("completion retained running quota")
	}
	if items := runner.ListCommandProcesses(call.SessionID, ExplicitBackgroundProcesses); len(items) != 0 {
		t.Fatalf("yielded foreground command entered recent background commands: %+v", items)
	}
	list := runner.Call(context.Background(), Call{SessionID: call.SessionID, Name: CommandSession, Args: resultJSON(map[string]any{"action": "list"})})
	if items := decodeBackgroundProcessList(t, list); len(items) != 1 || items[0].ProcessID != id || items[0].Running {
		t.Fatalf("model lost the yielded command handle: %+v", items)
	}
	select {
	case event := <-events:
		t.Fatalf("yielded foreground command published a panel event: %+v", event)
	default:
	}
}

func TestForegroundCommandDeadlineCancelAndTurnFinish(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel", "turn_finish"} {
		t.Run(mode, func(t *testing.T) {
			runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
			t.Cleanup(func() { _ = runner.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			input := map[string]any{"scope": "project", "command": commandHelperCommand("sleep", "30000"), "yield_ms": 0}
			if mode == "deadline" {
				input["timeout_ms"] = 100
			}
			call := Call{SessionID: "foreground", TurnID: "turn", Name: CommandRun, ProjectDirs: []string{t.TempDir()}, Args: resultJSON(input)}
			started := runner.Call(ctx, call)
			payload := decodeToolResult(t, started)
			id, _ := payload["processID"].(string)
			if id == "" {
				t.Fatalf("no handle: %s", started.Content)
			}
			if mode == "cancel" {
				cancel()
			}
			if mode == "turn_finish" {
				if err := runner.FinishForegroundCommands(call.SessionID, call.TurnID, "turn_finished"); err != nil {
					t.Fatal(err)
				}
			}
			polled, _ := pollCommandUntilFinished(t, context.Background(), runner, call.SessionID, id)
			final := decodeToolResult(t, polled)
			expected := map[string]string{"deadline": "timed_out", "cancel": "cancelled", "turn_finish": "turn_finished"}[mode]
			if final["running"] != false || final["reason"] != expected || final["timedOut"] != (mode == "deadline") || final["cancelled"] != (mode != "deadline") {
				t.Fatalf("wrong stop state: %s", polled.Content)
			}
		})
	}
}

func TestForegroundCommandFinishedResultAndYieldValidation(t *testing.T) {
	events := make(chan BackgroundProcessEvent, 8)
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()), WithBackgroundProcessEvents(func(event BackgroundProcessEvent) { events <- event }))
	t.Cleanup(func() { _ = runner.Close() })
	call := Call{SessionID: "short", Name: CommandRun, ProjectDirs: []string{t.TempDir()}}
	ctx := WithCommandCompletion(context.Background(), func() {
		if items, count := runner.ListCommandProcesses(call.SessionID, ExplicitBackgroundProcesses), runner.RunningCommandCount(call.SessionID, ExplicitBackgroundProcesses); len(items) != 0 || count != 0 {
			t.Errorf("foreground command listed before yielding: list=%+v count=%d", items, count)
		}
	})
	for _, exit := range []int{0, 3} {
		args := map[string]any{"scope": "project", "command": commandHelperCommand("exit", strconv.Itoa(exit))}
		if exit != 0 {
			args["yield_ms"] = 5000
		}
		call.Args = resultJSON(args)
		result := runner.Call(ctx, call)
		payload := decodeCommandPayload(t, result)
		if !result.Ok || payload.ExitCode != exit || (exit != 0 && payload.Reason != "non_zero_exit") || !strings.Contains(payload.Stderr, fmt.Sprintf("exit %d", exit)) {
			t.Fatalf("short result contract changed: %s", result.Content)
		}
		if items := runner.ListCommandProcesses(call.SessionID, ExplicitBackgroundProcesses); len(items) != 0 {
			t.Fatalf("short command retained in recent commands: %+v", items)
		}
		select {
		case event := <-events:
			t.Fatalf("short foreground command published a process event: %+v", event)
		default:
		}
	}
	for _, raw := range []string{`{"scope":"project","command":"echo x","yield_ms":-1}`, `{"scope":"project","command":"echo x","yield_ms":60001}`, `{"scope":"project","command":"echo x","yield_ms":0,"background":true}`} {
		if _, err := decodeCommandRunArgs(json.RawMessage(raw)); err == nil {
			t.Fatalf("accepted invalid wait: %s", raw)
		}
	}
	timeout, err := commandTimeout(0)
	if err != nil || timeout != 10*time.Minute {
		t.Fatalf("unexpected execution deadline %s %v", timeout, err)
	}
}

func TestForegroundCommandFinalOutputAndBackgroundLifetime(t *testing.T) {
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	t.Cleanup(func() { _ = runner.Close() })
	root := t.TempDir()
	call := Call{SessionID: "output", TurnID: "turn", CallID: "run", Name: CommandRun, ProjectDirs: []string{root}, Args: resultJSON(map[string]any{"scope": "project", "command": commandHelperCommand("delayed-output"), "yield_ms": 0})}
	pending := runner.Call(context.Background(), call)
	id, _ := decodeToolResult(t, pending)["processID"].(string)
	if id == "" {
		t.Fatalf("not yielded: %s", pending.Content)
	}
	final, _ := pollCommandUntilFinished(t, context.Background(), runner, call.SessionID, id)
	files := outputFilesForTest(t, final)
	if len(files) != 2 || !files["stdout"].Complete || !files["stderr"].Complete {
		t.Fatalf("lost final output artifacts: %s", final.Content)
	}
	bg := backgroundToolCall(runner, call.SessionID, root, CommandRun, map[string]any{"scope": "project", "command": commandHelperCommand("sleep", "30000")})
	bgID := decodeBackgroundProcessPayload(t, bg).ProcessID
	if err := runner.FinishForegroundCommands(call.SessionID, call.TurnID, "turn_finished"); err != nil {
		t.Fatal(err)
	}
	process := runner.processes.Get(call.SessionID, bgID)
	if process == nil || !process.snapshot().Running {
		t.Fatal("turn finish stopped explicit background process")
	}
}

func TestForegroundCommandCompletionCanInspectProcess(t *testing.T) {
	runner := NewBuiltinRunner(WithHomeDir(t.TempDir()))
	t.Cleanup(func() { _ = runner.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observed := make(chan int, 1)
	ctx = WithCommandCompletion(ctx, func() { observed <- len(runner.ListCommandProcesses("completion", AllCommandProcesses)) })
	result := runner.Call(ctx, Call{SessionID: "completion", Name: CommandRun, ProjectDirs: []string{t.TempDir()}, Args: resultJSON(map[string]any{"scope": "project", "command": commandHelperCommand("report"), "yield_ms": 0})})
	payload := decodeToolResult(t, result)
	if id, _ := payload["processID"].(string); id != "" {
		result, _ = pollCommandUntilFinished(t, ctx, runner, "completion", id)
	}
	if !result.Ok || decodeToolResult(t, result)["exitCode"] != float64(0) {
		t.Fatalf("completion callback blocked exit: %s", result.Content)
	}
	select {
	case count := <-observed:
		if count != 1 {
			t.Fatalf("completion lost process: %d", count)
		}
	default:
		t.Fatal("completion published before callback")
	}
}
