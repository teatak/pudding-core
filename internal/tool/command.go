package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/winsandbox"
)

const (
	commandDefaultTimeout   = 10 * time.Minute
	commandDefaultYield     = 30 * time.Second
	commandMaxTimeout       = 10 * time.Minute
	commandMinTimeout       = 100 * time.Millisecond
	commandOutputLimitBytes = 64 << 10
	commandLiveOutputLimit  = 1 << 20
	commandLiveFlushBytes   = 8 << 10
	commandLiveFlushDelay   = 75 * time.Millisecond
	commandMaxBytes         = 64 << 10
)

type CommandExecutionMode string

const (
	CommandExecutionSandbox CommandExecutionMode = "sandbox"
	CommandExecutionHost    CommandExecutionMode = "host"
)

type commandRunArgs struct {
	Scope            string               `json:"scope"`
	Command          string               `json:"command"`
	Execution        CommandExecutionMode `json:"execution,omitempty"`
	HostAccessReason string               `json:"host_access_reason,omitempty"`
	CWD              string               `json:"cwd,omitempty"`
	MutationPaths    []string             `json:"mutation_paths,omitempty"`
	Env              map[string]string    `json:"env,omitempty"`
	TimeoutMS        int                  `json:"timeout_ms,omitempty"`
	YieldMS          *int                 `json:"yield_ms,omitempty"`
	Background       bool                 `json:"background,omitempty"`
	TTY              bool                 `json:"tty,omitempty"`
}

func (r *BuiltinRunner) commandRun(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	args, err := decodeCommandRunArgs(call.Args)
	if err != nil {
		var scopeErr *invalidScopeError
		if errors.As(err, &scopeErr) {
			return filePathError(out, args.Scope, err)
		}
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	var query []string
	if call.CommandSandbox == CommandSandboxHostQuery {
		query = hostProcessQuery(args)
		if query == nil || call.CommandGrant != nil {
			return toolJSONError(out, "approval_context_changed", "Host query is no longer eligible")
		}
	}
	if query == nil && call.SessionID != "" {
		call.CommandScratchDir, err = r.SessionScratch(call.SessionID)
		if err != nil {
			return toolJSONError(out, "command_prepare_failed", err.Error())
		}
	}
	if args.Background {
		return r.commandStart(ctx, call, args)
	}
	if call.SessionID == "" && args.YieldMS != nil {
		return toolJSONError(out, "session_required", "yield_ms requires a session for continued process access")
	}

	resolvedCWD, err := resolveCommandCWD(call.ProjectDirs, args.CWD)
	if err != nil {
		return commandCWDFailure(out, err)
	}
	args.MutationPaths, err = resolveCommandMutationFiles(call.ProjectDirs, resolvedCWD, args.MutationPaths)
	if err != nil {
		return filePathErrorWithReason(out, managedScopeProject, "invalid_mutation_paths", err)
	}

	timeout, err := commandTimeout(args.TimeoutMS)
	if err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	executable, commandArgs, shell, err := r.commandInvocation(ctx, call, args, resolvedCWD)
	if err != nil {
		return commandShellFailure(out, err)
	}
	env, err := commandEnvironment(args.Env)
	if err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if query != nil {
		executable, commandArgs, shell = "/bin/ps", query, "direct"
		env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
		call.CommandScratchDir = ""
		call.CommandSandbox = CommandSandboxBypass
	} else if call.CommandGrant != nil {
		executable, commandArgs, env, err = call.CommandGrant.invocation(call)
		if err != nil {
			return toolJSONError(out, "approval_context_changed", err.Error())
		}
		shell = "sh"
	}
	execution, err := r.commands.Prepare(commandSpec{
		SessionID:       call.SessionID,
		ScratchDir:      call.CommandScratchDir,
		Executable:      executable,
		Args:            commandArgs,
		CWD:             resolvedCWD,
		Env:             env,
		CustomEnv:       args.Env,
		ProjectDirs:     call.ProjectDirs,
		RegisteredRoots: call.CommandProjectRoots,
		SandboxMode:     call.CommandSandbox,
		StateKey:        call.CommandStateKey,
	})
	if err != nil {
		return toolJSONError(out, "command_prepare_failed", err.Error())
	}
	if call.SessionID != "" {
		return r.commandRunManaged(ctx, call, args, shell, resolvedCWD, execution, timeout)
	}
	cmd := execution.Cmd
	stdout, stderr := newCommandOutputBuffers(args, resolvedCWD, call.ProjectDirs)
	capture := &commandOutputCapture{homeDir: r.homeDir, sessionID: call.SessionID}
	defer capture.close()
	stdout.artifact = &commandOutputArtifact{capture: capture, stream: "stdout"}
	stderr.artifact = &commandOutputArtifact{capture: capture, stream: "stderr"}
	stdoutWriter := newCommandProgressWriter(ctx, ProgressStdout, stdout)
	stderrWriter := newCommandProgressWriter(ctx, ProgressStderr, stderr)
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	defer stdoutWriter.Close()
	defer stderrWriter.Close()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	startedAt := time.Now()
	if err := execution.start(); err != nil {
		return commandResult(out, args, shell, resolvedCWD, call.ProjectDirs, execution, -1, stdout, stderr, false, false, time.Since(startedAt), "start_failed", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	var waitErr error
	timedOut := false
	cancelled := false
	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		cancelled = errors.Is(runCtx.Err(), context.Canceled)
		killErr := terminateCommandProcess(cmd)
		waitErr = <-waitCh
		if killErr != nil {
			waitErr = errors.Join(waitErr, killErr)
		}
	}
	cleanupErr := releaseCommandProcess(cmd)
	waitErr = errors.Join(waitErr, cleanupErr)

	exitCode := 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		exitCode = -1
	}
	reason := ""
	switch {
	case timedOut:
		reason = "timed_out"
	case cancelled:
		reason = "cancelled"
	case cleanupErr != nil:
		reason = "process_cleanup_failed"
	case waitErr != nil:
		reason = "non_zero_exit"
	}
	stdoutWriter.Close()
	stderrWriter.Close()
	return commandResult(out, args, shell, resolvedCWD, call.ProjectDirs, execution, exitCode, stdout, stderr, timedOut, cancelled, time.Since(startedAt), reason, waitErr)
}

func decodeCommandRunArgs(raw json.RawMessage) (commandRunArgs, error) {
	var args commandRunArgs
	if len(raw) == 0 || json.Unmarshal(raw, &args) != nil {
		return args, errors.New("command arguments must be a JSON object")
	}
	args.Scope = strings.TrimSpace(args.Scope)
	if args.Scope != managedScopeProject {
		return args, &invalidScopeError{Field: "scope", Allowed: []string{managedScopeProject}}
	}
	args.Execution = CommandExecutionMode(strings.ToLower(strings.TrimSpace(string(args.Execution))))
	if args.Execution == "" {
		args.Execution = CommandExecutionSandbox
	}
	args.HostAccessReason = strings.TrimSpace(args.HostAccessReason)
	if err := validateCommandInput(args); err != nil {
		return args, err
	}
	return args, nil
}

func (r *BuiltinRunner) commandInvocation(ctx context.Context, call Call, args commandRunArgs, cwd string) (string, []string, string, error) {
	if runtime.GOOS == "windows" {
		var executable string
		command := args.Command
		sandbox := call.CommandSandbox == CommandSandboxEnforce && winsandbox.Enabled()
		if read := call.powerShellRead; read != nil {
			if !sandbox || call.CommandGrant != nil || !eligiblePowerShellRead(args) ||
				read.source != command || read.cwd != cwd || !read.validTarget(call.ProjectDirs) {
				return "", nil, "", &commandShellError{"approval_context_changed", "PowerShell read is no longer eligible"}
			}
			executable, command = read.executable, read.script()
		} else {
			var err error
			executable, _, err = r.inspectPowerShell(ctx, call, command, runtime.GOOS)
			if err != nil {
				return "", nil, "", err
			}
		}
		script := powerShellScript(command)
		if sandbox {
			// MXC redirects TEMP/TMP to its private Packages directory at
			// startup. Restore the session scratch path shared with scope=temp.
			script = "$env:TEMP = $env:TMP = $env:TMPDIR\n" + script
		}
		return executable, powerShellArgs(script), "pwsh", nil
	}
	return "/bin/sh", []string{"-c", args.Command}, "sh", nil
}

func commandShellFailure(out Result, err error) Result {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		cancelled := errors.Is(err, context.Canceled)
		reason := "timed_out"
		if cancelled {
			reason = "cancelled"
		}
		return toolJSON(out, false, map[string]any{"ok": false, "reason": reason, "cancelled": cancelled, "timedOut": !cancelled})
	}
	var shellErr *commandShellError
	if errors.As(err, &shellErr) {
		return toolJSONError(out, shellErr.reason, shellErr.detail)
	}
	return toolJSONError(out, "command_prepare_failed", err.Error())
}

var errCommandCWDNotDirectory = errors.New("command cwd must be a directory")

func resolveCommandCWD(projectDirs []string, cwd string) (string, error) {
	_, resolved, _, err := resolveProjectPath(projectDirs, cwd, true, false)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errCommandCWDNotDirectory
	}
	return resolved, nil
}

func commandCWDFailure(out Result, err error) Result {
	if errors.Is(err, errCommandCWDNotDirectory) {
		return toolJSONError(out, "cwd_not_directory", err.Error())
	}
	return filePathError(out, managedScopeProject, err)
}

func (r *BuiltinRunner) commandApprovalDetails(ctx context.Context, call Call) (map[string]any, error) {
	args, err := decodeCommandRunArgs(call.Args)
	if err != nil {
		return nil, err
	}
	cwd, err := resolveCommandCWD(call.ProjectDirs, args.CWD)
	if err != nil {
		return nil, err
	}
	files, err := resolveCommandMutationFiles(call.ProjectDirs, cwd, args.MutationPaths)
	if err != nil {
		return nil, err
	}
	details := map[string]any{
		"command":   args.Command,
		"execution": string(args.Execution),
		"cwd":       cwd,
	}
	if len(files) > 0 {
		details["mutationPaths"] = files
	}
	if runtime.GOOS == "windows" {
		details["shell"] = "PowerShell 7 (x64 or ARM64)"
		// Unsupported sandbox requests return guidance without requiring pwsh.
		if args.Execution == CommandExecutionHost || winsandbox.Enabled() {
			executable, words, err := r.inspectPowerShell(ctx, call, args.Command, runtime.GOOS)
			if err != nil {
				return nil, err
			}
			if call.CommandSandbox == CommandSandboxEnforce && winsandbox.Enabled() {
				if read := preparePowerShellRead(args, call.ProjectDirs, cwd, executable, words); read != nil {
					details["powerShellRead"] = read
				}
			}
		}
	}
	if args.HostAccessReason != "" {
		details["hostAccessReason"] = args.HostAccessReason
	}
	if args.Background {
		details["background"] = true
	}
	if args.TTY {
		details["tty"] = true
	}
	if len(args.Env) > 0 {
		keys := make([]string, 0, len(args.Env))
		for key := range args.Env {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		details["envKeys"] = keys
	}
	if args.TimeoutMS > 0 {
		details["timeoutMS"] = args.TimeoutMS
	}
	if args.YieldMS != nil {
		details["yieldMS"] = *args.YieldMS
	}
	return details, nil
}

func allowedCommandEnvKey(key string) bool {
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "LC_CTYPE", "TERM", "COLORTERM", "NO_COLOR", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "PROGRAMFILES", "PROGRAMFILES(X86)", "DEVELOPER_DIR", "SDKROOT", "XDG_CACHE_HOME", "GOCACHE", "GOMODCACHE", "GOPATH", "GOROOT", "GOENV", "GOFLAGS", "JAVA_HOME", "VIRTUAL_ENV", "CARGO_HOME", "RUSTUP_HOME", "PNPM_HOME", "NVM_DIR", "PYENV_ROOT", "RBENV_ROOT", "MISE_DATA_DIR", "VOLTA_HOME", "BUN_INSTALL", "SSH_AUTH_SOCK", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "PIP_CERT":
		return true
	default:
		return false
	}
}

func validCommandEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

func validateCommandInput(args commandRunArgs) error {
	return validateCommandInputForOS(args, runtime.GOOS)
}

func validateCommandInputForOS(args commandRunArgs, goos string) error {
	if args.YieldMS != nil && (*args.YieldMS < 0 || *args.YieldMS > 60000 || args.Background) {
		return errors.New("yield_ms must be between 0 and 60000 and is unavailable for background commands")
	}
	if len(args.MutationPaths) > maxCommandMutationTargets {
		return fmt.Errorf("mutation_paths supports at most %d files", maxCommandMutationTargets)
	}
	if args.Background && len(args.MutationPaths) > 0 {
		return errors.New("mutation_paths is available only for foreground commands")
	}
	for _, path := range args.MutationPaths {
		if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) || strings.ContainsAny(path, "*?[]") {
			return errors.New("mutation_paths must contain exact non-empty file paths, without NUL bytes or globs")
		}
	}
	if strings.TrimSpace(args.Command) == "" {
		return errors.New("command is required")
	}
	if strings.ContainsRune(args.Command, 0) {
		return errors.New("command must not contain NUL bytes")
	}
	if len(args.Command) > commandMaxBytes {
		return errors.New("command is too large")
	}
	if args.Execution != CommandExecutionSandbox && args.Execution != CommandExecutionHost {
		return errors.New("command execution must be sandbox or host")
	}
	if args.Execution == CommandExecutionHost && args.HostAccessReason == "" {
		return errors.New("host_access_reason is required when execution is host")
	}
	if args.Execution == CommandExecutionSandbox && args.HostAccessReason != "" {
		return errors.New("host_access_reason is available only when execution is host")
	}
	if goos == "windows" {
		if args.TTY {
			return errors.New("tty is not supported on Windows")
		}
		if err := powerShellInputLimit(args.Command); err != nil {
			return err
		}
	} else {
		analysis, err := analyzeShellCommand(args.Command)
		if err != nil {
			return err
		}
		if analysis.Background {
			return errors.New("shell background operators are not supported; set background=true instead")
		}
	}
	if args.TTY && !args.Background {
		return errors.New("tty requires background=true")
	}
	if args.Background && args.TimeoutMS != 0 {
		return errors.New("timeout_ms is unavailable for background commands; stop the command session explicitly")
	}
	return nil
}

func commandTimeout(timeoutMS int) (time.Duration, error) {
	if timeoutMS == 0 {
		return commandDefaultTimeout, nil
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond
	if timeout < commandMinTimeout || timeout > commandMaxTimeout {
		return 0, errors.New("timeout_ms must be between 100 and 600000")
	}
	return timeout, nil
}

func commandResult(out Result, args commandRunArgs, shell, cwd string, projectDirs []string, execution *commandExecution, exitCode int, stdout, stderr *truncatingBuffer, timedOut, cancelled bool, duration time.Duration, reason string, runErr error) Result {
	stdoutText := stdout.String()
	stderrText := stderr.String()
	sandboxDenied := execution != nil && execution.Sandboxed && commandSandboxDenied(stdoutText+"\n"+stderrText, runErr)
	// A normal non-zero process exit is a completed command, not a tool transport failure.
	ok := reason == "" || reason == "non_zero_exit"
	payload := map[string]any{
		"ok":              ok,
		"cwd":             cwd,
		"exitCode":        exitCode,
		"stdout":          stdoutText,
		"stderr":          stderrText,
		"stdoutTruncated": stdout.Truncated(),
		"stderrTruncated": stderr.Truncated(),
		"timedOut":        timedOut,
		"cancelled":       cancelled,
		"durationMs":      duration.Milliseconds(),
		"execution":       commandActualExecution(execution),
	}
	outputFiles := make(map[string]commandOutputFile)
	for stream, buffer := range map[string]*truncatingBuffer{"stdout": stdout, "stderr": stderr} {
		if buffer.Truncated() && buffer.artifact != nil {
			outputFiles[stream] = buffer.artifact.finish(buffer.total)
		}
	}
	if len(outputFiles) > 0 {
		payload["outputFiles"] = outputFiles
	}
	if len(args.MutationPaths) > 0 {
		payload["mutationPaths"] = args.MutationPaths
	}
	if execution != nil && execution.SandboxKind != "" {
		payload["sandboxKind"] = execution.SandboxKind
	}
	if execution != nil {
		if signal := commandProcessSignal(execution.Cmd); signal != "" {
			payload["signal"] = signal
		}
	}
	if execution != nil && execution.Sandboxed {
		payload["sandboxDenied"] = sandboxDenied
	}
	payload["command"] = args.Command
	payload["shell"] = shell
	if reason != "" {
		payload["reason"] = reason
	}
	if runErr != nil {
		payload["error"] = runErr.Error()
	}
	if warning := commandPipelineWarning(args.Command); warning != nil {
		payload["verificationWarning"] = warning
	}
	verificationArgv, _ := commandVerificationDetails(args, cwd)
	verificationKind := commandVerificationKind(verificationArgv)
	verificationStatus := commandVerificationStatus(verificationKind, exitCode, timedOut, cancelled, reason)
	diagnosticArgv, _ := commandDiagnosticDetails(args, cwd)
	ignoresFailure := commandVerificationIgnoresFailure(diagnosticArgv)
	if verificationStatus == "passed" && ignoresFailure {
		verificationStatus = "completed"
	}
	if verificationKind != "" {
		payload["verificationKind"] = verificationKind
		payload["verificationStatus"] = verificationStatus
	}
	// Observed error locations and test failures do not depend on proving that
	// this shell's exit code represents a successful verification invocation.
	first, second := stdout.diagnostics, stderr.diagnostics
	if first == nil || second == nil {
		fallbackOut, fallbackErr := newCommandOutputBuffers(args, cwd, projectDirs)
		if first == nil {
			first = fallbackOut.diagnostics
			if first != nil {
				first.write([]byte(stdoutText))
			}
		}
		if second == nil {
			second = fallbackErr.diagnostics
			if second != nil {
				second.write([]byte(stderrText))
			}
		}
	}
	if first != nil && second != nil {
		diagnostics, truncated := finishCommandDiagnostics(first, second, exitCode != 0 || timedOut || cancelled || ignoresFailure)
		payload["diagnostics"] = diagnostics
		payload["diagnosticCount"] = len(diagnostics)
		payload["diagnosticsTruncated"] = truncated
		if first.tests != nil && second.tests != nil {
			testExecutionStatus, failures, failuresTruncated := finishCommandTests(first.tests, second.tests)
			payload["testExecutionStatus"] = testExecutionStatus
			if verificationStatus == "passed" && (testExecutionStatus == "no_tests" || testExecutionStatus == "all_skipped" || testExecutionStatus == "collected") {
				payload["verificationStatus"] = testExecutionStatus
			}
			if verificationStatus == "passed" && testExecutionStatus == "unknown" {
				payload["verificationStatus"] = "completed"
			}
			payload["testFailures"] = failures
			payload["testFailureCount"] = len(failures)
			payload["testFailuresTruncated"] = failuresTruncated
		}
	}
	out = toolJSON(out, ok, payload)
	if ok {
		out.SummaryKind = SummaryReturnedFields
		out.SummaryCount = len(payload)
	}
	return out
}

func commandActualExecution(execution *commandExecution) string {
	if execution != nil && execution.Sandboxed {
		return commandExecutionLabel(true)
	}
	return commandExecutionLabel(false)
}

func commandExecutionLabel(sandboxed bool) string {
	if sandboxed {
		return string(CommandExecutionSandbox)
	}
	return string(CommandExecutionHost)
}

func RequestedCommandExecution(raw json.RawMessage) (CommandExecutionMode, error) {
	args, err := decodeCommandRunArgs(raw)
	if err != nil {
		return "", err
	}
	return args.Execution, nil
}

func CommandBoundaryFailure(call Call, risk ToolRisk) (Result, bool) {
	requested, err := RequestedCommandExecution(call.Args)
	if err != nil || requested == CommandExecutionHost {
		return Result{}, false
	}
	out := Result{CallID: call.CallID, Name: call.Name}
	if len(risk.requiredProjectPaths) > 0 {
		var tempPaths, readOnlyPaths, otherPaths []string
		for _, path := range risk.requiredProjectPaths {
			switch {
			case isSharedSystemTempPath(path):
				tempPaths = append(tempPaths, path)
			case isPathInReadOnlyRoots(call.ReadOnlyRoots, path):
				readOnlyPaths = append(readOnlyPaths, path)
			default:
				otherPaths = append(otherPaths, path)
			}
		}
		detail := commandBoundaryProjectDetail(len(tempPaths) > 0, len(readOnlyPaths) > 0, len(otherPaths) > 0)
		payload := map[string]any{
			"ok":        false,
			"reason":    "additional_project_access_required",
			"detail":    detail,
			"execution": string(CommandExecutionSandbox),
			"paths":     risk.requiredProjectPaths,
		}
		if dirs := commandProjectDirSuggestions(otherPaths); len(dirs) > 0 {
			payload["projectDirs"] = dirs
		}
		return toolJSON(out, false, payload), true
	}
	if risk.hostAccessRequired {
		detail := "command requires host access; retry with execution=host and an explicit host_access_reason"
		if runtime.GOOS == "windows" {
			detail = "The Windows project sandbox is unavailable. Retry the same command with execution=host and an explicit host_access_reason. Ask/Auto requires approval for each invocation. Do not switch to Full Access."
		}
		payload := map[string]any{
			"ok":        false,
			"reason":    "host_access_required",
			"detail":    detail,
			"execution": string(CommandExecutionSandbox),
		}
		return toolJSON(out, false, payload), true
	}
	return Result{}, false
}

func commandBoundaryProjectDetail(hasTemp, hasReadOnly, hasOther bool) string {
	switch {
	case hasTemp && !hasReadOnly && !hasOther:
		return "command references the shared system temp directory (/tmp) outside the sandbox; use $TMPDIR in commands and scope=temp with the same relative path in file tools instead of requesting /tmp access. Request /tmp with " + RequestCapability + " only if the user explicitly asked to access an existing file there"
	case hasReadOnly && !hasTemp && !hasOther:
		return "command references built-in read-only files outside the authorized project directories; read them directly with " + FileSlice + ", " + FileList + ", or " + FileSearch + ` (scope="project") instead of requesting directory access with ` + RequestCapability
	case hasTemp || hasReadOnly:
		var parts []string
		if hasTemp {
			parts = append(parts, "replace temporary /tmp paths with $TMPDIR (shared with scope=temp in file tools)")
		}
		if hasReadOnly {
			parts = append(parts, "read built-in read-only files directly with "+FileSlice+", "+FileList+", or "+FileSearch+` (scope="project")`)
		}
		if hasOther {
			parts = append(parts, "request only the remaining directories with "+RequestCapability+" before retrying inside the sandbox")
		} else {
			parts = append(parts, "do not request directory access with "+RequestCapability)
		}
		return "command references paths outside the authorized project directories; " + strings.Join(parts, "; ")
	default:
		return "command references paths outside the authorized project directories; request those directories with " + RequestCapability + " and retry inside the sandbox"
	}
}

func commandProjectDirSuggestions(paths []string) []string {
	var dirs []string
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" || !filepath.IsAbs(path) {
			continue
		}
		dir := path
		if info, err := os.Stat(path); err == nil {
			if !info.IsDir() {
				dir = filepath.Dir(path)
			}
		} else {
			dir = filepath.Dir(path)
		}
		dirs = append(dirs, dir)
	}
	return compactRiskPaths(dirs...)
}

type commandProgressWriter struct {
	ctx         context.Context
	stream      string
	destination *truncatingBuffer

	mu        sync.Mutex
	pending   []byte
	timer     *time.Timer
	accepted  int
	truncated bool
	closed    bool
}

func newCommandProgressWriter(ctx context.Context, stream string, destination *truncatingBuffer) *commandProgressWriter {
	return &commandProgressWriter{ctx: ctx, stream: stream, destination: destination}
}

func (w *commandProgressWriter) Write(p []byte) (int, error) {
	written, err := w.destination.Write(p)
	if written == 0 {
		return written, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return written, err
	}
	remaining := commandLiveOutputLimit - w.accepted
	if remaining > 0 {
		count := min(written, remaining)
		w.pending = append(w.pending, p[:count]...)
		w.accepted += count
	}
	if written > remaining && !w.truncated {
		w.pending = append(w.pending, []byte("\n... live output truncated ...\n")...)
		w.truncated = true
	}
	if len(w.pending) >= commandLiveFlushBytes {
		w.flushLocked()
	} else if len(w.pending) > 0 && w.timer == nil {
		w.timer = time.AfterFunc(commandLiveFlushDelay, w.flush)
	}
	return written, err
}

func (w *commandProgressWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.flushLocked()
}

func (w *commandProgressWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timer = nil
	w.flushLocked()
}

func (w *commandProgressWriter) flushLocked() {
	if len(w.pending) == 0 {
		return
	}
	content := strings.ToValidUTF8(string(w.pending), "�")
	w.pending = nil
	EmitProgress(w.ctx, Progress{Stream: w.stream, Content: content})
}

type truncatingBuffer struct {
	diagnostics *commandDiagnosticCollector
	artifact    *commandOutputArtifact
	head        []byte
	tail        []byte
	headLimit   int
	tailLimit   int
	total       int
}

func newTruncatingBuffer(limit int) *truncatingBuffer {
	if limit < 2 {
		limit = 2
	}
	return &truncatingBuffer{headLimit: limit / 2, tailLimit: limit - limit/2}
}

func (b *truncatingBuffer) Write(p []byte) (int, error) {
	written := len(p)
	if b.diagnostics != nil {
		b.diagnostics.write(p)
	}
	if b.artifact != nil && b.total+written > b.headLimit+b.tailLimit {
		b.artifact.write(b.head, b.tail, p)
	}
	b.total += written
	if len(b.head) < b.headLimit {
		count := min(len(p), b.headLimit-len(b.head))
		b.head = append(b.head, p[:count]...)
		p = p[count:]
	}
	if len(p) > 0 {
		b.tail = append(b.tail, p...)
		if len(b.tail) > b.tailLimit {
			b.tail = append(b.tail[:0], b.tail[len(b.tail)-b.tailLimit:]...)
		}
	}
	return written, nil
}

func (b *truncatingBuffer) String() string {
	const marker = "\n... output truncated ...\n"
	if !b.Truncated() {
		return strings.ToValidUTF8(string(append(append([]byte(nil), b.head...), b.tail...)), "�")
	}
	return strings.ToValidUTF8(string(b.head)+marker+string(b.tail), "�")
}

func (b *truncatingBuffer) Truncated() bool {
	return b.total > b.headLimit+b.tailLimit
}
