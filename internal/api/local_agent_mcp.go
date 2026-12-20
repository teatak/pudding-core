package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/teatak/pudding-core/internal/agenthost"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/tool"
)

func localHostTools(antigravity bool) []debugMCPTool {
	runDescription := "Execute a Pudding tool in the current conversation and user turn. Use the exact tool name and arguments from discover_tools. No bindingID or turnID is needed. All operations inherit the conversation's permissions. Read updated projectInstructions and instructions in results."
	if antigravity {
		runDescription += ` After generating an image in this Antigravity conversation, call builtin_attachment_present once with {"scope":"antigravity","path":"<filename>"} (filename only); in Code mode, show a generated project or temp image once with {"scope":"project"|"temp","path":"<path>"}. Pudding displays it in chat; omit its local path and Markdown image from your reply.`
	} else {
		runDescription += ` In Code mode, to show a generated image from an authorized project or temp path in chat, call builtin_attachment_present once with {"scope":"project"|"temp","path":"<path>"}. Pudding displays it in chat; omit its local path and Markdown image from your reply.`
	}
	return []debugMCPTool{
		{Name: agenthost.DiscoverTools, Description: "Discover tools, plugins and Skills on demand. Search text in query or queries returns matching tool names and short descriptions. Use exact names in queries (up to 16) for full descriptions and inputSchemas. Request needed names from remainingTools in a new query before using run_tool. Reuse known schemas. For the catalog alone set includeInstructions:false. Call without arguments only to restore all instructions after compaction. Pudding supplies projectInstructions and userInstructions initially and on changes.", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"queries":{"type":"array","items":{"type":"string"},"maxItems":16},"includeInstructions":{"type":"boolean"}},"additionalProperties":false}`)},
		{Name: agenthost.RunTool, Description: runDescription, InputSchema: json.RawMessage(`{"type":"object","properties":{"tool":{"type":"string"},"arguments":{"type":"object"}},"required":["tool","arguments"],"additionalProperties":false}`)},
	}
}

// Keep whole schemas and all instruction updates. The first exact request
// always gets through even when its definition alone exceeds the target.
func marshalToolMatches(catalog map[string]any, items []map[string]any) ([]byte, error) {
	catalog["matches"] = items
	raw, err := json.Marshal(catalog)
	if err != nil || len(raw) <= tool.ModelPreviewBytes || len(items) < 2 {
		return raw, err
	}
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item["name"].(string)
	}
	// Exact matches are already ranked before keyword summaries. The caller
	// can request deferred names directly, with no cursor state or re-execution.
	n := sort.Search(len(items), func(i int) bool {
		catalog["matches"], catalog["remainingTools"] = items[:i+1], names[i+1:]
		// Each entry was already serialized successfully above.
		b, _ := json.Marshal(catalog)
		return len(b) > tool.ModelPreviewBytes
	})
	n = max(1, n)
	catalog["matches"], catalog["remainingTools"] = items[:n], names[n:]
	return json.Marshal(catalog)
}

func (s *Server) serveLocalAgentMCP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	secret := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.Header.Get("Origin") != "" || r.Header.Get("X-Pudding-Request-Source") != "" || !s.engine.HasLocalHost(secret) {
		http.Error(w, "host connection unavailable", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	var request debugMCPRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	if err := decoder.Decode(&request); err != nil || request.JSONRPC != "2.0" || request.Method == "" || (len(request.ID) > 0 && !debugMCPValidID(request.ID)) {
		debugMCPError(w, 400, nil, -32600, "invalid JSON-RPC request")
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		debugMCPError(w, 400, request.ID, -32600, "expected one request")
		return
	}
	if len(request.ID) == 0 {
		w.WriteHeader(202)
		return
	}
	var result any
	switch request.Method {
	case "initialize":
		s.engine.MarkLocalHostInitialized(secret)
		result = map[string]any{"protocolVersion": debugMCPProtocolVersion, "serverInfo": map[string]string{"name": agenthost.Name, "version": "1"}, "capabilities": map[string]any{"tools": map[string]any{}}, "instructions": "Pudding supplies new or changed instructions; call discover_tools without arguments to recover all active instructions after compaction. Discover tools and missing schemas with discover_tools only when needed; reuse known schemas and execute with run_tool. No per-turn catalog call is required. The host owns the conversation and Turn. Do not connect or begin/end turns. " + prompt.SessionLinkInstruction}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": localHostTools(s.engine.LocalHostIsAntigravity(secret))}
	case "tools/call":
		var in struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(request.Params, &in); err != nil {
			debugMCPError(w, 200, request.ID, -32602, "tools/call requires name and arguments")
			return
		}
		var err error
		result, err = s.localHostCall(r.Context(), secret, in.Name, in.Arguments)
		if err != nil {
			result = debugMCPFailure(err)
		}
	default:
		debugMCPError(w, 200, request.ID, -32601, "method not supported")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
}
func (s *Server) localHostCall(ctx context.Context, secret, name string, args json.RawMessage) (any, error) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if !debugMCPObject(args) {
		return nil, errors.New(`arguments must be an object. Example: discover_tools({"query":"builtin_file_slice"}) or run_tool({"tool":"builtin_file_slice","arguments":{"scope":"project","path":"README.md"}})`)
	}
	var (
		queries             []string
		includeInstructions *bool
		toolName            string
		toolArgs            json.RawMessage
	)
	switch name {
	case agenthost.DiscoverTools:
		var in struct {
			Query               string   `json:"query"`
			Queries             []string `json:"queries"`
			IncludeInstructions *bool    `json:"includeInstructions"`
		}
		decode := json.NewDecoder(bytes.NewReader(args))
		decode.DisallowUnknownFields()
		if err := decode.Decode(&in); err != nil {
			return nil, fmt.Errorf("invalid arguments for discover_tools: %w. Allowed properties: query (optional string), queries (optional array of strings), includeInstructions (optional boolean). Example: discover_tools({\"query\":\"builtin_file_slice\"})", err)
		}
		if len(in.Queries) > maxAgentCatalogQueries {
			return nil, fmt.Errorf("invalid arguments for discover_tools: queries accepts at most %d items", maxAgentCatalogQueries)
		}
		queries = normalizeCatalogQueries(in.Query, in.Queries)
		includeInstructions = in.IncludeInstructions
	case agenthost.RunTool:
		var in struct {
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
		}
		decode := json.NewDecoder(bytes.NewReader(args))
		decode.DisallowUnknownFields()
		if err := decode.Decode(&in); err != nil {
			return nil, fmt.Errorf("invalid arguments for run_tool: %w. Required properties: tool (string), arguments (object). Example: run_tool({\"tool\":\"builtin_file_slice\",\"arguments\":{\"scope\":\"project\",\"path\":\"README.md\"}})", err)
		}
		if in.Tool == "" || !debugMCPObject(in.Arguments) {
			return nil, errors.New(`tool must be a nonempty name and arguments an object. Example: {"tool":"builtin_file_slice","arguments":{"scope":"project","path":"README.md"}}. Query discover_tools for the tool's exact schema.`)
		}
		toolName = in.Tool
		toolArgs = in.Arguments
	default:
		return nil, fmt.Errorf("unknown tool %q; use discover_tools or run_tool", name)
	}
	turn, release, err := s.engine.AcquireLocalHost(secret)
	if err != nil {
		return nil, fmt.Errorf("this user turn is no longer active: %w; wait for the next user request", err)
	}
	defer release()
	callCtx, cancel := context.WithCancel(turn.Context)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	sess, err := s.store.GetSession(callCtx, turn.SessionID)
	if err != nil {
		return nil, err
	}
	if name == agenthost.DiscoverTools {
		catalog, err := s.sessionToolCatalog(callCtx, sess, turn.TurnID, s.engine.LocalHostMode(turn, sess.ActiveMode), queries, false)
		if err != nil {
			return nil, err
		}
		fullInstructions := len(queries) == 0
		if includeInstructions != nil {
			fullInstructions = *includeInstructions
		}
		if rules, ok := catalog["projectInstructions"].(string); ok {
			changed := turn.SyncProjectRules(rules)
			if !fullInstructions && !changed {
				delete(catalog, "projectInstructions")
			}
		}
		userInstructions, err := s.engine.ExternalUserInstructions()
		if err != nil {
			return nil, err
		}
		userChanged := turn.SyncUserInstructions(userInstructions)
		if (fullInstructions && userInstructions != "") || userChanged {
			catalog["userInstructions"] = userInstructions
		}
		guides := catalog["instructions"].(map[string]json.RawMessage)
		if err := turn.FilterGuides(guides, fullInstructions); err != nil {
			return nil, err
		}
		// Lifecycle identifiers belong to the host, not model arguments.
		delete(catalog, "activeTurnID")
		if len(queries) > 0 {
			matches := catalog["matches"].([]debugMCPTool)
			items := make([]map[string]any, 0, len(matches))
			for _, match := range matches {
				exact := slices.ContainsFunc(queries, func(q string) bool { return strings.EqualFold(match.Name, q) })
				description := match.Description
				if text := []rune(description); !exact && len(text) > 160 {
					description = string(text[:159]) + "…"
				}
				item := map[string]any{"name": match.Name, "description": description}
				if exact {
					item["inputSchema"] = match.InputSchema
				}
				items = append(items, item)
			}
			raw, err := marshalToolMatches(catalog, items)
			return debugMCPText(string(raw)), err
		}
		raw, err := json.Marshal(catalog)
		return debugMCPText(string(raw)), err
	}
	reply, err := s.engine.CallLocalHost(callCtx, turn, toolName, toolArgs)
	if err != nil {
		return nil, err
	}
	result, err := s.agentToolReply(callCtx, sess, turn.TurnID, reply, turn)
	if err != nil {
		return nil, err
	}
	// Include refreshed rules as MCP text blocks; clients may discard extension
	// fields outside the standard CallToolResult content array.
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	var out struct {
		debugMCPResult
		Instructions        map[string]json.RawMessage `json:"instructions"`
		ProjectInstructions *string                    `json:"projectInstructions"`
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if turn.IsExecutor() && engine.CanVerifyExecution(reply.Result.Name, reply.Result.Ok) {
		out.Content = append(out.Content, map[string]any{"type": "text", "text": "[verification ID: " + reply.Result.CallID + "]"})
	}
	if err := turn.FilterGuides(out.Instructions, false); err != nil {
		return nil, err
	}
	if out.ProjectInstructions != nil && !turn.SyncProjectRules(*out.ProjectInstructions) {
		out.ProjectInstructions = nil
	}
	if len(out.Instructions) > 0 || out.ProjectInstructions != nil {
		payload := map[string]any{}
		if len(out.Instructions) > 0 {
			payload["instructions"] = out.Instructions
		}
		if out.ProjectInstructions != nil {
			payload["projectInstructions"] = out.ProjectInstructions
		}
		instructions, _ := json.Marshal(payload)
		out.Content = append(out.Content, map[string]any{"type": "text", "text": string(instructions)})
	}
	return out.debugMCPResult, nil
}
