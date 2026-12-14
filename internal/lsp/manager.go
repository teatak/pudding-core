package lsp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultInitializeTimeout = 15 * time.Second
	defaultRequestTimeout    = 20 * time.Second
	defaultDiagnosticTimeout = 60 * time.Second
	defaultShutdownTimeout   = 2 * time.Second
	defaultIdleTimeout       = 10 * time.Minute
	defaultReapInterval      = time.Minute
	defaultMaxProcesses      = 3
)

// Service is the protocol-level boundary injected into the tool layer.
type Service interface {
	Request(ctx context.Context, spec ServerSpec, method string, params, result any) error
	SyncDocument(ctx context.Context, spec ServerSpec, document Document) (DocumentState, error)
	RefreshDocuments(ctx context.Context, spec ServerSpec, load DocumentLoader) (map[string]DocumentState, error)
	PublishedDiagnostics(ctx context.Context, spec ServerSpec, uri string, afterGeneration uint64) (DiagnosticSnapshot, bool, error)
	PositionEncoding(ctx context.Context, spec ServerSpec) (string, error)
}

func (m *Manager) PositionEncoding(ctx context.Context, spec ServerSpec) (string, error) {
	process, err := m.Acquire(ctx, spec)
	if err != nil {
		return "", err
	}
	m.touch(process.spec.Key, process)
	return process.PositionEncoding(), nil
}

type ManagerOption func(*Manager)

func WithInitializeTimeout(timeout time.Duration) ManagerOption {
	return func(m *Manager) { m.opts.initializeTimeout = timeout }
}

func WithRequestTimeout(timeout time.Duration) ManagerOption {
	return func(m *Manager) { m.requestTimeout = timeout }
}

func WithShutdownTimeout(timeout time.Duration) ManagerOption {
	return func(m *Manager) { m.opts.shutdownTimeout = timeout }
}

func WithIdleTimeout(timeout time.Duration) ManagerOption {
	return func(m *Manager) { m.idleTimeout = timeout }
}

func WithReapInterval(interval time.Duration) ManagerOption {
	return func(m *Manager) { m.reapInterval = interval }
}

type managerEntry struct {
	spec        ServerSpec
	process     *Process
	ready       chan struct{}
	cancelStart context.CancelFunc
	err         error
	lastUsed    time.Time
	flushMu     chan struct{}
	files       map[string]int // guarded by Manager.mu; never held during protocol IO
	invalid     atomic.Bool
}

// Manager owns and shares LSP processes by canonical language root and server kind.
type Manager struct {
	mu                sync.Mutex
	entries           map[ProcessKey]*managerEntry
	closed            bool
	children          sync.WaitGroup
	stop              chan struct{}
	stopOnce          sync.Once
	idleTimeout       time.Duration
	reapInterval      time.Duration
	maxProcesses      int
	requestTimeout    time.Duration
	diagnosticTimeout time.Duration
	opts              processOptions
}

func NewManager(options ...ManagerOption) *Manager {
	m := &Manager{
		entries:           map[ProcessKey]*managerEntry{},
		stop:              make(chan struct{}),
		idleTimeout:       defaultIdleTimeout,
		reapInterval:      defaultReapInterval,
		maxProcesses:      defaultMaxProcesses,
		requestTimeout:    defaultRequestTimeout,
		diagnosticTimeout: defaultDiagnosticTimeout,
		opts: processOptions{
			initializeTimeout: defaultInitializeTimeout,
			shutdownTimeout:   defaultShutdownTimeout,
			maxMessageBytes:   DefaultMaxMessageBytes,
			maxHeaderBytes:    DefaultMaxHeaderBytes,
			stderrBytes:       defaultStderrBytes,
		},
	}
	for _, option := range options {
		option(m)
	}
	if m.maxProcesses <= 0 {
		m.maxProcesses = defaultMaxProcesses
	}
	if m.reapInterval > 0 && m.idleTimeout > 0 {
		go m.reapLoop()
	}
	return m
}

// Request acquires the shared process and forwards one JSON-RPC request.
func (m *Manager) Request(ctx context.Context, spec ServerSpec, method string, params, result any) error {
	timeout := m.requestTimeout
	if method == "textDocument/diagnostic" {
		timeout = m.diagnosticTimeout
	}
	requestCtx, cancel := withTimeout(ctx, timeout)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		process, err := m.Acquire(requestCtx, spec)
		if err != nil {
			return err
		}
		m.touch(process.spec.Key, process)
		if err := m.flushFileChanges(requestCtx, process); err != nil {
			m.discard(process.spec.Key, process)
			return err
		}
		err = process.Request(requestCtx, method, params, result)
		m.touch(process.spec.Key, process)
		if !errors.Is(err, ErrRequestNotSent) || requestCtx.Err() != nil {
			return err
		}
		m.discard(process.spec.Key, process)
	}
	return ErrRequestNotSent
}

func (m *Manager) SyncDocument(ctx context.Context, spec ServerSpec, document Document) (DocumentState, error) {
	process, err := m.Acquire(ctx, spec)
	if err != nil {
		return DocumentState{}, err
	}
	m.touch(process.spec.Key, process)
	state, err := process.SyncDocument(ctx, document)
	m.touch(process.spec.Key, process)
	return state, err
}

func (m *Manager) RefreshDocuments(ctx context.Context, spec ServerSpec, load DocumentLoader) (map[string]DocumentState, error) {
	process, err := m.Acquire(ctx, spec)
	if err != nil {
		return nil, err
	}
	m.touch(process.spec.Key, process)
	if err := m.flushFileChanges(ctx, process); err != nil {
		m.discard(process.spec.Key, process)
		return nil, err
	}
	states, err := process.RefreshDocuments(ctx, load)
	m.touch(process.spec.Key, process)
	return states, err
}

func (m *Manager) PublishedDiagnostics(ctx context.Context, spec ServerSpec, uri string, afterGeneration uint64) (DiagnosticSnapshot, bool, error) {
	process, err := m.Acquire(ctx, spec)
	if err != nil {
		return DiagnosticSnapshot{}, false, err
	}
	m.touch(process.spec.Key, process)
	snapshot, ok, err := process.diagnostics.wait(ctx, uri, afterGeneration)
	m.touch(process.spec.Key, process)
	return snapshot, ok, err
}

// Acquire returns the initialized process for spec, starting it once per key.
func (m *Manager) Acquire(ctx context.Context, spec ServerSpec) (*Process, error) {
	normalized, err := normalizeSpec(spec)
	if err != nil {
		return nil, err
	}
	key := normalized.Key
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, ErrClosed
		}
		if entry := m.entries[key]; entry != nil {
			if !sameSpec(entry.spec, normalized) {
				m.mu.Unlock()
				return nil, ErrSpecConflict
			}
			if entry.ready != nil {
				ready := entry.ready
				m.mu.Unlock()
				select {
				case <-ready:
					if entry.err != nil {
						return nil, entry.err
					}
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			if entry.invalid.Load() {
				delete(m.entries, key)
				process := entry.process
				m.mu.Unlock()
				if process != nil {
					m.closeWithManagerTimeout(process)
				}
				continue
			}
			if entry.process != nil && entry.process.Alive() {
				entry.lastUsed = time.Now()
				process := entry.process
				m.mu.Unlock()
				return process, nil
			}
			delete(m.entries, key)
		}

		victim, slotAvailable := m.removeLRUVictimLocked()
		if !slotAvailable {
			m.mu.Unlock()
			return nil, ErrCapacity
		}
		startCtx, cancelStart := context.WithCancel(ctx)
		entry := &managerEntry{spec: normalized, ready: make(chan struct{}), cancelStart: cancelStart, lastUsed: time.Now(), flushMu: make(chan struct{}, 1)}
		ready := entry.ready
		m.entries[key] = entry
		m.children.Add(1)
		m.mu.Unlock()

		if victim != nil {
			m.closeWithManagerTimeout(victim)
		}
		process, startErr := startProcess(startCtx, normalized, m.opts)
		cancelStart()

		m.mu.Lock()
		if current := m.entries[key]; current == entry {
			if startErr != nil || m.closed {
				delete(m.entries, key)
			}
		}
		entry.process = process
		entry.err = startErr
		if m.closed && entry.err == nil {
			entry.err = ErrClosed
		}
		entry.ready = nil
		entry.cancelStart = nil
		m.mu.Unlock()
		close(ready)

		if startErr != nil {
			m.children.Done()
			return nil, startErr
		}
		go m.watchProcess(key, entry, process)
		if entry.err == ErrClosed {
			// Close saw this entry while it was still initializing.
			process.forceTerminate()
			return nil, ErrClosed
		}
		// Mutations can arrive while initialize is loading the workspace.
		// Recheck a bounded-queue invalidation before exposing that process.
		if !entry.invalid.Load() {
			return process, nil
		}
	}
}

func (m *Manager) removeLRUVictimLocked() (*Process, bool) {
	if len(m.entries) < m.maxProcesses {
		return nil, true
	}
	var victimKey ProcessKey
	var victim *managerEntry
	for key, entry := range m.entries {
		if entry.ready != nil || entry.process == nil || (entry.process.Pending() != 0 || entry.process.leases.Load() != 0) {
			continue
		}
		if victim == nil || entry.lastUsed.Before(victim.lastUsed) {
			victimKey = key
			victim = entry
		}
	}
	if victim == nil {
		return nil, false
	}
	delete(m.entries, victimKey)
	return victim.process, true
}

func (m *Manager) touch(key ProcessKey, process *Process) {
	m.mu.Lock()
	if entry := m.entries[key]; entry != nil && entry.process == process {
		entry.lastUsed = time.Now()
	}
	m.mu.Unlock()
}

func (m *Manager) discard(key ProcessKey, process *Process) {
	m.mu.Lock()
	if entry := m.entries[key]; entry != nil && entry.process == process {
		delete(m.entries, key)
	}
	m.mu.Unlock()
	process.finish(ErrProcessClosed)
	process.forceTerminate()
}

func (m *Manager) watchProcess(key ProcessKey, entry *managerEntry, process *Process) {
	<-process.Done()
	m.mu.Lock()
	if current := m.entries[key]; current == entry && current.process == process {
		delete(m.entries, key)
	}
	m.mu.Unlock()
	<-process.reaped
	m.children.Done()
}

func (m *Manager) reapLoop() {
	ticker := time.NewTicker(m.reapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			_ = m.ReapIdle(context.Background())
		case <-m.stop:
			return
		}
	}
}

// ReapIdle closes processes that have no pending requests and exceeded idle timeout.
func (m *Manager) ReapIdle(ctx context.Context) error {
	if m.idleTimeout <= 0 {
		return nil
	}
	cutoff := time.Now().Add(-m.idleTimeout)
	m.mu.Lock()
	var processes []*Process
	for key, entry := range m.entries {
		if entry.ready != nil || entry.process == nil || (entry.process.Pending() != 0 || entry.process.leases.Load() != 0) || entry.lastUsed.After(cutoff) {
			continue
		}
		delete(m.entries, key)
		processes = append(processes, entry.process)
	}
	m.mu.Unlock()
	return closeProcesses(ctx, processes)
}

// Close stops new acquisitions and shuts down all running language servers.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	var processes []*Process
	for _, entry := range m.entries {
		if entry.cancelStart != nil {
			entry.cancelStart()
		}
		if entry.process != nil {
			processes = append(processes, entry.process)
		}
	}
	m.entries = map[ProcessKey]*managerEntry{}
	m.mu.Unlock()
	m.stopOnce.Do(func() { close(m.stop) })
	return closeProcesses(ctx, processes)
}

// Wait joins OS process reaping after Close, including servers already
// removed from the acquisition map by an idle sweep or protocol failure.
func (m *Manager) Wait() { m.children.Wait() }

func (m *Manager) ProcessCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, entry := range m.entries {
		if entry.process != nil && entry.process.Alive() {
			count++
		}
	}
	return count
}

func (m *Manager) closeWithManagerTimeout(process *Process) {
	ctx, cancel := context.WithTimeout(context.Background(), m.opts.shutdownTimeout)
	defer cancel()
	_ = process.Close(ctx)
}

func closeProcesses(ctx context.Context, processes []*Process) error {
	errs := make([]error, len(processes))
	var wg sync.WaitGroup
	for i, process := range processes {
		wg.Go(func() { errs[i] = process.Close(ctx) })
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return nil
}

func normalizeSpec(spec ServerSpec) (ServerSpec, error) {
	root := strings.TrimSpace(spec.Key.LanguageRoot)
	serverKind := strings.TrimSpace(spec.Key.ServerKind)
	command := strings.TrimSpace(spec.Command)
	if root == "" || serverKind == "" || command == "" {
		return ServerSpec{}, errors.New("language root, server kind, and command are required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return ServerSpec{}, fmt.Errorf("resolve language root: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	if evaluated, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil {
		absRoot = filepath.Clean(evaluated)
	}
	dir := strings.TrimSpace(spec.Dir)
	if dir == "" {
		dir = absRoot
	} else {
		absDir, absErr := filepath.Abs(dir)
		if absErr != nil {
			return ServerSpec{}, fmt.Errorf("resolve language server cwd: %w", absErr)
		}
		dir = filepath.Clean(absDir)
		if evaluated, evalErr := filepath.EvalSymlinks(dir); evalErr == nil {
			dir = filepath.Clean(evaluated)
		}
		if dir != absRoot {
			return ServerSpec{}, errors.New("language server cwd must equal language root")
		}
	}
	spec.Key = ProcessKey{LanguageRoot: absRoot, ServerKind: serverKind}
	spec.Command = command
	spec.Dir = dir
	spec.Args = append([]string(nil), spec.Args...)
	spec.Env = append([]string(nil), spec.Env...)
	return spec, nil
}

func sameSpec(left, right ServerSpec) bool {
	return left.Key == right.Key && left.Command == right.Command && left.Dir == right.Dir &&
		slices.Equal(left.Args, right.Args) && slices.Equal(left.Env, right.Env)
}
