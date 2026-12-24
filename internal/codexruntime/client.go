// Package codexruntime drives a single interactive Pudding turn over Codex app-server stdio.
package codexruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"

	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/agentprocess"
	"github.com/teatak/pudding-core/internal/store"
)

type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("Codex (%d): %s", e.Code, e.Message) }

type Client struct {
	process   *agentprocess.Process
	auth      *http.Server
	in        io.WriteCloser
	writeMu   sync.Mutex
	mu        sync.Mutex
	active    bool
	tokenMu   sync.Mutex
	tokenFn   func() (string, error)
	messages  chan message
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	err       error
	seq       int
	queued    []message
}

// Open keeps the account helper and the MCP host on separate credentials.
func Open(ctx, lifetime context.Context, binary, home, cwd string, token func() (string, error), hostToken string) (*Client, error) {
	if binary == "" {
		return nil, errors.New("Codex CLI not installed")
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return nil, err
	}
	helper, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args := []string{"app-server", "--listen", "stdio://"}
	for _, v := range []string{
		`model_provider="openai_chatgpt_plan"`, `model_providers.openai_chatgpt_plan.name="ChatGPT plan"`,
		`model_providers.openai_chatgpt_plan.base_url="https://api.openai.com/v1"`,
		"model_providers.openai_chatgpt_plan.auth.command=" + strconv.Quote(helper),
		"model_providers.openai_chatgpt_plan.auth.args=[" + strconv.Quote(TokenCommand) + "]",
		"model_providers.openai_chatgpt_plan.auth.cwd=" + strconv.Quote(home),
		// Check again before the account service's one-minute renewal margin elapses.
		"model_providers.openai_chatgpt_plan.auth.refresh_interval_ms=30000",
		"model_providers.openai_chatgpt_plan.auth.timeout_ms=" + strconv.FormatInt(tokenCommandTimeout.Milliseconds(), 10),
		`model_providers.openai_chatgpt_plan.wire_api="responses"`, "model_providers.openai_chatgpt_plan.supports_websockets=false",
		`shell_environment_policy.inherit="none"`, `shell_environment_policy.exclude=["` + tokenEnv + `","ACCESS_TOKEN","PUDDING_MCP_HOST_TOKEN"]`,
		"features.apps=false", "features.shell_snapshot=false", `web_search="disabled"`,
		// ChatGPT plan sharing rejects native agent_message history. Pudding
		// delegates through its own host tools, independently of Codex subagents.
		"agents.enabled=false",
	} {
		args = append(args, "-c", v)
	}
	cmd := exec.Command(binary, args...)
	agentprocess.Configure(cmd)
	cmd.Dir = cwd
	// Exclude CLI credentials, cloud keys, and the host's Codex configuration.
	for _, key := range []string{"PATH", "HOME", "USERPROFILE", "SystemRoot", "LOCALAPPDATA", "APPDATA", "TMPDIR", "TMP", "TEMP", "LANG", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "CODEX_HOME="+home)
	if hostToken != "" {
		cmd.Env = append(cmd.Env, "PUDDING_MCP_HOST_TOKEN="+hostToken)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	c := &Client{in: in, tokenFn: token, messages: make(chan message, 32), stop: make(chan struct{}), done: make(chan struct{})}
	auth, capability, err := serveAccessToken(c.currentToken)
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	c.auth = auth
	cmd.Env = append(cmd.Env, tokenEnv+"="+capability)
	if err = cmd.Start(); err != nil {
		auth.Close()
		in.Close()
		out.Close()
		return nil, err
	}
	cmd.Env = nil
	c.process = agentprocess.Watch(lifetime, cmd, c.done)
	go c.read(out)
	err = c.call(ctx, "initialize", map[string]any{"clientInfo": map[string]string{"name": "pudding", "title": "Pudding", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": false}}, nil)
	if err == nil {
		err = c.send(map[string]string{"method": "initialized"})
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}
func (c *Client) SetTokenProvider(token func() (string, error)) {
	c.tokenMu.Lock()
	c.tokenFn = token
	c.tokenMu.Unlock()
}
func (c *Client) currentToken() (string, error) {
	c.tokenMu.Lock()
	fn := c.tokenFn
	c.tokenMu.Unlock()
	if fn == nil {
		return "", errors.New("no active Pudding Codex turn credential")
	}
	return fn()
}
func (c *Client) setActive(active bool) {
	c.mu.Lock()
	c.active = active
	c.mu.Unlock()
}
func (c *Client) isActive() bool {
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	return active
}
func (c *Client) Alive() bool {
	if c == nil || c.done == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}
func (c *Client) read(r io.Reader) {
	defer close(c.done)
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 65536), 32<<20)
read:
	for scan.Scan() {
		var m message
		if err := json.Unmarshal(scan.Bytes(), &m); err != nil {
			c.err = fmt.Errorf("invalid Codex message: %w", err)
			break
		}
		// While idle between turns, drop unsolicited notifications and reject
		// unexpected server requests so the stdout buffer never stalls.
		if !c.isActive() && m.Method != "" {
			if len(m.ID) > 0 {
				_ = c.reject(m)
			}
			continue
		}
		select {
		case c.messages <- m:
		case <-c.stop:
			break read
		}
	}
	if err := scan.Err(); err != nil {
		c.err = err
	}
	if c.err != nil {
		c.process.Kill()
	}
	err := c.process.Wait()
	if c.err == nil {
		c.err = err
	}
	if c.err == nil {
		c.err = io.EOF
	}
	close(c.messages)
}
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.SetTokenProvider(nil)
		if c.auth != nil {
			_ = c.auth.Close()
		}
		if c.in != nil {
			c.writeMu.Lock()
			_ = c.in.Close()
			c.writeMu.Unlock()
		}
		if c.stop != nil {
			close(c.stop)
		}
		if c.process != nil {
			c.process.Close()
		}
	})
}
func (c *Client) send(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return json.NewEncoder(c.in).Encode(v)
}
func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	wasActive := c.isActive()
	if !wasActive {
		c.setActive(true)
		defer c.setActive(false)
	}
	c.seq++
	id := strconv.Itoa(c.seq)
	if err := c.send(map[string]any{"id": c.seq, "method": method, "params": params}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m, ok := <-c.messages:
			if !ok {
				return c.err
			}
			if m.Method != "" {
				// A tool approval may arrive before turn/start or steer is acknowledged.
				// The turn loop dispatches it after verifying the native turn ID.
				if len(m.ID) > 0 && method != "turn/start" && method != "turn/steer" && method != "turn/interrupt" {
					if err := c.reject(m); err != nil {
						return err
					}
				} else {
					c.queued = append(c.queued, m)
				}
				continue
			}
			if string(m.ID) != id {
				continue
			}
			if m.Error != nil {
				return m.Error
			}
			if result != nil {
				return json.Unmarshal(m.Result, result)
			}
			return nil
		}
	}
}
func (c *Client) reject(m message) error {
	return c.send(message{ID: m.ID, Error: &rpcError{-32601, "This Pudding integration does not support this server request"}})
}
func (c *Client) Thread(ctx context.Context, prior, cwd, model, hostURL string, mode store.ApprovalMode) (string, error) {
	return c.openThread(ctx, prior, cwd, model, hostURL, mode, false, false)
}

// ReviewThread shares the verified read-only policy, without a host gateway,
// project context, shell tools or a resumable conversation.
func (c *Client) ReviewThread(ctx context.Context, cwd, model string) (string, error) {
	return c.openThread(ctx, "", cwd, model, "", store.ApprovalAsk, true, true)
}

// Both orchestration roles use Pudding's approved tools for writes. Only a
// planner may start or resume a persistent conversation.
func (c *Client) HostedThread(ctx context.Context, prior, cwd, model, hostURL string, ephemeral bool) (string, error) {
	if hostURL == "" || (ephemeral && prior != "") {
		return "", errors.New("Codex orchestration requires a host and an isolated executor")
	}
	return c.openThread(ctx, prior, cwd, model, hostURL, store.ApprovalAsk, true, ephemeral)
}

func (c *Client) openThread(ctx context.Context, prior, cwd, model, hostURL string, mode store.ApprovalMode, hosted, ephemeral bool) (string, error) {
	var sandbox, approval string
	switch mode {
	case store.ApprovalAsk:
		sandbox, approval = "read-only", "untrusted"
	case store.ApprovalAuto:
		sandbox, approval = "workspace-write", "on-request"
	case store.ApprovalFull:
		sandbox, approval = "danger-full-access", "never"
	default:
		return "", fmt.Errorf("unsupported Codex approval mode %q", mode)
	}
	method := "thread/start"
	req := map[string]any{"cwd": cwd, "model": model, "sandbox": sandbox, "approvalPolicy": approval, "approvalsReviewer": "user"}
	if hosted {
		req["approvalPolicy"] = "never"
		if ephemeral {
			req["ephemeral"] = true
		}
		if hostURL == "" {
			req["config"] = map[string]any{"features": map[string]bool{
				"shell_tool": false, "unified_exec": false, "multi_agent": false, "multi_agent_v2": false,
			}}
		}
	}
	if hostURL != "" {
		req["config"] = map[string]any{"mcp_servers": map[string]any{agenthost.Name: map[string]any{
			"url": hostURL, "bearer_token_env_var": "PUDDING_MCP_HOST_TOKEN",
			"enabled_tools": []string{agenthost.DiscoverTools, agenthost.RunTool}, "default_tools_approval_mode": "approve",
			"required": true, "tool_timeout_sec": 3600,
		}}}
	}
	if prior != "" {
		method = "thread/resume"
		req["threadId"] = prior
		req["excludeTurns"] = true
	}
	var result struct {
		Thread                  struct{ ID string }
		Sandbox, ApprovalPolicy json.RawMessage
	}
	if err := c.call(ctx, method, req, &result); err != nil {
		return "", err
	}
	if result.Thread.ID == "" || (prior != "" && prior != result.Thread.ID) {
		return "", errors.New("unexpected Codex thread identity")
	}
	if hosted {
		var sandbox struct {
			Type          string
			NetworkAccess *bool
		}
		if json.Unmarshal(result.Sandbox, &sandbox) != nil || sandbox.Type != "readOnly" ||
			sandbox.NetworkAccess == nil || *sandbox.NetworkAccess || string(result.ApprovalPolicy) != `"never"` {
			return "", errors.New("Codex did not confirm the read-only orchestration policy")
		}
	}
	return result.Thread.ID, nil
}
