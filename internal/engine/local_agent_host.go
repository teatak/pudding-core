package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// A secret authorizes one owned ACP connection, never the daemon's general API.
// Its active turn is replaced only after the previous prompt and tools finish.
type localAgentHost struct {
	sessionID string
	name      string
	turn      *LocalHostTurn // protected by Engine.localMu

	projectRulesDigest string // protected by Engine.localMu
}
type LocalHostTurn struct {
	SessionID    string
	TurnID       string
	Context      context.Context
	mu           *sync.Mutex // serializes canonical output with ACP updates
	active       *activeTurn
	state        externalTurn
	parts        *turnPartAccumulator
	wg           sync.WaitGroup
	guideMu      sync.Mutex
	guideDigests map[string]string

	projectRulesDigest string
}

// Resolve live instructions before the model runs, so refreshing them does not
// require a catalog round trip. Tool discovery and schemas remain on demand.
func (e *Engine) localHostPrompt(ctx context.Context, turn *LocalHostTurn, hostName string) (string, error) {
	sess, err := e.store.GetSession(ctx, turn.SessionID)
	if err != nil {
		return "", err
	}
	rules, err := e.ExternalProjectRules(ctx, sess, turn.TurnID)
	if err != nil {
		return "", err
	}
	guides, err := e.ExternalGuides(ctx, sess, sess.LoadedPluginIDs, nil, true)
	if err != nil {
		return "", err
	}
	contextPayload := map[string]any{"mode": sess.ActiveMode, "loadedPlugins": sess.LoadedPluginIDs}
	if err := turn.FilterGuides(guides, false); err != nil {
		return "", err
	}
	if len(guides) > 0 {
		contextPayload["instructions"] = guides
	}
	if turn.SyncProjectRules(rules) {
		contextPayload["projectInstructions"] = rules
	}
	current, err := json.Marshal(contextPayload)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("You are running inside Pudding. When you need a tool to access this conversation's attachments, plugins, or widgets, use the %s MCP server. "+
		"For other tasks, including reading or editing files and running commands, choose the most suitable tool. Prefer Pudding tools when equally suitable. "+
		"When the user asks to use or test a specific tool, use that tool. If it fails or is unavailable, report that before trying an alternative. Honor a denied operation across tools. "+
		"Current projectInstructions are supplied initially and whenever they change (omitted when unchanged); Skill and plugin instructions are supplied on first use and when changed. Keep earlier instructions for active plugins when omitted. "+
		"Do not call tools for greetings or other requests that need no tools. Use pudding_tools only when you need to discover a tool, plugin or Skill, or lack a tool's exact inputSchema; call pudding_tools with no query after context compaction to recover the catalog and latest rules. "+
		"Reuse schemas already in context across calls and turns; query again if a tool is unavailable or its arguments are rejected. Call pudding_call directly when you already know the required schema. Pudding manages connection and Turn IDs; do not connect/begin/end manually. Read refreshed instructions in tool results. "+
		"Other configured MCP servers may expose older Pudding tools requiring binding IDs; do not use them for this conversation.\n\nCurrent Pudding context:\n%s", hostName, current), nil
}

// IncludeGuide compares the selected document, not the load operation's status or account metadata.
func (t *LocalHostTurn) IncludeGuide(key string, payload json.RawMessage, full bool) (bool, error) {
	var guide struct {
		Reference               tool.SkillReference
		Content                 *string
		Name, Description, Path string
	}
	if err := json.Unmarshal(payload, &guide); err != nil {
		return false, err
	}
	t.guideMu.Lock()
	defer t.guideMu.Unlock()
	if guide.Content == nil {
		delete(t.guideDigests, key)
		return true, nil // Preserve unloaded, unavailable and permission status.
	}
	body, err := json.Marshal(guide)
	if err != nil {
		return false, err
	}
	hash := sha256.Sum256(body)
	digest := hex.EncodeToString(hash[:])
	changed := t.guideDigests[key] != digest
	if t.guideDigests == nil {
		t.guideDigests = make(map[string]string)
	}
	t.guideDigests[key] = digest
	return full || changed, nil
}

func (t *LocalHostTurn) FilterGuides(guides map[string]json.RawMessage, full bool) error {
	for key, payload := range guides {
		include, err := t.IncludeGuide(key, payload, full)
		if err != nil {
			return err
		}
		if !include {
			delete(guides, key)
		}
	}
	return nil
}

// SyncProjectRules 记录本轮本地宿主已下发的最新项目规则，并返回内容是否发生变化。
func (t *LocalHostTurn) SyncProjectRules(rules string) bool {
	t.guideMu.Lock()
	defer t.guideMu.Unlock()
	hash := sha256.Sum256([]byte(rules))
	digest := hex.EncodeToString(hash[:])
	if t.projectRulesDigest == digest {
		return false
	}
	t.projectRulesDigest = digest
	return true
}

func (e *Engine) localHostProjectRulesSnapshot(secret string) string {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	if host == nil {
		return ""
	}
	return host.projectRulesDigest
}

func (e *Engine) commitLocalHostProjectRules(secret string, turn *LocalHostTurn) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	if host == nil {
		return
	}
	host.projectRulesDigest = turn.projectRulesDigest
}

func (e *Engine) SetLocalHostEndpoint(endpoint string) { e.localHostEndpoint = endpoint }
func (e *Engine) newLocalHost(id string) (string, []acp.MCPServer, error) {
	if e.localHostEndpoint == "" {
		return "", nil, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	name := store.NewID("pudding_host")
	secret := e.registerLocalHost(id, name)
	return secret, []acp.MCPServer{{Name: name, Command: executable, Args: []string{"mcp", "--host"}, Env: []acp.EnvVar{{Name: "PUDDING_MCP_HOST_URL", Value: e.localHostEndpoint}, {Name: "PUDDING_MCP_HOST_TOKEN", Value: secret}}}}, nil
}
func (e *Engine) registerLocalHost(id, name string) string {
	secret := rand.Text()

	e.localMu.Lock()
	if e.localHosts == nil {
		e.localHosts = map[string]*localAgentHost{}
	}
	e.localHosts[secret] = &localAgentHost{sessionID: id, name: name}
	e.localMu.Unlock()
	return secret
}
func (e *Engine) revokeLocalHost(secret string) {
	e.localMu.Lock()
	delete(e.localHosts, secret)
	e.localMu.Unlock()
}
func (e *Engine) HasLocalHost(secret string) bool {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	return secret != "" && e.localHosts[secret] != nil
}
func (e *Engine) startLocalHost(secret string, turn *LocalHostTurn) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	if host := e.localHosts[secret]; host != nil {
		host.turn = turn
	}
}
func (e *Engine) finishLocalHost(secret string, turn *LocalHostTurn) {
	e.localMu.Lock()
	if host := e.localHosts[secret]; host != nil && host.turn == turn {
		host.turn = nil
	}
	e.localMu.Unlock()
	// No new acquisitions can enter this turn after the pointer is cleared.
	turn.wg.Wait()
}
func (e *Engine) AcquireLocalHost(secret string) (*LocalHostTurn, func(), error) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	if host == nil {
		return nil, nil, errors.New("ACP host connection is closed")
	}
	turn := host.turn
	if turn == nil || turn.Context.Err() != nil {
		return nil, nil, ErrTurnNotActive
	}
	turn.wg.Add(1)
	return turn, turn.wg.Done, nil
}
func (e *Engine) LocalHostMode(turn *LocalHostTurn, sessionMode store.AgentMode) store.AgentMode {
	e.mu.Lock()
	defer e.mu.Unlock()
	return turn.state.effectiveMode(sessionMode)
}
func (e *Engine) CallLocalHost(ctx context.Context, turn *LocalHostTurn, name string, args json.RawMessage) (ExternalToolReply, error) {
	// pin the turn context before waiting for another call; cancelled calls cannot
	// acquire the next turn merely because a queued user message has started.
	callCtx, cancel := context.WithCancel(turn.Context)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	turn.mu.Lock()
	defer turn.mu.Unlock()
	if err := callCtx.Err(); err != nil {
		return ExternalToolReply{}, err
	}
	if name == tool.CommandRun {
		callCtx = tool.WithCommandTurnContext(callCtx, turn.Context)
	}
	reply, _, err := e.executeSessionTool(callCtx, turn.SessionID, turn.active, &turn.state, turn.parts, externalRequest{name: name, args: args}, "")
	if err != nil || !reply.Result.Ok || name != tool.SubtaskWait {
		return reply, err
	}
	// The canonical tool call/result pair is complete. Include the collected
	// text in the MCP reply before the local agent takes its next step.
	messages, err := e.store.CollectChildResultsForTurn(callCtx, turn.SessionID, turn.TurnID)
	if err != nil {
		return reply, err
	}
	results := make([]string, 0, len(messages))
	for _, msg := range messages {
		results = append(results, msg.Text)
	}
	content, err := json.Marshal(map[string]any{"settled": true, "results": results})
	if err != nil {
		return reply, err
	}
	reply.Result.Content = string(content)
	return reply, nil
}
