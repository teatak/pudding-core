// Package acp hosts a local Agent Client Protocol process. It owns transport
// and agent sessions, not Pudding conversation history or tool authorization.
package acp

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
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/agentprocess"
)

const (
	Provider        = "local_agent:antigravity"
	QoderProvider   = "local_agent:qoder"
	QoderCNProvider = "local_agent:qoder-cn"
)

// Agent is resolved from local configuration, never from a conversation.
type Agent struct {
	Provider, Name string
	Programs, Args []string
	Env            map[string]string
	searchDirs     []string
}

var (
	Antigravity = Agent{Provider: Provider, Name: "Antigravity", Programs: []string{"agy"}, Args: []string{"acp"}}
	Qoder       = Agent{Provider: QoderProvider, Name: "Qoder", Programs: []string{"qodercli", "qoder"}, Args: []string{"--acp"}}
	QoderCN     = Agent{Provider: QoderCNProvider, Name: "Qoder CN", Programs: []string{"qoderclicn"}, Args: []string{"--acp"}}
)

// WithSearchPath supplements the process PATH without changing it. Keep
// explicit commands and existing installations ahead of newly added directories.
func (a Agent) WithSearchPath(path string) Agent {
	if path == "" {
		return a
	}
	seen := make(map[string]bool)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		seen[dir] = true
	}
	for _, dir := range filepath.SplitList(path) {
		if filepath.IsAbs(dir) && !seen[dir] {
			a.searchDirs = append(a.searchDirs, dir)
			seen[dir] = true
		}
	}
	return a
}

func (a Agent) lookup(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	if filepath.Base(name) == name {
		for _, dir := range a.searchDirs {
			if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return path
			}
		}
	}
	return ""
}

func (a Agent) Candidates() []string {
	home, _ := os.UserHomeDir()
	if a.Provider == Provider && a.Programs[0] == "agy" {
		return candidateExecutables(runtime.GOOS, home, os.Getenv("LOCALAPPDATA"), a.lookup("agy"))
	}
	var paths []string
	for _, name := range a.Programs {
		if home != "" && !filepath.IsAbs(name) {
			if path, err := exec.LookPath(filepath.Join(home, ".local", "bin", name)); err == nil {
				paths = append(paths, path)
			}
		}
		if path := a.lookup(name); path != "" {
			paths = append(paths, path)
		}
	}
	return uniqueExecutables(paths)
}

// HostedProcessEnv lets Pudding's external MCP launcher recognize a managed agy.
// It only suppresses the extra connection and carries no host credential.
const HostedProcessEnv = "PUDDING_HOSTED_AGY"

func IsProvider(name string) bool { return strings.HasPrefix(strings.TrimSpace(name), "local_agent:") }

// Candidates prefers the standalone installation, then PATH, then the app copy.
func Candidates() []string {
	return Antigravity.Candidates()
}

func candidateExecutables(goos, home, localAppData, pathExecutable string) []string {
	var paths []string
	name := "agy"
	if goos == "windows" {
		name = "agy.exe"
		if localAppData != "" {
			paths = append(paths, filepath.Join(localAppData, "agy", "bin", name))
		}
	} else if home != "" {
		paths = append(paths, filepath.Join(home, ".local", "bin", name))
	}
	if pathExecutable != "" {
		paths = append(paths, pathExecutable)
	}
	if home != "" {
		paths = append(paths, filepath.Join(home, ".gemini", "bin", name))
	}
	return uniqueExecutables(paths)
}

func uniqueExecutables(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		real, err := filepath.EvalSymlinks(p)
		if err != nil || seen[real] {
			continue
		}
		seen[real] = true
		out = append(out, real)
	}
	return out
}

type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("ACP (%d): %s", e.Code, e.Message) }

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type Capabilities struct {
	LoadSession bool                       `json:"loadSession"`
	Meta        map[string]json.RawMessage `json:"_meta"`
	Prompt      struct {
		Image           bool `json:"image"`
		Audio           bool `json:"audio"`
		EmbeddedContext bool `json:"embeddedContext"`
	} `json:"promptCapabilities"`
	Session struct {
		Resume *struct{} `json:"resume"`
		Close  *struct{} `json:"close"`
		Delete *struct{} `json:"delete"`
	} `json:"sessionCapabilities"`
}

// An agent can resume without replay, replay via load, or require the
// caller to supply history in a fresh session.
func (c Capabilities) restoreMethod() string {
	if c.Session.Resume != nil {
		return "session/resume"
	}
	if c.LoadSession {
		return "session/load"
	}
	return ""
}

type Initialization struct {
	ProtocolVersion int                        `json:"protocolVersion"`
	Capabilities    Capabilities               `json:"agentCapabilities"`
	Meta            map[string]json.RawMessage `json:"_meta"`
	AgentInfo       struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"agentInfo"`
	AuthMethods []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"authMethods"`
}

type steeringMode string

const (
	steeringNative steeringMode = "native"
	steeringPrompt steeringMode = "prompt"
)

// The steering extension is advertised at the top level. Prompt queueing
// lives inside a peer's capability namespace, whose name is not a contract.
func (init Initialization) steeringMode() steeringMode {
	var steering struct{ Supported bool }
	if json.Unmarshal(init.Meta["steering"], &steering) == nil && steering.Supported {
		return steeringNative
	}
	for _, raw := range init.Capabilities.Meta {
		var options struct{ PromptQueueing bool }
		if json.Unmarshal(raw, &options) == nil && options.PromptQueueing {
			return steeringPrompt
		}
	}
	return ""
}

// Antigravity accepted overlapping prompts before peers advertised this
// capability. Keep that contract; all other peers opt in at initialize.
func (c *Client) CanSteer() bool {
	return c.Agent.Provider == Provider || c.Init.steeringMode() != ""
}

type ConfigOption struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Category     string   `json:"category"`
	Type         string   `json:"type"`
	CurrentValue string   `json:"currentValue"`
	Options      []Choice `json:"options"`
}
type SessionResult struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []ConfigOption `json:"configOptions"`
	Models        struct {
		CurrentModelID  string `json:"currentModelId"`
		AvailableModels []struct {
			ID          string `json:"modelId"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"availableModels"`
	} `json:"models"`
}
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	Resource any    `json:"resource,omitempty"`
}
type Update struct {
	SessionUpdate string          `json:"sessionUpdate"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Title         string          `json:"title"`
	Kind          string          `json:"kind"`
	Status        string          `json:"status"`
	Content       json.RawMessage `json:"content"`
	RawInput      json.RawMessage `json:"rawInput"`
	RawOutput     json.RawMessage `json:"rawOutput"`
	Used          int             `json:"used"`
	Size          int             `json:"size"`
}
type PermissionOption struct {
	ID   string `json:"optionId"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}
type Permission struct {
	SessionID string             `json:"sessionId"`
	ToolCall  Update             `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}
type Outcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}
type PromptResult struct {
	Requests   int    `json:"-"`
	StopReason string `json:"stopReason"`
	Usage      *struct {
		Total       int `json:"totalTokens"`
		Input       int `json:"inputTokens"`
		Output      int `json:"outputTokens"`
		CachedRead  int `json:"cachedReadTokens"`
		CachedWrite int `json:"cachedWriteTokens"`
		Thought     int `json:"thoughtTokens"`
	} `json:"usage"`
}
type Handlers struct {
	Update      func(Update)
	Permission  func(context.Context, Permission) Outcome
	Elicit      func(context.Context, FormRequest) (FormResponse, error)
	Ready       func()
	Steering    <-chan struct{}
	SteerFailed func(error)
	// NextPrompt consumes accepted steers. When seal is true it atomically
	// closes admission if none remain, before this prompt group completes.
	NextPrompt func(seal bool) ([]Content, error)
}

type Client struct {
	Agent           Agent
	Path            string
	FormElicitation bool
	Init            Initialization
	process         *agentprocess.Process
	stdin           io.WriteCloser
	writeMu         sync.Mutex
	mu              sync.Mutex
	seq             int
	pending         map[string]chan message
	active          *promptHandlers
	done            chan struct{}
	err             error
	closeOnce       sync.Once
}
type promptHandlers struct {
	ctx          context.Context
	sessionID    string
	handlers     Handlers
	interactions int
}

type ClientOptions struct {
	Flags            []string
	FormElicitation  bool
	TextOnly         bool
	ReadOnlyProjects []string
}

// Only the child receives the overrides. os/exec keeps the last value of a key.
func (a Agent) applyEnvironment(cmd *exec.Cmd) {
	if len(a.Env) == 0 && len(a.searchDirs) == 0 {
		return
	}
	cmd.Env = cmd.Environ()
	// Script launchers may need another newly installed program, e.g. node.
	if len(a.searchDirs) > 0 {
		path := strings.Join(a.searchDirs, string(os.PathListSeparator))
		if inherited := os.Getenv("PATH"); inherited != "" {
			path = inherited + string(os.PathListSeparator) + path
		}
		cmd.Env = append(cmd.Env, "PATH="+path)
	}
	for k, v := range a.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
}

func (a Agent) applyACPEnvironment(cmd *exec.Cmd) {
	a.applyEnvironment(cmd)
	if a.Provider == Provider {
		cmd.Env = append(cmd.Environ(), HostedProcessEnv+"=1")
	}
}

func SupportsReadOnlyProjects() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("/usr/bin/sandbox-exec")
	return err == nil
}

// Plan mode controls the agent's behavior. Enforce the project boundary on
// the ACP process and its descendants even when a native tool needs no prompt.
func plannerCommand(executable string, args, roots []string) (*exec.Cmd, error) {
	if !SupportsReadOnlyProjects() {
		return nil, errors.New("read-only ACP projects are unavailable on this host")
	}
	var options []string
	profile := "(version 1) (allow default)"
	for i, root := range roots {
		path, err := filepath.EvalSymlinks(root)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("invalid project root %q", root)
		}
		key := fmt.Sprintf("PROJECT%d", i)
		options = append(options, "-D", key+"="+path)
		profile += fmt.Sprintf(` (deny file-write* (subpath (param "%s")))`, key)
	}
	options = append(options, "-p", profile, executable)
	return exec.Command("/usr/bin/sandbox-exec", append(options, args...)...), nil
}

type FormRequest struct {
	SessionID  string          `json:"sessionId"`
	ToolCallID string          `json:"toolCallId"`
	Mode       string          `json:"mode"`
	Message    string          `json:"message"`
	Schema     json.RawMessage `json:"requestedSchema"`
}

type FormResponse struct {
	Action  string                     `json:"action"`
	Content map[string]json.RawMessage `json:"content,omitzero"`
}

func (a Agent) Open(ctx, lifetime context.Context, paths []string, cwd string, options ClientOptions) (*Client, error) {
	var failures []error
	if len(paths) == 0 {
		return nil, fmt.Errorf("%s CLI not found; install %s or add its directory to PATH", a.Name, a.Programs[0])
	}
	for _, p := range paths {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		c, err := a.start(attempt, lifetime, p, cwd, options)
		cancel()
		if err == nil {
			return c, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", p, err))
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.Join(failures...)
}
func (a Agent) start(ctx, lifetime context.Context, executable, cwd string, options ClientOptions) (*Client, error) {
	args := append([]string(nil), a.Args...)
	if a.Provider == Provider {
		args = append(args, options.Flags...)
	} else if (a.Provider == QoderProvider || a.Provider == QoderCNProvider) && (options.TextOnly || len(options.ReadOnlyProjects) > 0) {
		// Disable native tools and load only servers supplied by this ACP session.
		args = append(args, "--strict-mcp-config", "--tools", "")
	}
	cmd := exec.Command(executable, args...)
	if len(options.ReadOnlyProjects) > 0 {
		var err error
		cmd, err = plannerCommand(executable, args, options.ReadOnlyProjects)
		if err != nil {
			return nil, err
		}
	}
	cmd.Dir = cwd
	a.applyACPEnvironment(cmd)
	agentprocess.Configure(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	// Qoder dumps failed JSON-RPC requests on stderr. These can include
	// prompts and MCP credentials. Surface structured RPC errors instead.
	if a.Provider == Provider {
		cmd.Stderr = os.Stderr
	}
	c := &Client{Agent: a, Path: executable, FormElicitation: options.FormElicitation, stdin: stdin, pending: map[string]chan message{}, done: make(chan struct{})}
	if err = cmd.Start(); err != nil {
		stdin.Close()
		return nil, err
	}
	c.process = agentprocess.Watch(lifetime, cmd, c.done)
	go c.read(stdout)
	var init Initialization
	capabilities := map[string]any{}
	if options.FormElicitation {
		capabilities["elicitation"] = map[string]any{"form": struct{}{}}
	}
	err = c.Call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientInfo": map[string]string{"name": "pudding", "title": "Pudding", "version": "1"}, "clientCapabilities": capabilities}, &init)
	if err == nil && init.ProtocolVersion != 1 {
		err = fmt.Errorf("unsupported ACP protocol version %d", init.ProtocolVersion)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.Init = init
	return c, nil
}
func (c *Client) read(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var readErr error
	for scanner.Scan() {
		var m message
		if err := json.Unmarshal(scanner.Bytes(), &m); err != nil {
			readErr = fmt.Errorf("invalid ACP stdout: %w", err)
			break
		}
		if m.Method != "" {
			if len(m.ID) > 0 {
				var owner *promptHandlers
				if m.Method == "session/request_permission" || m.Method == "elicitation/create" {
					c.mu.Lock()
					owner = c.active
					if owner != nil {
						owner.interactions++
					}
					c.mu.Unlock()
				}
				go c.handleRequest(m, owner)
			} else {
				c.handleNotification(m)
			}
			continue
		}
		c.mu.Lock()
		ch := c.pending[string(m.ID)]
		delete(c.pending, string(m.ID))
		c.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
	if readErr == nil {
		readErr = scanner.Err()
	}
	if readErr != nil {
		c.process.Kill()
	}
	waitErr := c.process.Wait()
	if readErr == nil {
		readErr = waitErr
	}
	if readErr == nil {
		readErr = io.EOF
	}
	c.mu.Lock()
	c.err = fmt.Errorf("ACP process exited: %w", readErr)
	close(c.done)
	c.mu.Unlock()
}
func (c *Client) send(m message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	m.JSONRPC = "2.0"
	return json.NewEncoder(c.stdin).Encode(m)
}

type rpcCall struct {
	id    string
	reply chan message
}

func (c *Client) startCall(method string, params any) (*rpcCall, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.seq++
	call := &rpcCall{id: fmt.Sprint(c.seq), reply: make(chan message, 1)}
	c.pending[call.id] = call.reply
	c.mu.Unlock()
	if err = c.send(message{ID: json.RawMessage(call.id), Method: method, Params: raw}); err != nil {
		c.mu.Lock()
		delete(c.pending, call.id)
		c.mu.Unlock()
		return nil, err
	}
	return call, nil
}
func (c *Client) waitCall(ctx context.Context, call *rpcCall, result any) error {
	defer func() { c.mu.Lock(); delete(c.pending, call.id); c.mu.Unlock() }()
	select {
	case m := <-call.reply:
		if m.Error != nil {
			return m.Error
		}
		if result != nil {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		c.mu.Lock()
		err := c.err
		c.mu.Unlock()
		return err
	}
}
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	call, err := c.startCall(method, params)
	if err != nil {
		return err
	}
	return c.waitCall(ctx, call, result)
}
func (c *Client) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.send(message{Method: method, Params: raw})
}
func (c *Client) Alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		_ = c.stdin.Close()
		c.process.Close()
	})
}
func (c *Client) handleNotification(m message) {
	if m.Method != "session/update" {
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
		Update    Update `json:"update"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return
	}
	c.mu.Lock()
	h := c.active
	c.mu.Unlock()
	// No active prompt while new/resume/load is preparing: replay is ignored.
	if h != nil && h.sessionID == p.SessionID && h.handlers.Update != nil {
		h.handlers.Update(p.Update)
	}
}
func (c *Client) handleRequest(m message, h *promptHandlers) {
	if h != nil {
		defer func() {
			c.mu.Lock()
			h.interactions--
			c.mu.Unlock()
		}()
	}
	reply := message{ID: m.ID}
	switch m.Method {
	case "session/request_permission":
		var p Permission
		if err := json.Unmarshal(m.Params, &p); err != nil {
			reply.Error = &RPCError{Code: -32602, Message: err.Error()}
			break
		}
		outcome := Outcome{Outcome: "cancelled"}
		if h != nil && h.ctx.Err() == nil && h.sessionID == p.SessionID && h.handlers.Permission != nil {
			outcome = h.handlers.Permission(h.ctx, p)
		}
		reply.Result, _ = json.Marshal(map[string]any{"outcome": outcome})
	case "elicitation/create":
		if !c.FormElicitation {
			reply.Error = &RPCError{Code: -32601, Message: "Form elicitation is unavailable"}
			break
		}
		var form FormRequest
		if err := json.Unmarshal(m.Params, &form); err != nil || form.Mode != "form" {
			reply.Error = &RPCError{Code: -32602, Message: "Expected form elicitation"}
			break
		}
		answer := FormResponse{Action: "cancel"}
		if h != nil && h.ctx.Err() == nil && h.sessionID == form.SessionID {
			if h.handlers.Elicit == nil {
				reply.Error = &RPCError{Code: -32601, Message: "Form elicitation is unavailable"}
				break
			}
			var err error
			answer, err = h.handlers.Elicit(h.ctx, form)
			if err != nil {
				reply.Error = &RPCError{Code: -32603, Message: err.Error()}
				break
			}
		}
		reply.Result, _ = json.Marshal(answer)
	default:
		reply.Error = &RPCError{Code: -32601, Message: "Client capability not supported"}
	}
	_ = c.send(reply)
}

type MCPServer struct {
	Name    string   `json:"name"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Env     []EnvVar `json:"env"`
}
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ErrSessionNotRestorable means the client cannot restore a saved context.
var ErrSessionNotRestorable = errors.New("ACP agent cannot resume this session")

// IsSessionNotRestorable deliberately excludes generic RPC/transport errors.
func IsSessionNotRestorable(err error) bool {
	if errors.Is(err, ErrSessionNotRestorable) {
		return true
	}
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(rpc.Message))
	// agy session/load reports this code and includes the missing session ID.
	if rpc.Code == -32002 && strings.HasPrefix(message, "session not found: ") {
		return strings.TrimSpace(strings.TrimPrefix(message, "session not found: ")) != ""
	}
	switch message {
	case "session not found", "unknown session", "session expired":
		return rpc.Code == -32603 || rpc.Code == -32602
	}
	return false
}

func (c *Client) Session(ctx context.Context, cwd, id string, servers ...MCPServer) (SessionResult, error) {
	method := "session/new"
	if servers == nil {
		servers = []MCPServer{}
	}
	params := map[string]any{"cwd": cwd, "mcpServers": servers}
	if id != "" {
		params["sessionId"] = id
		method = c.Init.Capabilities.restoreMethod()
		if method == "" {
			return SessionResult{}, ErrSessionNotRestorable
		}
	}
	var out SessionResult
	err := c.Call(ctx, method, params, &out)
	var rpc *RPCError
	if c.Agent.Provider == Provider && method == "session/resume" && c.Init.Capabilities.LoadSession && ctx.Err() == nil &&
		errors.As(err, &rpc) && rpc.Code == -32603 &&
		rpc.Message == "Failed to read session "+id+"; retry, or load it with session/load" {
		// A failed resume can still be loadable. Follow agy's explicit recovery
		// instruction once; only the load result may confirm the context is gone.
		err = c.Call(ctx, "session/load", params, &out)
	}
	if err == nil && out.SessionID == "" {
		out.SessionID = id
	}
	if err == nil && out.SessionID == "" {
		err = errors.New("ACP returned an empty session ID")
	}
	return out, err
}

func (c *Client) CloseSession(ctx context.Context, id string) error {
	if c.Init.Capabilities.Session.Close == nil {
		return nil
	}
	return c.Call(ctx, "session/close", map[string]string{"sessionId": id}, nil)
}

var ErrSteerBlocked = errors.New("answer the pending permission or question before steering")

func (c *Client) CheckSteer() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != nil && c.active.interactions > 0 {
		return ErrSteerBlocked
	}
	return nil
}

// A steering acknowledgment never completes the original prompt or contributes
// usage. Only promptRequired explicitly leaves delivery to the client.
func (c *Client) steer(ctx context.Context, id string, blocks []Content) (needsPrompt bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var reply struct{ Outcome string }
	err = c.Call(ctx, "_session/steering", map[string]any{
		"sessionId": id, "prompt": blocks,
		"_meta": map[string]any{"steering": map[string]string{"idleBehavior": "promptRequired"}},
	}, &reply)
	if err != nil {
		return false, err
	}
	switch reply.Outcome {
	case "injected", "startedNewTurn":
		return false, nil
	case "promptRequired":
		return true, nil
	default:
		return false, fmt.Errorf("unexpected ACP steering outcome %q", reply.Outcome)
	}
}

func (c *Client) Prompt(ctx context.Context, id string, blocks []Content, h Handlers) (PromptResult, error) {
	if err := ctx.Err(); err != nil {
		return PromptResult{}, err
	}
	c.mu.Lock()
	if c.active != nil {
		c.mu.Unlock()
		return PromptResult{}, errors.New("ACP prompt already running")
	}
	c.active = &promptHandlers{ctx: ctx, sessionID: id, handlers: h}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.active = nil; c.mu.Unlock() }()
	callCtx, stop := context.WithCancel(context.Background())
	defer stop()
	type response struct {
		result       PromptResult
		err          error
		sequence     int
		supplemental bool
	}
	mode := c.Init.steeringMode()
	done := make(chan response, 1)
	pending, sequence, lastSequence := 0, 0, 0
	launch := func(prompt []Content) error {
		// Write in accepted message order. Each response can complete independently:
		// agy ends a superseded RPC before the current tool/new prompt finishes.
		call, err := c.startCall("session/prompt", map[string]any{"sessionId": id, "prompt": prompt})
		if err != nil {
			return err
		}
		supplemental := pending > 0 && mode == steeringPrompt
		pending++
		sequence++
		n := sequence
		go func() {
			var result PromptResult
			err := c.waitCall(callCtx, call, &result)
			done <- response{result, err, n, supplemental}
		}()
		return nil
	}
	if err := launch(blocks); err != nil {
		return PromptResult{}, err
	}
	if h.Ready != nil {
		h.Ready()
	}

	var result PromptResult
	var promptErr error
	cancelled := ctx.Done()
	steering := h.Steering
	var deferred []Content
	// The engine keeps accepted guidance in the transcript. A refusal or an
	// ambiguous acknowledgment must not cancel the task or replay the input.
	steerFailed := func(err error) {
		if ctx.Err() == nil && h.SteerFailed != nil {
			h.SteerFailed(err)
		}
	}
	var timeout <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	cancelAll := func(err error) {
		if promptErr == nil {
			promptErr = err
		}
		if timer == nil {
			_ = c.Notify("session/cancel", map[string]string{"sessionId": id})
			timer = time.NewTimer(10 * time.Second)
			timeout = timer.C
		}
		cancelled, steering = nil, nil
	}
	for {
		if pending == 0 {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if promptErr != nil || h.NextPrompt == nil || (mode != "" && result.StopReason != "end_turn") {
				return result, promptErr
			}
			// A promptRequired response explicitly left this message unsent.
			// Only a clean end permits a new prompt to own its lifecycle.
			next := deferred
			deferred = nil
			if len(next) == 0 {
				var err error
				next, err = h.NextPrompt(true)
				if err != nil || len(next) == 0 {
					return result, err
				}
			}
			if err := launch(next); err != nil {
				return result, err
			}
			continue
		}
		select {
		case reply := <-done:
			pending--
			if reply.supplemental && reply.err != nil {
				steerFailed(reply.err)
				continue
			}
			if reply.sequence > lastSequence {
				result.StopReason, lastSequence = reply.result.StopReason, reply.sequence
			}
			if u := reply.result.Usage; u != nil {
				// AGY can report cache and reasoning as subsets of the input
				// and output totals. Split each RPC before combining steers.
				if c.Agent.Provider == Provider && u.Total > 0 && u.Total == u.Input+u.Output {
					u.Input = max(0, u.Input-u.CachedRead-u.CachedWrite)
					u.Output = max(0, u.Output-u.Thought)
				}
				result.Requests++
				if result.Usage == nil {
					result.Usage = u
				} else {
					result.Usage.Total += u.Total
					result.Usage.Input += u.Input
					result.Usage.Output += u.Output
					result.Usage.CachedRead += u.CachedRead
					result.Usage.CachedWrite += u.CachedWrite
					result.Usage.Thought += u.Thought
				}
			}
			if reply.err != nil {
				cancelAll(reply.err)
			}
		case <-steering:
			next, err := h.NextPrompt(false)
			if err == nil && len(next) > 0 {
				switch {
				case len(deferred) > 0:
					deferred = append(deferred, next...)
				case mode == steeringNative:
					var needsPrompt bool
					needsPrompt, err = c.steer(ctx, id, next)
					if needsPrompt {
						deferred = next
					}
				default:
					err = launch(next)
				}
			}
			if err != nil {
				if mode != "" {
					steerFailed(err)
				} else {
					cancelAll(err)
				}
			}
		case <-cancelled:
			cancelAll(ctx.Err())
		case <-timeout:
			c.Close()
			timeout = nil
		}
	}
}
