package tool

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/creack/pty"
	"github.com/teatak/pudding-core/internal/store"
)

const (
	backgroundProcessPerSessionLimit = 4
	backgroundProcessGlobalLimit     = 32
	foregroundProcessPerSessionLimit = 4
	foregroundProcessGlobalLimit     = 32
	backgroundProcessOutputLimit     = 1 << 20
	backgroundProcessPollDefault     = 64 << 10
	backgroundProcessPollMin         = 1 << 10
	backgroundProcessPollMax         = 256 << 10
	backgroundProcessPollWaitMax     = 10 * time.Minute
	backgroundProcessRetentionTTL    = 30 * time.Minute
	backgroundProcessStopWait        = 2 * time.Second
	backgroundProcessPTYDrainTimeout = time.Second
	backgroundProcessInputMax        = 64 << 10
	backgroundProcessInputTimeout    = 5 * time.Second
	backgroundProcessTTYColumns      = 100
	backgroundProcessTTYRows         = 30
)

var ErrBackgroundProcessNotFound = errors.New("background process not found")

type BackgroundProcessSnapshot struct {
	ProcessID           string                      `json:"processID"`
	TurnID              string                      `json:"turnID,omitempty"`
	CallID              string                      `json:"callID,omitempty"`
	Status              string                      `json:"status"`
	Running             bool                        `json:"running"`
	CWD                 string                      `json:"cwd"`
	Command             string                      `json:"command"`
	Shell               string                      `json:"shell,omitempty"`
	ExitCode            *int                        `json:"exitCode,omitempty"`
	Signal              string                      `json:"signal,omitempty"`
	StartedAt           time.Time                   `json:"startedAt"`
	FinishedAt          *time.Time                  `json:"finishedAt,omitempty"`
	Reason              string                      `json:"reason,omitempty"`
	Error               string                      `json:"error,omitempty"`
	Execution           string                      `json:"execution"`
	SandboxKind         string                      `json:"sandboxKind,omitempty"`
	SandboxDenied       bool                        `json:"sandboxDenied,omitempty"`
	TTY                 bool                        `json:"tty,omitempty"`
	VerificationWarning *CommandVerificationWarning `json:"verificationWarning,omitempty"`
}

type BackgroundProcessOutputChunk struct {
	Offset  int64  `json:"offset"`
	Stream  string `json:"stream"`
	Content string `json:"content"`
}

type BackgroundProcessLogSnapshot struct {
	Process      BackgroundProcessSnapshot      `json:"process"`
	Output       []BackgroundProcessOutputChunk `json:"output"`
	OldestOffset int64                          `json:"oldestOffset"`
	NextOffset   int64                          `json:"nextOffset"`
	TailOffset   int64                          `json:"tailOffset"`
	Truncated    bool                           `json:"truncated"`
	HasMore      bool                           `json:"hasMore"`
}

type BackgroundProcessEvent struct {
	SessionID string
	Phase     string
	Process   BackgroundProcessSnapshot
}

const (
	BackgroundProcessStarted  = "started"
	BackgroundProcessFinished = "finished"
	BackgroundProcessStopped  = "stopped"
	BackgroundProcessRemoved  = "removed"
)

type commandSessionArgs struct {
	Action    string `json:"action"`
	ProcessID string `json:"process_id"`
	Offset    int64  `json:"offset,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
	TailBytes int    `json:"tail_bytes,omitempty"`
	WaitMS    int    `json:"wait_ms,omitempty"`
	Data      string `json:"data,omitempty"`
}

type backgroundProcessManager struct {
	mu                  sync.Mutex
	commands            commandRunner
	processes           map[string]*backgroundProcess
	runningBySession    map[string]int
	runningTotal        int
	foregroundBySession map[string]int
	foregroundTotal     int
	closed              bool
	retentionTTL        time.Duration
	events              func(BackgroundProcessEvent)
}

type backgroundProcess struct {
	foreground  *foregroundCommand
	finalResult *Result // set before publishing completion; guarded by mu
	manager     *backgroundProcessManager
	id          string
	sessionID   string
	turnID      string
	callID      string
	cwd         string
	command     string
	shell       string
	cmd         *exec.Cmd
	done        chan struct{}
	sandboxed   bool
	sandboxKind string
	tty         bool
	stdin       io.WriteCloser
	pty         backgroundProcessPTY
	ptyReadDone chan struct{}
	inputMu     sync.Mutex
	signalMu    sync.Mutex
	signalsDone bool // guarded by signalMu; never signal this command again

	mu                   sync.Mutex
	running              bool
	exitCode             *int
	signal               string
	reason               string
	errorText            string
	sandboxDenied        bool
	sandboxDenialOutput  bool
	sandboxDetectionTail string
	startedAt            time.Time
	finishedAt           time.Time
	expiryTimer          *time.Timer
	requestedStopReason  string
	output               backgroundProcessOutputBuffer
	outputChanged        chan struct{} // guarded by mu; broadcasts newly readable output

	counted bool // guarded by manager.mu
}

type backgroundProcessOutputChunk = BackgroundProcessOutputChunk

type backgroundProcessOutputBuffer struct {
	chunks     []backgroundProcessOutputChunk
	baseOffset int64
	nextOffset int64
	bytes      int
	pending    map[string][]byte
}

type backgroundProcessWriter struct {
	process *backgroundProcess
	stream  string
}

type backgroundProcessPTY interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
}

func newBackgroundProcessManager(retentionTTL time.Duration, runners ...commandRunner) *backgroundProcessManager {
	if retentionTTL <= 0 {
		retentionTTL = backgroundProcessRetentionTTL
	}
	commands := newDirectCommandRunner()
	if len(runners) > 0 && runners[0] != nil {
		commands = runners[0]
	}
	return &backgroundProcessManager{
		commands:            commands,
		processes:           make(map[string]*backgroundProcess),
		runningBySession:    make(map[string]int),
		foregroundBySession: make(map[string]int),
		retentionTTL:        retentionTTL,
	}
}

func (r *BuiltinRunner) commandStart(ctx context.Context, call Call, args commandRunArgs) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	if strings.TrimSpace(call.SessionID) == "" {
		return toolJSONError(out, "session_required", "background processes require a session")
	}

	resolvedCWD, err := resolveCommandCWD(call.ProjectDirs, args.CWD)
	if err != nil {
		return commandCWDFailure(out, err)
	}
	env, err := commandEnvironment(args.Env)
	if err != nil {
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	commandArgs := commandRunArgs{Scope: args.Scope, Command: args.Command, CWD: args.CWD, Env: args.Env}
	executable, invocationArgs, shell, err := commandInvocation(ctx, commandArgs)
	if err != nil {
		return commandShellFailure(out, err)
	}
	process, err := r.processes.Start(call.SessionID, call.TurnID, call.CallID, resolvedCWD, call.ProjectDirs, call.CommandSandbox, call.CommandStateKey, env, executable, invocationArgs, args.Command, shell, args.TTY)
	if err != nil {
		return backgroundProcessError(out, err)
	}
	payload := process.statePayload()
	out = toolJSON(out, true, payload)
	out.SummaryKind = SummaryReturnedFields
	out.SummaryCount = len(payload)
	return out
}

func (r *BuiltinRunner) commandSession(ctx context.Context, call Call) Result {
	out := Result{CallID: call.CallID, Name: call.Name}
	args, err := decodeCommandSessionArgs(call.Args)
	if err != nil {
		var argumentErr *toolArgumentError
		if errors.As(err, &argumentErr) {
			return toolArgumentFailure(out, argumentErr)
		}
		return toolJSONError(out, "invalid_arguments", err.Error())
	}
	if args.Action == "list" {
		if strings.TrimSpace(call.SessionID) == "" {
			return toolJSONError(out, "session_required", "background processes require a session")
		}
		processes := r.processes.List(call.SessionID, AllCommandProcesses)
		return withResultSummary(toolJSON(out, true, map[string]any{"ok": true, "processes": processes}), SummaryReturnedItems, len(processes))
	}
	process := r.processes.Get(call.SessionID, args.ProcessID)
	if process == nil {
		return toolJSONError(out, "process_not_found", "background process was not found for this session")
	}
	var payload map[string]any
	switch args.Action {
	case "poll":
		process.waitForPoll(ctx, args.Offset, time.Duration(args.WaitMS)*time.Millisecond)
		payload = process.pollPayload(args.Offset, args.MaxBytes, args.TailBytes)
		out.SummaryKind = SummaryReturnedItems
		if chunks, ok := payload["output"].([]backgroundProcessOutputChunk); ok {
			out.SummaryCount = len(chunks)
		}
	case "write":
		written, writeErr := process.writeInput(ctx, args.Data)
		if writeErr != nil {
			return toolJSONError(out, "input_failed", writeErr.Error())
		}
		payload = process.statePayload()
		payload["bytesWritten"] = written
		out.SummaryKind = SummaryReturnedFields
		out.SummaryCount = len(payload)
	case "stop":
		if stopErr := process.stop("stopped"); stopErr != nil {
			return toolJSONError(out, "stop_failed", stopErr.Error())
		}
		payload = process.statePayload()
		out.SummaryKind = SummaryReturnedFields
		out.SummaryCount = len(payload)
	}
	out = toolJSON(out, true, payload)
	return out
}

func decodeCommandSessionArgs(raw json.RawMessage) (commandSessionArgs, error) {
	var args commandSessionArgs
	if err := decodeToolArgumentObject(raw, &args, toolArgumentField{"action", "string"}); err != nil {
		return args, err
	}
	args.Action = strings.TrimSpace(args.Action)
	args.ProcessID = strings.TrimSpace(args.ProcessID)
	allowedFields := []string{"action"}
	switch args.Action {
	case "list":
	case "poll":
		allowedFields = append(allowedFields, "process_id", "offset", "max_bytes", "tail_bytes", "wait_ms")
	case "write":
		allowedFields = append(allowedFields, "process_id", "data")
	case "stop":
		allowedFields = append(allowedFields, "process_id")
	default:
		return args, errors.New("action must be list, poll, write, or stop")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return args, err
	}
	for _, field := range []string{"process_id", "data", "offset", "max_bytes", "tail_bytes", "wait_ms"} {
		if _, present := fields[field]; present && !slices.Contains(allowedFields, field) {
			return args, &toolArgumentError{
				kind: "invalid_field", field: field, receivedBytes: len(raw), allowedFields: allowedFields,
				detail: field + " is not supported for action=" + args.Action,
				hint:   "Use only " + strings.Join(allowedFields, ", ") + " for this action. To send stdin, use action=write with data.",
			}
		}
	}
	if args.Action == "list" {
		return args, nil
	}
	if args.ProcessID == "" {
		return args, errors.New("process_id is required")
	}
	if args.Action == "write" {
		if args.Data == "" {
			return args, errors.New("data is required for write")
		}
		if len(args.Data) > backgroundProcessInputMax {
			return args, errors.New("data must not exceed 65536 bytes")
		}
		return args, nil
	}
	if args.Action == "stop" {
		return args, nil
	}
	if args.TailBytes < 0 || args.TailBytes > backgroundProcessPollMax || (args.TailBytes > 0 && args.TailBytes < backgroundProcessPollMin) {
		return args, errors.New("tail_bytes must be 0 or between 1024 and 262144")
	}
	if args.TailBytes > 0 {
		for _, field := range []string{"offset", "max_bytes", "wait_ms"} {
			if _, exists := fields[field]; exists {
				return args, errors.New("tail_bytes reads the current tail immediately; omit offset, max_bytes and wait_ms")
			}
		}
	}
	if args.Offset < 0 {
		return args, errors.New("offset must be non-negative")
	}
	if args.MaxBytes == 0 {
		args.MaxBytes = backgroundProcessPollDefault
	}
	if args.MaxBytes < backgroundProcessPollMin || args.MaxBytes > backgroundProcessPollMax {
		return args, errors.New("max_bytes must be between 1024 and 262144")
	}
	if args.WaitMS < 0 || args.WaitMS > int(backgroundProcessPollWaitMax/time.Millisecond) {
		return args, errors.New("wait_ms must be between 0 and 600000")
	}
	return args, nil
}

func (m *backgroundProcessManager) Start(sessionID, turnID, callID, cwd string, projectDirs []string, sandboxMode CommandSandboxMode, stateKey string, env []string, executable string, invocationArgs []string, command, shell string, tty bool) (*backgroundProcess, error) {
	if tty && runtime.GOOS == "windows" {
		return nil, errors.New("interactive command sessions are unavailable on Windows")
	}
	execution, err := m.commands.Prepare(commandSpec{
		Executable:  executable,
		Args:        invocationArgs,
		CWD:         cwd,
		Env:         env,
		SessionID:   sessionID,
		ProjectDirs: projectDirs,
		SandboxMode: sandboxMode,
		StateKey:    stateKey,
	})
	if err != nil {
		return nil, err
	}
	return m.startPrepared(sessionID, turnID, callID, cwd, command, shell, tty, execution, nil)
}

func (m *backgroundProcessManager) startPrepared(sessionID, turnID, callID, cwd, command, shell string, tty bool, execution *commandExecution, foreground *foregroundCommand) (*backgroundProcess, error) {
	var err error
	cmd := execution.Cmd
	process := &backgroundProcess{
		manager:     m,
		id:          store.NewID("proc"),
		sessionID:   sessionID,
		turnID:      strings.TrimSpace(turnID),
		callID:      strings.TrimSpace(callID),
		cwd:         cwd,
		command:     command,
		shell:       shell,
		cmd:         cmd,
		done:        make(chan struct{}),
		sandboxed:   execution.Sandboxed,
		sandboxKind: execution.SandboxKind,
		tty:         tty,
		running:     true,
		startedAt:   time.Now(),
		foreground:  foreground,
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		process.closeInput()
		return nil, errors.New("background process manager is closed")
	}
	// Foreground work, including yielded commands, has a separate bounded
	// allowance so persistent services cannot consume its execution slots.
	if foreground != nil && m.foregroundBySession[sessionID] >= foregroundProcessPerSessionLimit {
		m.mu.Unlock()
		return nil, errors.New("foreground process limit reached for this session")
	}
	if foreground != nil && m.foregroundTotal >= foregroundProcessGlobalLimit {
		m.mu.Unlock()
		return nil, errors.New("global foreground process limit reached")
	}
	backgroundCount := m.runningBySession[sessionID] - m.foregroundBySession[sessionID]
	if foreground == nil && backgroundCount >= backgroundProcessPerSessionLimit {
		m.mu.Unlock()
		process.closeInput()
		return nil, errors.New("background process limit reached for this session")
	}
	if foreground == nil && m.runningTotal-m.foregroundTotal >= backgroundProcessGlobalLimit {
		m.mu.Unlock()
		process.closeInput()
		return nil, errors.New("global background process limit reached")
	}
	// Rejected commands never reach exec.Cmd.Start, which owns closing the
	// child side of StdinPipe. Allocate it only after admission succeeds.
	if !tty && foreground == nil {
		stdin, stdinErr := cmd.StdinPipe()
		if stdinErr != nil {
			m.mu.Unlock()
			return nil, stdinErr
		}
		process.stdin = stdin
		cmd.Stdout = backgroundProcessWriter{process: process, stream: ProgressStdout}
		cmd.Stderr = backgroundProcessWriter{process: process, stream: ProgressStderr}
	}
	if foreground != nil {
		cmd.Stdout = io.MultiWriter(backgroundProcessWriter{process: process, stream: ProgressStdout}, foreground.stdout)
		cmd.Stderr = io.MultiWriter(backgroundProcessWriter{process: process, stream: ProgressStderr}, foreground.stderr)
	}
	evicted := m.evictFinishedLocked()
	process.counted = true
	m.processes[process.id] = process
	m.runningBySession[sessionID]++
	m.runningTotal++
	if foreground != nil {
		m.foregroundBySession[sessionID]++
		m.foregroundTotal++
	}
	if tty {
		configureCommandPTY(cmd)
		ptmx, startErr := pty.StartWithSize(cmd, &pty.Winsize{Cols: backgroundProcessTTYColumns, Rows: backgroundProcessTTYRows})
		if startErr == nil {
			ptmx, startErr = prepareBackgroundProcessPTY(ptmx)
			if startErr != nil {
				_ = terminateCommandProcess(cmd)
				_ = cmd.Wait()
			} else {
				process.stdin = ptmx
				process.pty = ptmx
			}
		}
		err = startErr
	} else if err = cmd.Start(); err == nil {
		if err = attachCommandProcess(cmd); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	if err != nil {
		delete(m.processes, process.id)
		m.releaseCountLocked(process)
		m.mu.Unlock()
		process.closeInput()
		for _, finished := range evicted {
			finished.cancelExpiry()
			finished.emit(BackgroundProcessRemoved)
		}
		return nil, err
	}
	m.mu.Unlock()
	for _, finished := range evicted {
		finished.cancelExpiry()
		finished.emit(BackgroundProcessRemoved)
	}
	process.emit(BackgroundProcessStarted)
	if tty {
		process.ptyReadDone = make(chan struct{})
		go process.readPTYOutput()
	}
	go process.wait()
	return process, nil
}

func (m *backgroundProcessManager) Get(sessionID, processID string) *backgroundProcess {
	m.mu.Lock()
	defer m.mu.Unlock()
	process := m.processes[strings.TrimSpace(processID)]
	if process == nil || process.sessionID != strings.TrimSpace(sessionID) {
		return nil
	}
	return process
}

func (m *backgroundProcessManager) List(sessionID string, scope CommandProcessScope) []BackgroundProcessSnapshot {
	sessionID = strings.TrimSpace(sessionID)
	m.mu.Lock()
	processes := make([]*backgroundProcess, 0)
	for _, process := range m.processes {
		if process.sessionID == sessionID && (scope == AllCommandProcesses || process.foreground == nil) {
			processes = append(processes, process)
		}
	}
	m.mu.Unlock()

	items := make([]BackgroundProcessSnapshot, 0, len(processes))
	for _, process := range processes {
		items = append(items, process.snapshot())
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Running != items[j].Running {
			return items[i].Running
		}
		return items[i].StartedAt.After(items[j].StartedAt)
	})
	return items
}

func (m *backgroundProcessManager) Count(sessionID string, scope CommandProcessScope) int {
	sessionID = strings.TrimSpace(sessionID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if scope == ExplicitBackgroundProcesses {
		return m.runningBySession[sessionID] - m.foregroundBySession[sessionID]
	}
	return m.runningBySession[sessionID]
}

func (m *backgroundProcessManager) Read(sessionID, processID string, offset int64, maxBytes, tailBytes int) (BackgroundProcessLogSnapshot, error) {
	process := m.Get(sessionID, processID)
	if process == nil {
		return BackgroundProcessLogSnapshot{}, ErrBackgroundProcessNotFound
	}
	if offset < 0 {
		return BackgroundProcessLogSnapshot{}, errors.New("offset must be non-negative")
	}
	if maxBytes == 0 {
		maxBytes = backgroundProcessPollDefault
	}
	if maxBytes < backgroundProcessPollMin || maxBytes > backgroundProcessPollMax {
		return BackgroundProcessLogSnapshot{}, errors.New("max_bytes must be between 1024 and 262144")
	}
	if tailBytes < 0 || tailBytes > backgroundProcessPollMax || (tailBytes > 0 && tailBytes < backgroundProcessPollMin) {
		return BackgroundProcessLogSnapshot{}, errors.New("tail_bytes must be 0 or between 1024 and 262144")
	}
	return process.logSnapshot(offset, maxBytes, tailBytes), nil
}

func (m *backgroundProcessManager) Stop(sessionID, processID string) (BackgroundProcessSnapshot, error) {
	process := m.Get(sessionID, processID)
	if process == nil {
		return BackgroundProcessSnapshot{}, ErrBackgroundProcessNotFound
	}
	if err := process.stop("stopped"); err != nil {
		return BackgroundProcessSnapshot{}, err
	}
	return process.snapshot(), nil
}

func (m *backgroundProcessManager) CloseSession(sessionID string) {
	m.closeMatching(func(process *backgroundProcess) bool { return process.sessionID == sessionID }, "session_closed")
}

func (m *backgroundProcessManager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	m.mu.Unlock()
	m.closeMatching(func(*backgroundProcess) bool { return true }, "daemon_closed")
	return nil
}

func (m *backgroundProcessManager) closeMatching(match func(*backgroundProcess) bool, reason string) {
	m.mu.Lock()
	processes := make([]*backgroundProcess, 0)
	for id, process := range m.processes {
		if !match(process) {
			continue
		}
		processes = append(processes, process)
		delete(m.processes, id)
		// wait() releases the quota after process-group and output cleanup,
		// even though this process is no longer listed for the closed session.
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, process := range processes {
		wg.Add(1)
		go func(process *backgroundProcess) {
			defer wg.Done()
			process.cancelExpiry()
			_ = process.stop(reason)
			process.cancelExpiry()
		}(process)
	}
	wg.Wait()
}

func (m *backgroundProcessManager) expireFinished(process *backgroundProcess) {
	process.mu.Lock()
	if process.running {
		process.expiryTimer = nil
		process.mu.Unlock()
		return
	}
	process.expiryTimer = nil
	process.mu.Unlock()
	if m.remove(process) {
		process.emit(BackgroundProcessRemoved)
	}
}

func (m *backgroundProcessManager) evictFinishedLocked() []*backgroundProcess {
	var evicted []*backgroundProcess
	for len(m.processes) >= backgroundProcessGlobalLimit {
		var oldest *backgroundProcess
		for _, candidate := range m.processes {
			if candidate.counted || (oldest != nil && !candidate.startedAt.Before(oldest.startedAt)) {
				continue
			}
			oldest = candidate
		}
		if oldest == nil {
			break
		}
		delete(m.processes, oldest.id)
		evicted = append(evicted, oldest)
	}
	return evicted
}

func (m *backgroundProcessManager) markFinished(process *backgroundProcess) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseCountLocked(process)
}

func (m *backgroundProcessManager) remove(process *backgroundProcess) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.processes[process.id] != process {
		return false
	}
	delete(m.processes, process.id)
	m.releaseCountLocked(process)
	return true
}

func (m *backgroundProcessManager) releaseCountLocked(process *backgroundProcess) {
	if !process.counted {
		return
	}
	process.counted = false
	if process.foreground != nil {
		m.foregroundTotal--
		if m.foregroundBySession[process.sessionID] <= 1 {
			delete(m.foregroundBySession, process.sessionID)
		} else {
			m.foregroundBySession[process.sessionID]--
		}
	}
	if m.runningTotal > 0 {
		m.runningTotal--
	}
	if m.runningBySession[process.sessionID] <= 1 {
		delete(m.runningBySession, process.sessionID)
	} else {
		m.runningBySession[process.sessionID]--
	}
}

func (p *backgroundProcess) emit(phase string) {
	// The desktop process panel tracks only commands started with background=true.
	if p.foreground != nil || p.manager.events == nil {
		return
	}
	p.manager.events(BackgroundProcessEvent{SessionID: p.sessionID, Phase: phase, Process: p.snapshot()})
}

func (p *backgroundProcess) wait() {
	var waitErr error
	if backgroundProcessOwnsGroup {
		// Keep the exited leader unreaped until its process group has been
		// terminated. Its PID still belongs to us, so the group ID cannot be
		// reused between observing exit and signalling the remaining children.
		waitErr = waitForBackgroundProcessExit(p.cmd)
		p.signalMu.Lock()
		waitErr = errors.Join(waitErr, terminateBackgroundProcessGroup(p.cmd, waitErr == nil))
		p.signalsDone = true
		p.signalMu.Unlock()
	}
	waitErr = errors.Join(waitErr, p.cmd.Wait())
	p.signalMu.Lock()
	p.signalsDone = true
	cleanupErr := releaseCommandProcess(p.cmd)
	waitErr = errors.Join(waitErr, cleanupErr)
	p.signalMu.Unlock()
	if p.ptyReadDone != nil {
		// exec.Cmd joins its pipe writers, but the PTY reader is ours. Drain
		// it before closing the master or publishing the final output/state.
		// A descendant may retain the slave after this command exits, so the
		// pollable master bounds the drain and makes Close interrupt its Read.
		p.inputMu.Lock()
		terminal := p.pty
		p.inputMu.Unlock()
		if terminal != nil {
			if err := terminal.SetReadDeadline(time.Now().Add(backgroundProcessPTYDrainTimeout)); err != nil {
				p.closeInput()
			}
		}
		<-p.ptyReadDone
	}
	p.closeInput()
	exitCode := -1
	if p.cmd.ProcessState != nil {
		exitCode = p.cmd.ProcessState.ExitCode()
	}
	now := time.Now()
	p.mu.Lock()
	// Both exec's pipe writers and our PTY reader have reached EOF (or the
	// bounded drain deadline); incomplete final runes can now be replaced.
	p.output.Finish()
	reason := "exited"
	stopped := p.requestedStopReason != ""
	switch {
	case stopped:
		reason = p.requestedStopReason
	case cleanupErr != nil:
		reason = "process_cleanup_failed"
	case waitErr != nil:
		reason = "non_zero_exit"
	}
	p.mu.Unlock()
	// Output delivery and mutation callbacks may themselves inspect processes.
	// Complete them without holding the state lock, before publishing exit.
	var finalResult *Result
	if p.foreground != nil {
		result := p.foreground.complete(exitCode, reason, waitErr, now.Sub(p.startedAt))
		finalResult = &result
	}
	p.mu.Lock()
	p.exitCode = &exitCode
	p.signal = commandProcessSignal(p.cmd)
	p.finishedAt = now
	p.reason = reason
	if waitErr != nil {
		p.errorText = waitErr.Error()
	}
	if p.sandboxed && (commandSandboxDenied(p.sandboxDetectionTail+"\n"+p.errorText, waitErr) || (waitErr != nil && p.sandboxDenialOutput)) {
		p.sandboxDenied = true
	}
	p.finalResult = finalResult
	p.running = false
	p.scheduleRetentionLocked()
	p.mu.Unlock()
	p.manager.markFinished(p)
	close(p.done)
	phase := BackgroundProcessFinished
	if stopped {
		phase = BackgroundProcessStopped
	}
	p.emit(phase)
}

func (p *backgroundProcess) readPTYOutput() {
	defer close(p.ptyReadDone)
	buffer := make([]byte, 32<<10)
	writer := backgroundProcessWriter{process: p, stream: ProgressStdout}
	for {
		p.inputMu.Lock()
		reader := p.pty
		p.inputMu.Unlock()
		if reader == nil {
			return
		}
		n, err := reader.Read(buffer)
		if n > 0 {
			_, _ = writer.Write(buffer[:n])
		}
		if err != nil {
			return
		}
	}
}

func (p *backgroundProcess) writeInput(ctx context.Context, data string) (int, error) {
	if len(data) > backgroundProcessInputMax {
		return 0, errors.New("data must not exceed 65536 bytes")
	}
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	p.mu.Lock()
	running := p.running
	p.mu.Unlock()
	if !running {
		return 0, errors.New("command session is not running")
	}
	if p.stdin == nil {
		return 0, errors.New("command session input is closed")
	}
	deadline := time.Now().Add(backgroundProcessInputTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if writer, ok := p.stdin.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = writer.SetWriteDeadline(deadline)
		defer writer.SetWriteDeadline(time.Time{})
	}
	return io.WriteString(p.stdin, data)
}

func (p *backgroundProcess) closeInput() {
	p.inputMu.Lock()
	stdin := p.stdin
	p.stdin = nil
	p.pty = nil
	p.inputMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
}

func (p *backgroundProcess) stop(reason string) error {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return nil
	}
	if p.requestedStopReason == "" {
		p.requestedStopReason = reason
	}
	done := p.done
	p.mu.Unlock()

	p.signalStop(false)
	select {
	case <-done:
		return nil
	case <-time.After(backgroundProcessStopWait):
	}
	p.signalStop(true)
	select {
	case <-done:
		return nil
	case <-time.After(backgroundProcessStopWait):
		return errors.New("background process did not stop in time")
	}
}

func (p *backgroundProcess) signalStop(force bool) {
	p.signalMu.Lock()
	defer p.signalMu.Unlock()
	if p.signalsDone {
		return
	}
	if force {
		_ = terminateCommandProcess(p.cmd)
	} else {
		_ = requestCommandProcessStop(p.cmd)
	}
}

func (p *backgroundProcess) waitForPoll(ctx context.Context, offset int64, wait time.Duration) {
	if wait <= 0 {
		return
	}
	p.mu.Lock()
	// Return unread output immediately. Stale or future cursors also return
	// immediately so Read can report truncation or correct the cursor.
	if !p.running || offset != p.output.nextOffset {
		p.mu.Unlock()
		return
	}
	if p.outputChanged == nil {
		p.outputChanged = make(chan struct{})
	}
	changed, done := p.outputChanged, p.done
	p.mu.Unlock()
	waitForCommandUpdate(ctx, wait, done, changed)
}

func waitForCommandUpdate(ctx context.Context, wait time.Duration, done, changed <-chan struct{}) {
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-changed:
	case <-done:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (p *backgroundProcess) pollPayload(offset int64, maxBytes, tailBytes int) map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	chunks, nextOffset, truncated, hasMore := p.readOutputLocked(offset, maxBytes, tailBytes)
	payload := p.statePayloadLocked()
	if tailBytes > 0 {
		// The caller requested a bounded tail, so do not duplicate the full
		// foreground captures alongside it. Outcome and artifacts stay available.
		delete(payload, "stdout")
		delete(payload, "stderr")
		delete(payload, "stdoutTruncated")
		delete(payload, "stderrTruncated")
	}
	payload["output"] = chunks
	payload["oldestOffset"] = p.output.baseOffset
	payload["nextOffset"] = nextOffset
	payload["tailOffset"] = p.output.nextOffset
	payload["truncated"] = truncated
	payload["hasMore"] = hasMore
	return payload
}

func (p *backgroundProcess) logSnapshot(offset int64, maxBytes, tailBytes int) BackgroundProcessLogSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	chunks, nextOffset, truncated, hasMore := p.readOutputLocked(offset, maxBytes, tailBytes)
	return BackgroundProcessLogSnapshot{
		Process:      p.snapshotLocked(),
		Output:       chunks,
		OldestOffset: p.output.baseOffset,
		NextOffset:   nextOffset,
		TailOffset:   p.output.nextOffset,
		Truncated:    truncated,
		HasMore:      hasMore,
	}
}

// Caller holds p.mu so tail selection and output cursors describe one snapshot.
func (p *backgroundProcess) readOutputLocked(offset int64, maxBytes, tailBytes int) ([]backgroundProcessOutputChunk, int64, bool, bool) {
	if tailBytes > 0 {
		offset = max(0, p.output.nextOffset-int64(tailBytes))
		maxBytes = tailBytes
	}
	return p.output.Read(offset, maxBytes)
}

func (p *backgroundProcess) statePayload() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statePayloadLocked()
}

func (p *backgroundProcess) statePayloadLocked() map[string]any {
	status := p.statusLocked()
	payload := map[string]any{
		"ok":        true,
		"processID": p.id,
		"status":    status,
		"running":   p.running,
		"cwd":       p.cwd,
		"startedAt": p.startedAt.UTC().Format(time.RFC3339Nano),
		"execution": commandExecutionLabel(p.sandboxed),
	}
	if p.sandboxKind != "" {
		payload["sandboxKind"] = p.sandboxKind
	}
	if p.sandboxDenied {
		payload["sandboxDenied"] = true
	}
	if p.turnID != "" {
		payload["turnID"] = p.turnID
	}
	if p.callID != "" {
		payload["callID"] = p.callID
	}
	payload["command"] = p.command
	if warning := commandPipelineWarning(p.command); warning != nil {
		payload["verificationWarning"] = warning
	}
	payload["shell"] = p.shell
	payload["tty"] = p.tty
	if p.exitCode != nil {
		payload["exitCode"] = *p.exitCode
	}
	if p.signal != "" {
		payload["signal"] = p.signal
	}
	if !p.finishedAt.IsZero() {
		payload["finishedAt"] = p.finishedAt.UTC().Format(time.RFC3339Nano)
	}
	if p.reason != "" {
		payload["reason"] = p.reason
	}
	if p.errorText != "" {
		payload["error"] = p.errorText
	}
	if p.foreground != nil {
		payload["background"] = false
		if p.finalResult != nil {
			var final map[string]any
			_ = json.Unmarshal([]byte(p.finalResult.Content), &final)
			for key, value := range final {
				if key != "ok" {
					payload[key] = value
				}
			}
		}
	}
	return payload
}

func (p *backgroundProcess) snapshot() BackgroundProcessSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotLocked()
}

func (p *backgroundProcess) snapshotLocked() BackgroundProcessSnapshot {
	item := BackgroundProcessSnapshot{
		ProcessID:           p.id,
		TurnID:              p.turnID,
		CallID:              p.callID,
		Status:              p.statusLocked(),
		Running:             p.running,
		CWD:                 p.cwd,
		Command:             p.command,
		Shell:               p.shell,
		Signal:              p.signal,
		StartedAt:           p.startedAt,
		Reason:              p.reason,
		Error:               p.errorText,
		Execution:           commandExecutionLabel(p.sandboxed),
		SandboxKind:         p.sandboxKind,
		SandboxDenied:       p.sandboxDenied,
		TTY:                 p.tty,
		VerificationWarning: commandPipelineWarning(p.command),
	}
	if p.exitCode != nil {
		exitCode := *p.exitCode
		item.ExitCode = &exitCode
	}
	if !p.finishedAt.IsZero() {
		finishedAt := p.finishedAt
		item.FinishedAt = &finishedAt
	}
	return item
}

func (p *backgroundProcess) statusLocked() string {
	if p.running {
		return "running"
	}
	if p.reason != "" {
		return p.reason
	}
	return "exited"
}

func (p *backgroundProcess) scheduleRetentionLocked() {
	if p.expiryTimer != nil {
		p.expiryTimer.Stop()
	}
	p.expiryTimer = time.AfterFunc(p.manager.retentionTTL, func() { p.manager.expireFinished(p) })
}

func (p *backgroundProcess) cancelExpiry() {
	p.mu.Lock()
	if p.expiryTimer != nil {
		p.expiryTimer.Stop()
		p.expiryTimer = nil
	}
	p.mu.Unlock()
}

func (w backgroundProcessWriter) Write(data []byte) (int, error) {
	w.process.mu.Lock()
	previousOffset := w.process.output.nextOffset
	w.process.output.Append(w.stream, data)
	if w.process.output.nextOffset != previousOffset && w.process.outputChanged != nil {
		close(w.process.outputChanged)
		w.process.outputChanged = nil
	}
	if w.process.sandboxed {
		const detectionTailLimit = 256
		scan := w.process.sandboxDetectionTail + string(data)
		if commandSandboxDenialOutput(scan) {
			w.process.sandboxDenialOutput = true
		}
		if len(scan) > detectionTailLimit {
			scan = scan[len(scan)-detectionTailLimit:]
		}
		w.process.sandboxDetectionTail = scan
	}
	w.process.mu.Unlock()
	return len(data), nil
}

func (b *backgroundProcessOutputBuffer) Append(stream string, data []byte) {
	if len(data) == 0 {
		return
	}
	if tail := b.pending[stream]; len(tail) != 0 {
		data = append(tail, data...)
		delete(b.pending, stream)
	}
	end := 0
	for end < len(data) && utf8.FullRune(data[end:]) {
		_, size := utf8.DecodeRune(data[end:])
		end += size
	}
	if end < len(data) {
		if b.pending == nil {
			b.pending = make(map[string][]byte)
		}
		// Copy at most three bytes; the writer may reuse its read buffer.
		b.pending[stream] = append([]byte(nil), data[end:]...)
	}
	b.appendContent(stream, strings.ToValidUTF8(string(data[:end]), "�"))
}

func (b *backgroundProcessOutputBuffer) Finish() {
	streams := make([]string, 0, len(b.pending))
	for stream := range b.pending {
		streams = append(streams, stream)
	}
	sort.Strings(streams)
	for _, stream := range streams {
		b.appendContent(stream, "�")
	}
	b.pending = nil
}

func (b *backgroundProcessOutputBuffer) appendContent(stream, content string) {
	if content == "" {
		return
	}
	chunk := backgroundProcessOutputChunk{Offset: b.nextOffset, Stream: stream, Content: content}
	size := len(content)
	b.nextOffset += int64(size)
	b.bytes += size
	b.chunks = append(b.chunks, chunk)
	b.trim()
}

func (b *backgroundProcessOutputBuffer) trim() {
	for b.bytes > backgroundProcessOutputLimit && len(b.chunks) > 0 {
		excess := b.bytes - backgroundProcessOutputLimit
		first := &b.chunks[0]
		if len(first.Content) <= excess {
			b.bytes -= len(first.Content)
			b.baseOffset = first.Offset + int64(len(first.Content))
			b.chunks = b.chunks[1:]
			continue
		}
		drop := utf8BoundaryAtOrAfter(first.Content, excess)
		first.Content = first.Content[drop:]
		first.Offset += int64(drop)
		b.bytes -= drop
		b.baseOffset = first.Offset
	}
	if len(b.chunks) == 0 {
		b.baseOffset = b.nextOffset
	}
}

func (b *backgroundProcessOutputBuffer) Read(offset int64, maxBytes int) ([]backgroundProcessOutputChunk, int64, bool, bool) {
	truncated := offset < b.baseOffset
	if offset < b.baseOffset {
		offset = b.baseOffset
	}
	if offset > b.nextOffset {
		offset = b.nextOffset
	}
	cursor := offset
	remaining := maxBytes
	out := make([]backgroundProcessOutputChunk, 0)
	for _, chunk := range b.chunks {
		chunkEnd := chunk.Offset + int64(len(chunk.Content))
		if chunkEnd <= cursor || remaining <= 0 {
			continue
		}
		start := 0
		if cursor > chunk.Offset {
			start = int(cursor - chunk.Offset)
			start = utf8BoundaryAtOrAfter(chunk.Content, start)
		}
		content := chunk.Content[start:]
		if len(content) > remaining {
			end := utf8BoundaryAtOrBefore(content, remaining)
			if end == 0 {
				break
			}
			content = content[:end]
		}
		chunkOffset := chunk.Offset + int64(start)
		out = append(out, backgroundProcessOutputChunk{Offset: chunkOffset, Stream: chunk.Stream, Content: content})
		cursor = chunkOffset + int64(len(content))
		remaining -= len(content)
	}
	return out, cursor, truncated, cursor < b.nextOffset
}

func utf8BoundaryAtOrAfter(value string, index int) int {
	if index <= 0 {
		return 0
	}
	if index >= len(value) {
		return len(value)
	}
	for index < len(value) && !utf8.RuneStart(value[index]) {
		index++
	}
	return index
}

func utf8BoundaryAtOrBefore(value string, index int) int {
	if index >= len(value) {
		return len(value)
	}
	for index > 0 && !utf8.RuneStart(value[index]) {
		index--
	}
	return index
}

func backgroundProcessError(out Result, err error) Result {
	reason := "start_failed"
	switch err.Error() {
	case "background process manager is closed":
		reason = "process_manager_closed"
	case "background process limit reached for this session", "foreground process limit reached for this session":
		reason = "session_process_limit"
	case "global background process limit reached", "global foreground process limit reached":
		reason = "global_process_limit"
	}
	return toolJSONError(out, reason, err.Error())
}

func (r *BuiltinRunner) CloseSession(sessionID string) {
	if r == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if r.processes != nil {
		r.processes.CloseSession(sessionID)
	}
	r.cleanupSessionScratch(sessionID)
	r.releaseComputerSession(sessionID)
	if sessionID != "" {
		r.patchMu.Lock()
		for key, prepared := range r.preparedPatches {
			if prepared.SessionID == sessionID {
				delete(r.preparedPatches, key)
			}
		}
		r.patchMu.Unlock()
	}
}

func (r *BuiltinRunner) ListCommandProcesses(sessionID string, scope CommandProcessScope) []BackgroundProcessSnapshot {
	if r == nil || r.processes == nil {
		return []BackgroundProcessSnapshot{}
	}
	return r.processes.List(sessionID, scope)
}

func (r *BuiltinRunner) RunningCommandCount(sessionID string, scope CommandProcessScope) int {
	if r == nil || r.processes == nil {
		return 0
	}
	return r.processes.Count(sessionID, scope)
}

func (r *BuiltinRunner) ReadBackgroundProcess(sessionID, processID string, offset int64, maxBytes, tailBytes int) (BackgroundProcessLogSnapshot, error) {
	if r == nil || r.processes == nil {
		return BackgroundProcessLogSnapshot{}, ErrBackgroundProcessNotFound
	}
	return r.processes.Read(sessionID, processID, offset, maxBytes, tailBytes)
}

func (r *BuiltinRunner) StopBackgroundProcess(sessionID, processID string) (BackgroundProcessSnapshot, error) {
	if r == nil || r.processes == nil {
		return BackgroundProcessSnapshot{}, ErrBackgroundProcessNotFound
	}
	return r.processes.Stop(sessionID, processID)
}

func (r *BuiltinRunner) Close() error {
	if r == nil || r.processes == nil {
		return nil
	}
	if err := r.processes.Close(); err != nil {
		return err
	}
	r.scratchMu.Lock()
	sessions := make([]string, 0, len(r.scratchSessions))
	for id := range r.scratchSessions {
		sessions = append(sessions, id)
	}
	r.scratchMu.Unlock()
	for _, id := range sessions {
		r.cleanupSessionScratch(id)
	}
	return nil
}
