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
	"time"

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
	cmd      *exec.Cmd
	auth     *http.Server
	in       io.WriteCloser
	messages chan message
	stop     chan struct{}
	done     chan struct{}
	err      error
	seq      int
	queued   []message
}

const HostName = "pudding"

// Open keeps the account helper and the MCP host on separate credentials.
func Open(ctx context.Context, binary, home, cwd string, token func() (string, error), hostToken string) (*Client, error) {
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
	} {
		args = append(args, "-c", v)
	}
	cmd := exec.Command(binary, args...)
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
	auth, capability, err := serveAccessToken(token)
	if err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	cmd.Env = append(cmd.Env, tokenEnv+"="+capability)
	if err = cmd.Start(); err != nil {
		auth.Close()
		in.Close()
		out.Close()
		return nil, err
	}
	cmd.Env = nil
	c := &Client{cmd: cmd, auth: auth, in: in, messages: make(chan message, 32), stop: make(chan struct{}), done: make(chan struct{})}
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
		_ = c.cmd.Process.Kill()
	}
	err := c.cmd.Wait()
	if c.err == nil {
		c.err = err
	}
	if c.err == nil {
		c.err = io.EOF
	}
	close(c.messages)
}
func (c *Client) Close() {
	_ = c.auth.Close()
	_ = c.in.Close()
	close(c.stop)
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}
func (c *Client) send(v any) error { return json.NewEncoder(c.in).Encode(v) }
func (c *Client) call(ctx context.Context, method string, params any, result any) error {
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
	if hostURL != "" {
		req["config"] = map[string]any{"mcp_servers": map[string]any{HostName: map[string]any{
			"url": hostURL, "bearer_token_env_var": "PUDDING_MCP_HOST_TOKEN",
			"enabled_tools": []string{"discover_tools", "run_tool"}, "default_tools_approval_mode": "approve",
			"required": true, "tool_timeout_sec": 3600,
		}}}
	}
	if prior != "" {
		method = "thread/resume"
		req["threadId"] = prior
		req["excludeTurns"] = true
	}
	var result struct{ Thread struct{ ID string } }
	if err := c.call(ctx, method, req, &result); err != nil {
		return "", err
	}
	if result.Thread.ID == "" || (prior != "" && prior != result.Thread.ID) {
		return "", errors.New("unexpected Codex thread identity")
	}
	return result.Thread.ID, nil
}
