package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultStderrBytes = 64 << 10

type processOptions struct {
	initializeTimeout time.Duration
	shutdownTimeout   time.Duration
	maxMessageBytes   int
	maxHeaderBytes    int
	stderrBytes       int
}

// Process is one initialized LSP subprocess. It is safe for concurrent use.
type Process struct {
	spec             ServerSpec
	cmd              *exec.Cmd
	stdin            io.WriteCloser
	stdout           io.ReadCloser
	reader           *frameReader
	maxMessageBytes  int
	shutdownTimeout  time.Duration
	rootURI          string
	positionEncoding string
	diagnostics      *diagnosticsCache
	stderr           *byteRing
	documentsMu      chan struct{}
	documents        map[string]documentState
	documentUse      uint64

	writeMu     chan struct{}
	operationMu chan struct{}
	leases      atomic.Int64
	killOnce    sync.Once
	mu          sync.Mutex
	pending     map[string]chan wireMessage
	err         error
	done        chan struct{}
	reaped      chan struct{}
	nextID      atomic.Int64
	endOnce     sync.Once
	closeMu     sync.Mutex
	closing     bool
}

func startProcess(ctx context.Context, spec ServerSpec, opts processOptions) (*Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Dir = spec.Dir
	if cmd.Dir == "" {
		cmd.Dir = spec.Key.LanguageRoot
	}
	if spec.Env == nil {
		cmd.Env = os.Environ()
	} else {
		cmd.Env = append([]string(nil), spec.Env...)
	}
	configureProcess(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lsp stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("lsp stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("lsp stderr: %w", err)
	}

	p := &Process{
		spec:             spec,
		cmd:              cmd,
		stdin:            stdin,
		stdout:           stdout,
		reader:           newFrameReader(stdout, opts.maxMessageBytes, opts.maxHeaderBytes),
		maxMessageBytes:  opts.maxMessageBytes,
		shutdownTimeout:  opts.shutdownTimeout,
		rootURI:          fileURI(spec.Key.LanguageRoot),
		positionEncoding: "utf-16",
		diagnostics:      newDiagnosticsCache(),
		stderr:           newByteRing(opts.stderrBytes),
		documents:        map[string]documentState{},
		documentsMu:      make(chan struct{}, 1),
		writeMu:          make(chan struct{}, 1),
		operationMu:      make(chan struct{}, 1),
		pending:          map[string]chan wireMessage{},
		done:             make(chan struct{}),
		reaped:           make(chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start language server: %w", err)
	}
	go func() { _, _ = io.Copy(p.stderr, stderr) }()
	go p.readLoop()
	go p.waitLoop()

	initCtx, cancel := context.WithTimeout(ctx, opts.initializeTimeout)
	defer cancel()
	if err := p.initialize(initCtx); err != nil {
		p.forceTerminate()
		<-p.reaped
		return nil, fmt.Errorf("initialize language server: %w", err)
	}
	return p, nil
}

func (p *Process) initialize(ctx context.Context) error {
	var capabilities clientCapabilities
	capabilities.General.PositionEncodings = []string{"utf-16", "utf-8", "utf-32"}
	capabilities.Workspace.Configuration = true
	capabilities.Workspace.WorkspaceEdit.DocumentChanges = true
	capabilities.TextDocument.Rename.PrepareSupport = true
	capabilities.TextDocument.PublishDiagnostics.RelatedInformation = true
	params := initializeParams{
		ProcessID:             os.Getpid(),
		RootURI:               p.rootURI,
		ClientInfo:            clientInfo{Name: "pudding"},
		Capabilities:          capabilities,
		InitializationOptions: p.workspaceConfiguration(),
		WorkspaceFolders: []workspaceFolder{{
			URI:  p.rootURI,
			Name: filepath.Base(p.spec.Key.LanguageRoot),
		}},
	}
	var result initializeResult
	if err := p.Request(ctx, "initialize", params, &result); err != nil {
		return err
	}
	if encoding := strings.TrimSpace(result.Capabilities.PositionEncoding); encoding != "" {
		p.positionEncoding = encoding
	}
	return p.NotifyContext(ctx, "initialized", struct{}{})
}

// Request cancels one request after a complete send. An interrupted frame makes
// the stream unusable and terminates the process instead of reusing partial JSON.
func (p *Process) Request(ctx context.Context, method string, params, result any) error {
	if method == "" {
		return errors.New("lsp request method is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id := p.nextID.Add(1)
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	paramsRaw, err := marshalOptional(params)
	if err != nil {
		return fmt.Errorf("marshal lsp params: %w", err)
	}
	responseCh := make(chan wireMessage, 1)
	key := string(idRaw)

	p.mu.Lock()
	if !p.aliveLocked() {
		err := fmt.Errorf("%w: %v", ErrRequestNotSent, p.processErrorLocked())
		p.mu.Unlock()
		return err
	}
	p.pending[key] = responseCh
	p.mu.Unlock()

	message := wireMessage{JSONRPC: "2.0", ID: idRaw, Method: method, Params: paramsRaw}
	if err := p.writeMessage(ctx, message); err != nil {
		p.removePending(key, responseCh)
		return err
	}

	select {
	case response := <-responseCh:
		if response.Error != nil {
			return response.Error
		}
		if result == nil || len(response.Result) == 0 || string(response.Result) == "null" {
			return nil
		}
		if err := json.Unmarshal(response.Result, result); err != nil {
			return fmt.Errorf("decode lsp response: %w", err)
		}
		return nil
	case <-ctx.Done():
		if p.removePending(key, responseCh) {
			// Cancellation is best-effort and must never delay returning to
			// the caller when another write or the server stdin is blocked.
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
				defer cancel()
				_ = p.NotifyContext(cancelCtx, "$/cancelRequest", map[string]any{"id": id})
			}()
		}
		return ctx.Err()
	case <-p.done:
		p.removePending(key, responseCh)
		return p.processError()
	}
}

// Notify sends one notification with the default bounded write timeout.
func (p *Process) Notify(method string, params any) error {
	return p.NotifyContext(context.Background(), method, params)
}

// NotifyContext includes time waiting for the writer in the caller's deadline.
func (p *Process) NotifyContext(ctx context.Context, method string, params any) error {
	paramsRaw, err := marshalOptional(params)
	if err != nil {
		return fmt.Errorf("marshal lsp notification: %w", err)
	}
	return p.writeMessage(ctx, wireMessage{JSONRPC: "2.0", Method: method, Params: paramsRaw})
}

func lockContext(ctx context.Context, gate chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-gate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Process) writeMessage(ctx context.Context, message wireMessage) error {
	ctx, cancel := withTimeout(ctx, defaultRequestTimeout)
	defer cancel()
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if err := lockContext(ctx, p.writeMu); err != nil {
		return err // No bytes were sent, so the shared stream remains usable.
	}
	defer func() { <-p.writeMu }()
	select {
	case <-p.done:
		return p.processError()
	default:
	}
	// There is at most one pipe writer per process. Closing stdin interrupts
	// its OS pipe write; the buffered result lets it exit even after cancellation.
	written := make(chan error, 1)
	go func() { written <- writeFrame(p.stdin, payload, p.maxMessageBytes) }()
	select {
	case err := <-written:
		if err != nil {
			p.finish(fmt.Errorf("write lsp message: %w", err))
			p.forceTerminate()
		}
		return err
	case <-ctx.Done():
		p.finish(fmt.Errorf("interrupted lsp frame: %w", ctx.Err()))
		p.forceTerminate()
		return ctx.Err()
	case <-p.done:
		return p.processError()
	}
}

func (p *Process) readLoop() {
	for {
		payload, err := p.reader.Read()
		if err != nil {
			p.finish(fmt.Errorf("read lsp response: %w", err))
			p.forceTerminate()
			return
		}
		var message wireMessage
		if err := json.Unmarshal(payload, &message); err != nil {
			p.finish(fmt.Errorf("decode lsp response: %w", err))
			p.forceTerminate()
			return
		}
		if message.JSONRPC != "2.0" {
			p.finish(fmt.Errorf("%w: unsupported jsonrpc version", errProtocol))
			p.forceTerminate()
			return
		}
		p.handleMessage(message)
	}
}

func (p *Process) handleMessage(message wireMessage) {
	if len(message.ID) > 0 && message.Method == "" {
		key := string(message.ID)
		p.mu.Lock()
		responseCh := p.pending[key]
		delete(p.pending, key)
		p.mu.Unlock()
		if responseCh != nil {
			responseCh <- message
		}
		return
	}
	if message.Method == "" {
		return
	}
	if len(message.ID) > 0 {
		p.handleServerRequest(message)
		return
	}
	if message.Method == "textDocument/publishDiagnostics" {
		p.diagnostics.update(message.Params)
	}
}

func (p *Process) handleServerRequest(message wireMessage) {
	var result any
	var responseErr *ResponseError
	switch message.Method {
	case "workspace/configuration":
		var params struct {
			Items []struct {
				Section string `json:"section"`
			} `json:"items"`
		}
		_ = json.Unmarshal(message.Params, &params)
		configuration := make([]any, len(params.Items))
		for index, item := range params.Items {
			if item.Section == "" || item.Section == "gopls" {
				configuration[index] = p.workspaceConfiguration()
			}
		}
		result = configuration
	case "client/registerCapability", "window/workDoneProgress/create":
		result = nil
	case "workspace/workspaceFolders":
		result = []workspaceFolder{{URI: p.rootURI, Name: filepath.Base(p.spec.Key.LanguageRoot)}}
	case "window/showMessageRequest":
		result = nil
	case "workspace/applyEdit":
		responseErr = &ResponseError{Code: -32601, Message: "workspace/applyEdit is not supported"}
	default:
		responseErr = &ResponseError{Code: -32601, Message: "method not supported"}
	}
	resultRaw, err := json.Marshal(result)
	if err != nil {
		resultRaw = []byte("null")
	}
	if responseErr != nil {
		resultRaw = nil
	}
	_ = p.writeMessage(context.Background(), wireMessage{
		JSONRPC: "2.0",
		ID:      append(json.RawMessage(nil), message.ID...),
		Result:  resultRaw,
		Error:   responseErr,
	})
}

func (p *Process) workspaceConfiguration() map[string]any {
	if p.spec.Key.ServerKind == "gopls" {
		// The pinned gopls defaults to client-driven watching. Pudding sends
		// its known mutations synchronously and uses this watcher for external
		// edits and commands whose changed paths are unknown. Those filesystem
		// events are asynchronous; they are not a query freshness barrier.
		// gopls v0.22 only invalidates known packages for ordinary file events.
		// An unopened, unimported new package therefore needs a workspace reload.
		// Every on-disk Go event batch reloads workspace module metadata, including
		// ordinary edits, and semantic requests await that reload. Unchanged
		// queries do not reload; no document overlay or client directory scan is
		// needed.
		return map[string]any{
			"fileWatcher":    "fsnotify",
			"workspaceFiles": []string{"**/*.go"},
		}
	}
	return nil
}

func (p *Process) waitLoop() {
	defer close(p.reaped)
	err := p.cmd.Wait()
	if err == nil {
		err = ErrProcessClosed
	} else {
		err = fmt.Errorf("language server exited: %w", err)
	}
	p.finish(err)
}

func (p *Process) finish(err error) {
	p.endOnce.Do(func() {
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
		close(p.done)
		_ = p.stdin.Close()
		_ = p.stdout.Close()
	})
}

func (p *Process) removePending(key string, responseCh chan wireMessage) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending[key] != responseCh {
		return false
	}
	delete(p.pending, key)
	return true
}

func (p *Process) aliveLocked() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

func (p *Process) processErrorLocked() error {
	if p.err == nil {
		return ErrProcessClosed
	}
	return p.err
}

func (p *Process) processError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.processErrorLocked()
}

func (p *Process) forceTerminate() {
	p.killOnce.Do(func() {
		// Do not defer numeric PID/process-group termination to another
		// goroutine: the waiter may reap the process before that goroutine runs.
		_ = terminateProcess(p.cmd)
	})
}

// Close performs the LSP shutdown handshake, then force-terminates on timeout.
func (p *Process) Close(ctx context.Context) error {
	p.closeMu.Lock()
	if p.closing {
		p.closeMu.Unlock()
		select {
		case <-p.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.closing = true
	p.closeMu.Unlock()

	select {
	case <-p.done:
		return nil
	default:
	}
	shutdownCtx, cancel := withTimeout(ctx, p.shutdownTimeout)
	defer cancel()
	var ignored any
	requestErr := p.Request(shutdownCtx, "shutdown", nil, &ignored)
	_ = p.NotifyContext(shutdownCtx, "exit", nil)
	select {
	case <-p.done:
		return requestErr
	case <-shutdownCtx.Done():
		p.finish(shutdownCtx.Err())
		p.forceTerminate()
		return fmt.Errorf("language server shutdown: %w (stderr: %q)", shutdownCtx.Err(), p.Stderr())
	}
}

func (p *Process) Alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.aliveLocked()
}

func (p *Process) Pending() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pending)
}

func (p *Process) Done() <-chan struct{} { return p.done }

func (p *Process) PID() int {
	if p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *Process) PositionEncoding() string { return p.positionEncoding }

func (p *Process) Diagnostics(uri string) (DiagnosticSnapshot, bool) {
	return p.diagnostics.get(uri)
}

func (p *Process) Stderr() string { return p.stderr.String() }

func marshalOptional(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	return json.RawMessage(raw), err
}

func fileURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func withTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, timeout)
}
