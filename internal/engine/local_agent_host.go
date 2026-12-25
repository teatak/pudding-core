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
	"runtime"
	"sync"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

// A secret authorizes one owned MCP connection, never the daemon's general API.
// Its active turn is replaced only after the previous prompt and tools finish.
type localAgentHost struct {
	sessionID   string
	antigravity bool
	initialized bool           // authenticated MCP initialize, protected by Engine.localMu
	turn        *LocalHostTurn // protected by Engine.localMu

	projectRulesDigest     string // protected by Engine.localMu
	userInstructionsDigest string // protected by Engine.localMu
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

	projectRulesDigest     string
	userInstructionsDigest string
	readOnlyRoots          []tool.ReadOnlyRoot
}

// Resolve live instructions before the model runs, so refreshing them does not
// require a catalog round trip. Tool discovery and schemas remain on demand.
func (e *Engine) localHostPrompt(ctx context.Context, turn *LocalHostTurn, preferHostTools bool) (string, error) {
	sess, err := e.store.GetSession(ctx, turn.SessionID)
	if err != nil {
		return "", err
	}
	rules, err := e.ExternalProjectRules(ctx, sess, turn.TurnID)
	if err != nil {
		return "", err
	}
	userInstructions, err := e.ExternalUserInstructions()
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
	if turn.SyncUserInstructions(userInstructions) {
		contextPayload["userInstructions"] = userInstructions
	}
	toolGuidance := "Do not call tools for greetings or other requests that need no tools."
	if sess.PendingTitleTurnID != "" && sess.PendingTitleTurnID == turn.TurnID {
		toolGuidance = `On this first user turn, immediately call run_tool with {"tool":"builtin_set_turn_topic","arguments":{"title":"<short title>"}} (2-12 Chinese characters or 2-6 words in the user's language; no discover_tools needed) before or alongside your first step; do not defer it to the end of a multi-step task. Otherwise do not call tools for greetings or requests that need no tools.`
	}
	codeToolGuidance := ""
	if preferHostTools && sess.ActiveMode == store.ModeCode {
		codeToolGuidance = " In Code mode, find filenames with builtin_file_list, search content with builtin_file_search, and read matches with builtin_file_slice. Use builtin_code_* for LSP queries. Prefer builtin_file_patch (path+old_text/new_text, a line-number-free *** Begin Patch string in diff, or atomic same-root files[]) and builtin_file_write for authorized project edits so Pudding tracks turn diffs and undo/redo. Fetch schemas once in a discover_tools(queries:[...]) batch and reuse them via run_tool."
	}
	if sess.ActiveMode == store.ModeCode && runtime.GOOS == "darwin" {
		codeToolGuidance += " Reuse authorized directories. Start builds and tests in the project sandbox. Use $TMPDIR in Pudding commands and scope=temp with the same relative paths in Pudding file tools for shared scratch files and the Browser plugin for page screenshots when available. For public JSON metadata use a standalone curl -q -fsSL -- 'URL' without an interpreter pipeline."
	}
	if sess.ActiveMode == store.ModeCode && sess.ApprovalMode == store.ApprovalAuto {
		codeToolGuidance += " When requesting command approval, use the request reason to briefly state the task, observed reason the sandbox is insufficient, expected writes and what changed on a rerun. Cite concrete evidence without secrets or raw logs. Do not claim user consent."
	}
	// Keep the active role next to the task, after the generic tool catalog guidance.
	var roleGuidance string
	if flow := currentOrchestration(ctx); flow != nil {
		const hostTools = `
Use only this Pudding server via run_tool({"tool":"<name>","arguments":{...}}). Native tools are read-only. Use these supplied forms directly without discovery: builtin_file_list or builtin_file_slice with {"scope":"project","path":"..."} (list "." for roots). Locate text with builtin_file_search using query. Slices use 1-based start/end. If preview_only, read missing lines with a smaller range before following nextStart. Request include_hash=true for whole-file replacement.`
		const editTools = ` For builtin_file_patch pass {"path":"...","old_text":"...","new_text":"..."} with exact whole lines. For multiple edits use {"diff":"*** Begin Patch\n*** Update File: x\n@@\n-old\n+new\n*** End Patch"} or {"files":[...]}. Use @@ with a complete function header to narrow the match. Encode newlines once. Batch missing schemas in one discover_tools call with queries.`
		if activeExecution(ctx) != nil {
			toolGuidance = ""
			codeToolGuidance = hostTools + editTools
			roleGuidance = executionInstruction + `
Use run_tool({"tool":"builtin_submit_review","arguments":{...}}) with the fields above. End this prompt immediately after submission, including a blocked or failed result.`
		} else {
			s := flow.state()
			codeToolGuidance = hostTools
			if !s.denied {
				codeToolGuidance += editTools
			}
			roleGuidance = s.leadInstruction()
			if s.canHandoff() {
				roleGuidance += `
To hand off call run_tool({"tool":"builtin_handoff_execution","arguments":{"plan":"...Markdown..."}}) directly, never native exit_plan_mode. Once accepted, end this prompt immediately. Pudding returns the receipt here.`
			}
		}
		if standardACPHandoff(ctx) {
			codeToolGuidance += ` When your MCP tools are exposed via mcp_call, wrap every run_tool payload like this: mcp_call({"toolName":"mcp__pudding_host__run_tool","arguments":{"tool":"<name>","arguments":{...}}}). For missing schemas use mcp_call({"toolName":"mcp__pudding_host__discover_tools","arguments":{"queries":["builtin_file_patch"]}}). Only run_tool takes tool and arguments fields.`
		}
	}
	current, err := json.Marshal(contextPayload)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("You are running inside Pudding. The %s MCP server provides this conversation's tools, including access to its attachments, plugins, and widgets. "+
		"For a requested tool test, report the specified tool's actual result or unavailability. Honor a denied operation across tools. "+
		"Current projectInstructions and userInstructions (from <home>/pudding.md, lower priority than system/tool rules) are supplied initially and whenever they change (omitted when unchanged); Skill and plugin instructions are supplied on first use and when changed. Keep earlier instructions for active plugins when omitted. "+
		"%s%s Use discover_tools when needed: keywords return short summaries; query the selected exact tool names for complete inputSchemas before run_tool. If results are truncated, narrow the query before concluding a tool is unavailable. Set includeInstructions:false to skip unchanged instructions; call discover_tools with no query after context compaction to recover the catalog and latest rules. "+
		"Reuse schemas already in context across calls and turns; query again if a tool is unavailable or its arguments are rejected. Call run_tool directly when you already know the required schema. Pudding manages connection and Turn IDs; do not connect/begin/end manually. Read refreshed instructions in tool results. "+
		"Pudding tools on other servers that require a binding ID are for external chats connected by invitation. Use this conversation's host server. "+prompt.SessionLinkInstruction+"%s\n\nCurrent Pudding context:\n%s", agenthost.Name, toolGuidance, codeToolGuidance, roleGuidance, current), nil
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

// SyncUserInstructions 记录本轮本地宿主已下发的最新用户个性化指令（<home>/pudding.md），并返回内容是否发生变化。
func (t *LocalHostTurn) SyncUserInstructions(instructions string) bool {
	t.guideMu.Lock()
	defer t.guideMu.Unlock()
	digest := ""
	if instructions != "" {
		hash := sha256.Sum256([]byte(instructions))
		digest = hex.EncodeToString(hash[:])
	}
	if t.userInstructionsDigest == digest {
		return false
	}
	t.userInstructionsDigest = digest
	return true
}

func (e *Engine) localHostRulesSnapshot(secret string) (string, string) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	if host == nil {
		return "", ""
	}
	return host.projectRulesDigest, host.userInstructionsDigest
}

func (e *Engine) commitLocalHostRules(secret string, turn *LocalHostTurn) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	if host == nil {
		return
	}
	host.projectRulesDigest = turn.projectRulesDigest
	host.userInstructionsDigest = turn.userInstructionsDigest
}

func (e *Engine) SetLocalHostEndpoint(endpoint string) { e.localHostEndpoint = endpoint }
func (e *Engine) newLocalHost(id string, antigravity bool) (string, []acp.MCPServer, error) {
	if e.localHostEndpoint == "" {
		return "", nil, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	secret := e.registerLocalHost(id, antigravity)
	return secret, []acp.MCPServer{{Name: agenthost.Name, Command: executable, Args: []string{"mcp", "--host"}, Env: []acp.EnvVar{{Name: "PUDDING_MCP_HOST_URL", Value: e.localHostEndpoint}, {Name: "PUDDING_MCP_HOST_TOKEN", Value: secret}}}}, nil
}
func (e *Engine) registerLocalHost(id string, antigravity bool) string {
	secret := rand.Text()

	e.localMu.Lock()
	if e.localHosts == nil {
		e.localHosts = map[string]*localAgentHost{}
	}
	e.localHosts[secret] = &localAgentHost{sessionID: id, antigravity: antigravity}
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

// Antigravity can prefer a configured server with the same name. Only skip
// its gateway confirmation if our injected server actually connected.
func (e *Engine) MarkLocalHostInitialized(secret string) {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	if host := e.localHosts[secret]; host != nil {
		host.initialized = true
	}
}

func (e *Engine) LocalHostIsAntigravity(secret string) bool {
	e.localMu.Lock()
	defer e.localMu.Unlock()
	host := e.localHosts[secret]
	return host != nil && host.antigravity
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

func (turn *LocalHostTurn) IsExecutor() bool { return activeExecution(turn.Context) != nil }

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
	if flow := currentOrchestration(callCtx); flow != nil {
		if !turn.IsExecutor() {
			if flow.plan != "" {
				return ExternalToolReply{}, errors.New("plan already accepted, end the prompt now")
			}
			if name == handoffExecutionTool {
				return e.submitLocalPlan(flow, turn, args)
			}
		} else if turn.parts.execution.Status != "" {
			return ExternalToolReply{}, errors.New("review already submitted, end the prompt now")
		} else if reason := flow.stopReason(); reason != "" {
			return ExternalToolReply{}, errors.New(reason)
		}
	}
	if name == tool.CommandRun {
		callCtx = tool.WithCommandTurnContext(callCtx, turn.Context)
	}
	reply, _, err := e.executeSessionTool(callCtx, turn.SessionID, turn.active, &turn.state, turn.parts, externalRequest{name: name, args: args, readOnlyRoots: turn.readOnlyRoots}, "")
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
