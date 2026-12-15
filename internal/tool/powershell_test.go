package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/teatak/pudding-core/internal/winsandbox"
)

func TestPowerShellRuntimeArchitectures(t *testing.T) {
	for _, tc := range []struct {
		major               int
		edition, arch, goos string
		want                bool
	}{
		{7, "Core", "X64", "windows", true},
		{7, "Core", "Arm64", "windows", true},
		{7, "Core", "X86", "windows", false},
		{7, "Core", "Arm", "windows", false},
		{7, "Core", "", "windows", false},
		{5, "Desktop", "X64", "windows", false},
		{5, "Core", "Arm64", "windows", false},
		{7, "Desktop", "Arm64", "windows", false},
		{7, "Core", "Arm64", "darwin", true},
	} {
		if got := powerShellRuntimeSupported(tc.major, tc.edition, tc.arch, tc.goos); got != tc.want {
			t.Errorf("runtime %+v: supported=%v", tc, got)
		}
	}
}

// Exercise file and parameter policy without relying on a PowerShell install.
// Ineligible calls keep normal approval, including existing sensitive files.
func TestPowerShellReadPolicy(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(t.TempDir(), "pwsh.exe")
	for _, dir := range []string{"src", ".ssh", "credentials"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"main.go", "src/文件 名.ts", ".env", ".env.js", ".ssh/main.go", "credentials/main.go", "api-key.ts", "token.go", "id_rsa", "app.pem", "settings.json"} {
		writePatchTestFile(t, filepath.Join(root, file), "sample")
	}
	cwd, err := resolveCommandCWD([]string{root}, "")
	if err != nil {
		t.Fatal(err)
	}
	args := commandRunArgs{Scope: "project", Execution: CommandExecutionSandbox}
	plan := func(words ...string) *powerShellRead {
		t.Helper()
		return preparePowerShellRead(args, []string{root}, cwd, exe, words)
	}
	for _, words := range [][]string{
		{"Get-Location"}, {"Get-ChildItem", "-Name", "."}, {"get-childitem", "-File", "src", "-Name"},
		{"Get-Item", "-LiteralPath", "src"}, {"Test-Path", "-Path", "main.go"},
		{"GET-CONTENT", "-Raw", "'src/文件 名.ts'"}, {"Get-Content", `.\main.go`, "-TotalCount", "3"},
		{"Get-Content", "-Tail", "2", "main.go"},
	} {
		if read := plan(words...); read == nil || !strings.Contains(read.script(), `Microsoft.PowerShell.Management\`) {
			t.Errorf("expected a module-qualified project read for %q", words)
		}
	}
	for _, path := range []string{
		"", "..", "../main.go", filepath.Join(root, "main.go"), "missing.go", "src", ".env", ".env.js",
		".ssh/main.go", "credentials/main.go", "api-key.ts", "token.go", "id_rsa", "app.pem", "settings.json",
		"*.go", "main.go:stream", "env:PATH", "main.go.", "src/../main.go", "'main.go';pwd", `\\host\share\main.go`,
	} {
		if plan("Get-Content", path) != nil {
			t.Errorf("unexpected read of %q", path)
		}
	}
	for _, words := range [][]string{
		{"Get-Location", "-Stack"}, {"Get-ChildItem", "-Recurse"}, {"Get-ChildItem", "-Force"},
		{"Get-ChildItem", "-Name", "-Name"}, {"Get-ChildItem", "-File", "-Directory"}, {"Get-Item", "main.go", "-Stream", "*"},
		{"Get-Content"}, {"Get-Content", "main.go", "main.go"}, {"Get-Content", "main.go", "-Wait"},
		{"Get-Content", "main.go", "-Tail", "-1"}, {"Get-Content", "main.go", "-Raw", "-TotalCount", "1"},
		{"Get-Content", "main.go", "-OutFile", "copy.go"}, {"cat", "main.go"}, {"git", "status"},
		{"Remove-Item", "main.go"}, {"Set-Content", "main.go", "x"}, {"npm", "publish"}, {"Invoke-WebRequest", "-InFile", "main.go"},
	} {
		if plan(words...) != nil {
			t.Errorf("unexpected exemption for %q", words)
		}
	}
	for _, key := range []string{"execution", "env", "mutation_paths", "background", "tty"} {
		args = commandRunArgs{Execution: CommandExecutionSandbox}
		switch key {
		case "execution":
			args.Execution = CommandExecutionHost
		case "env":
			args.Env = map[string]string{"PATH": root}
		case "mutation_paths":
			args.MutationPaths = []string{"main.go"}
		case "background":
			args.Background = true
		case "tty":
			args.TTY = true
		}
		if plan("Get-Location") != nil {
			t.Errorf("unexpected exemption with %s", key)
		}
	}
	args = commandRunArgs{Execution: CommandExecutionSandbox}
	cwd = filepath.Join(cwd, ".ssh")
	if plan("Get-Content", "main.go") != nil {
		t.Fatal("sensitive cwd was accepted")
	}
}

func TestPowerShellReadRequiresSingleLiteralAST(t *testing.T) {
	exe := testPowerShell(t)
	parser := newPowerShellParser()
	t.Cleanup(parser.close)
	for _, source := range []string{
		"Get-Location; Remove-Item main.go", "Get-Location\nGet-Content main.go",
		"Get-Location && Get-Location", "Get-Content main.go | Set-Content copy.go",
		"Get-Location > output.txt", "Get-Content main.go 2>&1", "Get-Content <#comment#> main.go",
		"& Get-Location", ". Get-Location", "Get-Content $(Get-Location)", "Get-Content $env:FILE",
		"Get-ChildItem $env:USERPROFILE", "Get-Content main.go -Tail $n",
		`Get-Content "$file.go"`, "Get-Content main.go,other.go", "Get-Content -Path:main.go",
		"Get-Loca`tion", "#requires -Version 7\nGet-Location",
	} {
		words, err := parser.validate(t.Context(), exe, source, runtime.GOOS)
		if err != nil || len(words) != 0 {
			t.Errorf("%q must parse without producing a literal invocation: words=%q err=%v", source, words, err)
		}
	}
	for source, want := range map[string][]string{
		"Get-Location": {"Get-Location"},
		"Get-Content -LiteralPath 'src/文件 名.ts' -Tail 2": {"Get-Content", "-LiteralPath", "'src/文件 名.ts'", "-Tail", "2"},
		`Get-ChildItem    -File -Name ".\src"`:           {"Get-ChildItem", "-File", "-Name", `".\src"`},
	} {
		words, err := parser.validate(t.Context(), exe, source, runtime.GOOS)
		if err != nil || !reflect.DeepEqual(words, want) {
			t.Errorf("%q: words=%q err=%v", source, words, err)
		}
	}
}

func TestWindowsExecutablePATHUsesOnlyHostEnvironment(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows host PATH contract")
	}
	for _, path := range []string{"", `C:\tools;C:\Windows\System32`} {
		if got := mergedExecutablePATH(path); got != path {
			t.Fatalf("Windows PATH gained implicit executable locations: %q", got)
		}
	}
}

func TestPowerShellCancelledPreflightIsNotMissingRuntime(t *testing.T) {
	parser := newPowerShellParser()
	t.Cleanup(parser.close)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := parser.validate(ctx, "unused", "Write-Output ok", runtime.GOOS)
	result := commandShellFailure(Result{}, err)
	payload := decodeCommandPayload(t, result)
	if result.Ok || !payload.Cancelled || payload.Reason != "cancelled" {
		t.Fatalf("cancelled parser reported a runtime installation problem: %+v", result)
	}
}

func TestPowerShellPreflightCancellationDiscardsPendingReply(t *testing.T) {
	parser := newPowerShellParser()
	t.Cleanup(parser.close)
	// Hold the helper's input open but route the request to this test, so
	// cancellation happens with an outstanding response, without a sleep.
	args := commandHelperArgs("stdin-line")
	cmd := exec.CommandContext(parser.lifetime, args[0], args[1:]...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	request, send := io.Pipe()
	defer request.Close()
	defer send.Close()
	parser.worker = &powerShellWorker{cmd: cmd, in: send, out: bufio.NewReader(out)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := parser.validate(ctx, cmd.Path, "Get-Location", runtime.GOOS)
		done <- err
	}()
	if _, err := bufio.NewReader(request).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || parser.worker != nil || cmd.ProcessState == nil {
		t.Fatalf("cancelled preflight left a pending response: %v", err)
	}
}

func TestPowerShellPreflightReuse(t *testing.T) {
	exe := testPowerShell(t)
	runner := NewBuiltinRunner()
	t.Cleanup(func() { _ = runner.Close() })
	parser := runner.preflight
	check := func(source string, want []string) {
		t.Helper()
		words, err := parser.validate(t.Context(), exe, source, runtime.GOOS)
		if err != nil || !reflect.DeepEqual(words, want) {
			t.Errorf("%q: got %q, %v, want %q", source, words, err, want)
		}
	}
	check("Get-Location", []string{"Get-Location"})
	first := parser.worker
	if first == nil {
		t.Fatal("missing preflight worker")
	}
	// Invalid syntax and multi-line input must not poison the next response.
	if _, err := parser.validate(t.Context(), exe, "Get-Item (", runtime.GOOS); err == nil {
		t.Fatal("accepted a syntax error")
	}
	check("Get-Location\r\nGet-Item 中文.go", []string{})
	var group sync.WaitGroup
	for i := range 12 {
		group.Go(func() {
			path := fmt.Sprintf("'文件 %d.go'", i)
			check("Get-Content "+path, []string{"Get-Content", path})
		})
	}
	group.Wait()
	if parser.worker != first {
		t.Fatal("a valid exchange or a syntax error restarted the parser")
	}
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	check("Test-Path xyz.go", []string{"Test-Path", "xyz.go"})
	next := parser.worker
	if next == nil || next == first || first.cmd.ProcessState == nil {
		t.Fatal("dead parser was not reaped and replaced")
	}
	if err := runner.Close(); err != nil || next.cmd.ProcessState == nil {
		t.Fatalf("closing runner did not reap its parser: %v", err)
	}
	if _, err := parser.validate(t.Context(), exe, "Get-Location", runtime.GOOS); !errors.Is(err, context.Canceled) {
		t.Fatalf("parser restarted after shutdown: %v", err)
	}
}

func TestWindowsCommandInputDoesNotUsePOSIXGrammar(t *testing.T) {
	for _, command := range []string{
		`& 'C:\Program Files\Go\bin\go.exe' version`,
		`& .\build.ps1`,
		`if ($true) { Write-Output '你好' }`,
		`@(1, 2) | ForEach-Object { $_ + 1 }`,
		`$env:TEST_VALUE = 'hello'; Write-Output $env:TEST_VALUE`,
	} {
		args := commandRunArgs{Command: command, Execution: CommandExecutionHost, HostAccessReason: "Windows has no project sandbox"}
		if err := validateCommandInputForOS(args, "windows"); err != nil {
			t.Errorf("PowerShell input rejected by POSIX grammar: %s: %v", command, err)
		}
	}
}

func TestWindowsCommandRiskNeverUsesPOSIXAllowlisting(t *testing.T) {
	t.Setenv("PUDDING_WINDOWS_COMMAND_SANDBOX", "0")
	root := t.TempDir()
	for _, command := range []string{`git status`, `Remove-Item -Recurse .\data`, `& .\build.ps1`, `Write-Output $(Get-Content $env:USERPROFILE\secret)`} {
		args := commandRunArgs{Command: command, CWD: root, Execution: CommandExecutionHost, HostAccessReason: "Windows host command"}
		risk := windowsCommandRisk(args, []string{root})
		if risk.Class != RiskClassCommand || risk.LowRisk || !reflect.DeepEqual(risk.ApprovalReasons, []string{"host_execution"}) || !risk.hostAccessRequired || len(risk.requiredProjectPaths) != 0 {
			t.Fatalf("unsafe Windows risk: %+v", risk)
		}
	}
	// The pre-approval boundary rejects sandbox execution without invoking a shell.
	call := Call{CallID: "call", Name: CommandRun, Args: json.RawMessage(`{"scope":"project","command":"git status"}`)}
	if res, failed := CommandBoundaryFailure(call, windowsCommandRisk(commandRunArgs{Command: "git status", Execution: CommandExecutionSandbox}, []string{root})); !failed || !strings.Contains(res.Content, "host_access_required") {
		t.Fatalf("sandbox request did not return host guidance: %+v", res)
	}
	t.Setenv("PUDDING_WINDOWS_COMMAND_SANDBOX", "1")
	for _, execution := range []CommandExecutionMode{CommandExecutionSandbox, CommandExecutionHost} {
		risk := windowsCommandRisk(commandRunArgs{Command: "git status", Execution: execution}, []string{root})
		sandbox := winsandbox.Enabled() && execution == CommandExecutionSandbox
		if risk.LowRisk || risk.hostAccessRequired == sandbox || len(risk.ApprovalReasons) == 0 {
			t.Fatalf("unexpected approval boundary for %s: %+v", execution, risk)
		}
	}
}

func TestWindowsPowerShellInputLimits(t *testing.T) {
	for _, args := range []commandRunArgs{
		{Command: "Write-Output ok", Execution: CommandExecutionHost},
		{Command: "Write-Output ok", Execution: CommandExecutionHost, HostAccessReason: "test", Background: true, TTY: true},
		{Command: strings.Repeat("界", 20000), Execution: CommandExecutionHost, HostAccessReason: "test"},
	} {
		if err := validateCommandInputForOS(args, "windows"); err == nil {
			t.Fatal("invalid Windows input accepted")
		}
	}
}

func TestPowerShellDoesNotFallback(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubPersistedPowerShellPATH(t, "")
	_, _, err := NewBuiltinRunner().inspectPowerShell(context.Background(), Call{}, "Write-Output ok", "windows")
	if err == nil || !strings.Contains(err.Error(), "No fallback") {
		t.Fatalf("missing pwsh: %v", err)
	}
}

func TestPowerShellLookupFindsRuntimeInstalledAfterStart(t *testing.T) {
	processDir, persistedDir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", processDir)
	installed := writeFakePowerShell(t, persistedDir)
	// A directory named pwsh.exe is skipped like exec.LookPath does.
	shadow := t.TempDir()
	if err := os.Mkdir(filepath.Join(shadow, "pwsh.exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	stubPersistedPowerShellPATH(t, strings.Join([]string{"relative", shadow, persistedDir}, string(os.PathListSeparator)))
	if got, err := lookupPowerShell("windows"); err != nil || got != installed {
		t.Fatalf("persisted PATH lookup = %q, %v; want %q", got, err, installed)
	}
	// The PATH this process started with still wins when it has pwsh.exe.
	started := writeFakePowerShell(t, processDir)
	if got, err := lookupPowerShell("windows"); err != nil || got != started {
		t.Fatalf("process PATH lookup = %q, %v; want %q", got, err, started)
	}
}

func TestPowerShellCommandShellStatus(t *testing.T) {
	if runtime.GOOS != "windows" {
		if got := CurrentCommandShellStatus(); got != (CommandShellStatus{State: "not_required"}) {
			t.Fatalf("non-Windows status = %+v", got)
		}
		return
	}
	t.Setenv("PATH", t.TempDir())
	stubPersistedPowerShellPATH(t, "")
	if got := CurrentCommandShellStatus(); got != (CommandShellStatus{State: "missing"}) {
		t.Fatalf("missing status = %+v", got)
	}
	dir := t.TempDir()
	installed := writeFakePowerShell(t, dir)
	stubPersistedPowerShellPATH(t, dir)
	if got := CurrentCommandShellStatus(); got != (CommandShellStatus{State: "installed", Path: installed}) {
		t.Fatalf("installed status = %+v", got)
	}
}

func TestWindowsPersistedPATHReadsRegistry(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows registry PATH")
	}
	system := strings.ToLower(filepath.Join(os.Getenv("SystemRoot"), "System32"))
	for _, dir := range filepath.SplitList(persistedWindowsPATH()) {
		if strings.ToLower(strings.TrimRight(dir, `\`)) == system {
			return
		}
	}
	t.Fatalf("persisted PATH lacks %s: %q", system, persistedWindowsPATH())
}

func stubPersistedPowerShellPATH(t *testing.T, value string) {
	t.Helper()
	previous := persistedPowerShellPATH
	persistedPowerShellPATH = func() string { return value }
	t.Cleanup(func() { persistedPowerShellPATH = previous })
}

func writeFakePowerShell(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "pwsh.exe")
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func testPowerShell(t *testing.T) string {
	t.Helper()
	name := "pwsh"
	if runtime.GOOS == "windows" {
		name = "pwsh.exe"
	}
	path, err := exec.LookPath(name)
	if err != nil {
		if runtime.GOOS == "windows" {
			t.Fatal("Windows CI requires PowerShell 7 (x64 or ARM64): ", err)
		}
		t.Skip("optional native PowerShell parser tests: pwsh is not installed")
	}
	return path
}

func psQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func TestPowerShellParserDoesNotExecuteInput(t *testing.T) {
	executable := testPowerShell(t)
	parser := newPowerShellParser()
	t.Cleanup(parser.close)
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	for _, command := range []string{
		"Set-Content -LiteralPath " + psQuote(marker) + " -Value 'executed'",
		"Get-Location\r\nSet-Content -LiteralPath " + psQuote(marker) + " -Value '第二行'",
		`& 'C:\Program Files\Go\bin\go.exe' version`,
		`if ($true) { @(1,2) | ForEach-Object { $_ } }`,
		`Write-Output '你好 && &'; Write-Output '😀'`,
		`Write-Output ok && Write-Output next || Write-Output failed`,
	} {
		if _, err := parser.validate(t.Context(), executable, command, runtime.GOOS); err != nil {
			t.Fatalf("%s: %v", command, err)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("syntax check executed input")
	}
	for _, command := range []string{`Write-Output 'unterminated`, `Write-Output ok &`, `if ($true) { Write-Output ok & }`, `Write-Output ok && Write-Output next &`} {
		if _, err := parser.validate(t.Context(), executable, command, runtime.GOOS); err == nil {
			t.Fatalf("invalid/unmanaged background input accepted: %s", command)
		}
	}
}

func TestPowerShellUTF8ArgumentsAndExitCodes(t *testing.T) {
	executable := testPowerShell(t)
	helper, _ := os.Executable()
	native := "& " + psQuote(helper) + " '-test.run=^TestCommandHelperProcess$' '--' 'exit' '7'"
	for _, tc := range []struct {
		command string
		code    int
		output  string
	}{
		{`Write-Output '你好 😀'`, 0, "你好 😀"},
		{`exit 7`, 7, ""},
		{native, 7, "exit 7"},
		{native + `; Write-Output 'recovered'`, 0, "recovered"},
		{`throw 'expected failure'`, 1, "expected failure"},
		{`Write-Error 'expected error'`, 1, "expected error"},
	} {
		cmd := exec.Command(executable, powerShellArgs(powerShellScript(tc.command))...)
		output, _ := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != tc.code || !strings.Contains(string(output), tc.output) {
			t.Errorf("%s: exit=%d output=%s", tc.command, cmd.ProcessState.ExitCode(), output)
		}
	}
	want := []string{"你好", `{"name":"a b"}`, `C:\path with space\`, "", "one'two", "$literal"}
	command := "& " + psQuote(helper) + " '-test.run=^TestPowerShellArgvHelper$' '--' '--ps-argv'"
	for _, arg := range want {
		command += " " + psQuote(arg)
	}
	cmd := exec.Command(executable, powerShellArgs(powerShellScript(command))...)
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(output, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("native argv = %s, err=%v", output, err)
	}
}

func TestPowerShellArgvHelper(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "--ps-argv" {
			_ = json.NewEncoder(os.Stdout).Encode(os.Args[i+1:])
			os.Exit(0)
		}
	}
}
