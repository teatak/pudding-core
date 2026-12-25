package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/computer"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/skill"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

const debugMCPTestPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jGZkAAAAASUVORK5CYII="

type debugMCPTestServer struct {
	engine  *engine.Engine
	hub     *event.Hub
	server  *httptest.Server
	store   *storetest.Store
	browser *tool.BrowserMCPRunner
	home    string
}

func newDebugMCPTestServer(t *testing.T, options ...tool.BuiltinOption) debugMCPTestServer {
	t.Helper()
	st := storetest.New(t)
	if err := st.PutProviderProfile(context.Background(), &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "mock-model"}}}); err != nil {
		t.Fatal(err)
	}
	homeDir := t.TempDir()
	hub := event.NewHub()
	browser := tool.NewBrowserMCPRunner(homeDir)
	plugins := plugin.NewService(homeDir, st).WithRuntimeSource(browser)
	skills := skill.NewService(homeDir)
	builtins := tool.NewBuiltinRunner(append([]tool.BuiltinOption{tool.WithHomeDir(homeDir), tool.WithHistorySearch(st), tool.WithPluginEndpoints(plugins), tool.WithSkills(skills)}, options...)...)
	t.Cleanup(func() { _ = builtins.Close() })
	plugins.WithBuiltinToolAvailability(builtins.ToolAvailable)
	runner := tool.NewMultiRunner(builtins, browser)
	eng := engine.New(st, hub, registry.Static(mock.New()), st, engine.WithAttachmentHome(homeDir), engine.WithTools(runner), engine.WithPlugins(plugins), engine.WithSkills(skills))
	srv := httptest.NewServer(New(eng, st, st, hub).WithHome(homeDir).WithPlugins(plugins).WithSkills(skills).WithBrowserMCP(browser).Handler(testToken, nil))
	t.Cleanup(srv.Close)
	return debugMCPTestServer{engine: eng, hub: hub, server: srv, store: st, browser: browser, home: homeDir}
}

func debugMCPRequestForTest(t *testing.T, srvURL, method string, params any, notification bool) (json.RawMessage, http.Header) {
	t.Helper()
	payload := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if !notification {
		payload["id"] = "test-request"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest(http.MethodPost, srvURL+"/mcp", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", debugMCPProtocolVersion)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if notification {
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("notification HTTP status = %d", resp.StatusCode)
		}
		return nil, resp.Header
	}
	var body struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(body.Error) > 0 || body.ID != "test-request" {
		t.Fatalf("%s: HTTP %d, response %+v", method, resp.StatusCode, body)
	}
	return body.Result, resp.Header
}

func debugMCPListForTest(t *testing.T, url string) map[string]debugMCPTool {
	t.Helper()
	return debugMCPListQueryForTest(t, url, "")
}

func debugMCPListQueryForTest(t *testing.T, url, query string) map[string]debugMCPTool {
	t.Helper()
	endpoint := url + "/mcp"
	if query != "" {
		endpoint += "?" + query
	}
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "test-request", "method": "tools/list", "params": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", debugMCPProtocolVersion)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(body.Error) > 0 || body.ID != "test-request" {
		t.Fatalf("tools/list: HTTP %d, response %+v", resp.StatusCode, body)
	}
	var result struct {
		Tools []debugMCPTool `json:"tools"`
	}
	if err := json.Unmarshal(body.Result, &result); err != nil {
		t.Fatal(err)
	}
	tools := make(map[string]debugMCPTool, len(result.Tools))
	for _, item := range result.Tools {
		if !debugMCPObject(item.InputSchema) {
			t.Fatalf("invalid tool schema for %s: %s", item.Name, item.InputSchema)
		}
		tools[item.Name] = item
	}
	return tools
}

func debugMCPCallForTest(t *testing.T, url, name string, args any) debugMCPResult {
	t.Helper()
	data, _ := debugMCPRequestForTest(t, url, "tools/call", map[string]any{"name": name, "arguments": args}, false)
	var result debugMCPResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("%s failed: %+v", name, result.Content)
	}
	return result
}

func debugMCPBindingForTest(t *testing.T, url string, args any) map[string]any {
	t.Helper()
	result := debugMCPCallForTest(t, url, debugMCPSessionTool, args)
	var binding map[string]any
	if len(result.Content) != 1 {
		t.Fatalf("unexpected binding content: %+v", result.Content)
	}
	text, _ := result.Content[0]["text"].(string)
	if err := json.Unmarshal([]byte(text), &binding); err != nil {
		t.Fatal(err)
	}
	return binding
}

func TestDebugMCPListsTools(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	data, headers := debugMCPRequestForTest(t, fixture.server.URL, "initialize", map[string]any{
		"protocolVersion": debugMCPProtocolVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "test", "version": "1"},
	}, false)
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
		Instructions    string `json:"instructions"`
		Capabilities    struct {
			Tools struct {
				ListChanged bool `json:"listChanged"`
			} `json:"tools"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(data, &initialized); err != nil {
		t.Fatal(err)
	}
	if initialized.ProtocolVersion != debugMCPProtocolVersion || initialized.Capabilities.Tools.ListChanged || headers.Get("Mcp-Session-Id") != "" {
		t.Fatalf("unexpected initialization: %s, headers %v", data, headers)
	}
	if !strings.Contains(initialized.Instructions, prompt.SessionLinkInstruction) {
		t.Fatalf("initialization missing conversation link guidance: %s", data)
	}
	debugMCPRequestForTest(t, fixture.server.URL, "notifications/initialized", map[string]any{}, true)
	debugMCPRequestForTest(t, fixture.server.URL, "ping", map[string]any{}, false)
	listed := debugMCPListForTest(t, fixture.server.URL)
	for _, name := range []string{tool.TimeGetCurrent, tool.FileList, tool.PluginLoad, debugMCPSessionTool, debugMCPToolSearchTool, debugMCPToolCallTool} {
		if _, ok := listed[name]; !ok {
			t.Fatalf("missing tool %s", name)
		}
	}
	if _, ok := listed[tool.MediaRead]; ok {
		t.Fatal("non-core tool should not appear in default compact tools/list")
	}
	allListed := debugMCPListQueryForTest(t, fixture.server.URL, "tools=all")
	if _, ok := allListed[tool.MediaRead]; !ok {
		t.Fatal("non-core tool missing from tools=all list")
	}
	search := debugMCPCallForTest(t, fixture.server.URL, debugMCPToolSearchTool, map[string]string{"group": "subagent"})
	if len(search.Content) != 2 || search.Content[1]["text"] != prompt.SessionLinkInstruction {
		t.Fatalf("tool discovery missing conversation link guidance: %+v", search)
	}
	var group struct {
		Tools []debugMCPTool `json:"tools"`
	}
	if err := json.Unmarshal([]byte(search.Content[0]["text"].(string)), &group); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, def := range group.Tools {
		names = append(names, def.Name)
	}
	slices.Sort(names)
	want := []string{tool.SubtaskArchive, tool.SubtaskDispatch, tool.SubtaskList, tool.SubtaskReset, tool.SubtaskRestore, tool.SubtaskSend, tool.SubtaskStop, tool.SubtaskWait}
	if !slices.Equal(names, want) {
		t.Fatalf("subagent tool group = %v, want %v", names, want)
	}
	first := debugMCPBindingForTest(t, fixture.server.URL, map[string]any{})
	second := debugMCPBindingForTest(t, fixture.server.URL, map[string]any{})
	if first["sessionID"] != second["sessionID"] || first["mode"] != "code" || first["debug"] != true {
		t.Fatalf("debug session not reused: first=%v second=%v", first, second)
	}
}

func TestDebugMCPCallsBuiltinTools(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	result := debugMCPCallForTest(t, fixture.server.URL, tool.TimeGetCurrent, map[string]string{"timezone": "UTC"})
	if len(result.Content) != 1 || result.Content[0]["type"] != "text" {
		t.Fatalf("time content = %+v", result.Content)
	}
	binding := debugMCPBindingForTest(t, fixture.server.URL, map[string]any{})
	sessionID := binding["sessionID"].(string)
	image, err := base64.StdEncoding.DecodeString(debugMCPTestPNG)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := attachment.NewService(fixture.home).StoreReader(sessionID, "test.png", "image/png", bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	media := debugMCPCallForTest(t, fixture.server.URL, tool.MediaRead, map[string]string{"source": "attachment", "attachmentKey": stored.AttachmentKey})
	images := 0
	for _, content := range media.Content {
		if content["type"] == "image" {
			images++
			if content["mimeType"] != "image/png" || content["data"] != debugMCPTestPNG {
				t.Fatalf("media image changed: %+v", content)
			}
		}
	}
	if images != 1 {
		t.Fatalf("media returned %d images", images)
	}
	session, err := fixture.store.GetSession(context.Background(), sessionID)
	if err != nil || session.Running {
		t.Fatalf("tool turn not finished: session=%+v err=%v", session, err)
	}
	messages, err := fixture.store.ListMessages(context.Background(), sessionID, 0)
	if err != nil || len(messages) == 0 {
		t.Fatalf("tool calls did not persist ordinary history: count=%d err=%v", len(messages), err)
	}
}

func TestDebugMCPCallsDesktopTool(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	if _, ok := debugMCPListQueryForTest(t, fixture.server.URL, "tools=all")["widget_inspect"]; ok {
		t.Fatal("widget tool appeared before Desktop connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(fixture.server.URL, "http")+"/mcp/ws?token="+testToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	calls := make(chan map[string]any, 1)
	go debugMCPDesktopFixture(ctx, conn, calls)
	// Wait only for the ordinary asynchronous runtime registration handshake.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		definitions, err := fixture.browser.ListRuntimeDefinitions(ctx, "desktop-test")
		if err != nil {
			t.Fatal(err)
		}
		if len(definitions) > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("Desktop registration did not finish")
		case <-ticker.C:
		}
	}
	if _, ok := debugMCPListQueryForTest(t, fixture.server.URL, "tools=all")["widget_inspect"]; !ok {
		t.Fatal("Desktop tool missing after registration")
	}
	if _, ok := debugMCPListForTest(t, fixture.server.URL)["widget_inspect"]; ok {
		t.Fatal("Desktop widget tool should be discovered via pudding_tool_search in compact mode")
	}
	searchRes := debugMCPCallForTest(t, fixture.server.URL, debugMCPToolSearchTool, map[string]any{"group": "widget"})
	var searched struct {
		TotalMatches int `json:"totalMatches"`
		Tools        []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(searchRes.Content[0]["text"].(string)), &searched); err != nil {
		t.Fatal(err)
	}
	if searched.TotalMatches != 1 || len(searched.Tools) != 1 || searched.Tools[0].Name != "widget_inspect" || !debugMCPObject(searched.Tools[0].InputSchema) {
		t.Fatalf("unexpected widget search result: %+v", searched)
	}
	binding := debugMCPBindingForTest(t, fixture.server.URL, map[string]any{})
	if binding["runtimeID"] != "desktop-test" {
		t.Fatalf("runtime was not selected: %v", binding)
	}
	result := debugMCPCallForTest(t, fixture.server.URL, debugMCPToolCallTool, map[string]any{"name": "widget_inspect", "arguments": map[string]string{"id": "fixture-widget"}})
	images := 0
	for _, content := range result.Content {
		if content["type"] == "image" {
			images++
			if content["data"] != debugMCPTestPNG || content["mimeType"] != "image/png" {
				t.Fatalf("Desktop PNG changed: %+v", content)
			}
		}
	}
	if images != 1 {
		t.Fatalf("Desktop returned %d images instead of one", images)
	}
	select {
	case call := <-calls:
		args := call["arguments"].(map[string]any)
		if args["_pudding_session_id"] != binding["sessionID"] || args["id"] != "fixture-widget" {
			t.Fatalf("wrong Desktop tool scope: %v", args)
		}
	case <-ctx.Done():
		t.Fatal("Desktop did not receive tools/call")
	}
	debugMCPCallForTest(t, fixture.server.URL, tool.PluginUnload, map[string]string{"plugin_id": "widget-authoring"})
	if _, ok := debugMCPListQueryForTest(t, fixture.server.URL, "tools=all")["widget_inspect"]; ok {
		t.Fatal("tools/list reloaded an explicitly unloaded plugin")
	}
	debugMCPCallForTest(t, fixture.server.URL, tool.PluginLoad, map[string]string{"plugin_id": "widget-authoring"})
	if _, ok := debugMCPListQueryForTest(t, fixture.server.URL, "tools=all")["widget_inspect"]; !ok {
		t.Fatal("explicitly reloaded Desktop tool missing")
	}
}

func debugMCPDesktopFixture(ctx context.Context, conn *websocket.Conn, calls chan<- map[string]any) {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(data, &request) != nil || len(request.ID) == 0 {
			continue
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "serverInfo": map[string]string{"name": "Desktop test", "version": "1"}, "runtimeInfo": map[string]string{"id": "desktop-test", "type": "desktop"}, "capabilities": map[string]any{"tools": map[string]any{}}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "widget_inspect", "description": "Inspect the fixture widget", "capability": "code", "pluginID": "widget-authoring", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]string{"type": "string"}}}}}}
		case "plugins/list":
			result = map[string]any{"plugins": []any{map[string]string{"id": "widget-authoring", "name": "Widget Authoring", "requiredMode": "code"}}}
		case "tools/call":
			select {
			case calls <- request.Params:
			case <-ctx.Done():
				return
			}
			result = debugMCPResult{Content: []map[string]any{{"type": "text", "text": `{"ok":true,"widgetID":"fixture-widget"}`}, {"type": "image", "mimeType": "image/png", "data": debugMCPTestPNG}}}
		default:
			result = map[string]any{}
		}
		response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		if err != nil || conn.Write(ctx, websocket.MessageText, response) != nil {
			return
		}
	}
}

func TestDebugMCPSwitchesSession(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	ctx := context.Background()
	debug := debugMCPBindingForTest(t, fixture.server.URL, map[string]any{})
	profile, err := fixture.store.OpenAssistant(ctx, "Puddy", "mock", "mock-model", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	bound := debugMCPBindingForTest(t, fixture.server.URL, map[string]string{"sessionID": "personal"})
	if bound["sessionID"] != profile.Assistant.SessionID || bound["mode"] != "chat" || bound["debug"] != false {
		t.Fatalf("wrong assistant binding: %v", bound)
	}
	if _, ok := debugMCPListForTest(t, fixture.server.URL)[tool.AssistantRename]; !ok {
		t.Fatal("assistant tools missing from its own session")
	}
	debugMCPCallForTest(t, fixture.server.URL, tool.AssistantRename, map[string]string{"name": "MCP Puddy"})
	profile, err = fixture.store.GetAssistant(ctx)
	if err != nil || profile.Assistant.Name != "MCP Puddy" {
		t.Fatalf("assistant tool did not use bound session: profile=%+v err=%v", profile, err)
	}
	bound = debugMCPBindingForTest(t, fixture.server.URL, map[string]string{"sessionID": profile.Assistant.SessionID, "mode": "work"})
	session, err := fixture.store.GetSession(ctx, profile.Assistant.SessionID)
	if err != nil || session.ActiveMode != store.ModeWork || session.ModeLease != store.ModeLeaseSession || len(session.LoadedPluginIDs) != 0 || bound["mode"] != "work" {
		t.Fatalf("existing session mode/plugin state = %+v, err=%v", session, err)
	}
	bound = debugMCPBindingForTest(t, fixture.server.URL, map[string]string{"sessionID": "debug", "mode": "chat"})
	if bound["sessionID"] != debug["sessionID"] || bound["mode"] != "chat" {
		t.Fatalf("debug binding did not switch back: %v", bound)
	}
	if _, ok := debugMCPListForTest(t, fixture.server.URL)[tool.FileList]; ok {
		t.Fatal("Code tool remained visible after changing mode to Chat")
	}
}

func externalMCPPostForTest(t *testing.T, baseURL string) func(string, string, any, int) map[string]any {
	t.Helper()
	return func(path, credential string, input any, expected int) map[string]any {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest("POST", baseURL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Pudding-Binding", credential)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err = json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != expected {
			t.Fatalf("%s status %d: %v", path, resp.StatusCode, out["error"])
		}
		return out
	}
}

func approveExternalMCPTurnForTest(t *testing.T, fixture debugMCPTestServer, sessionID string) <-chan error {
	t.Helper()
	events, unsubscribe := fixture.hub.Subscribe(sessionID)
	t.Cleanup(unsubscribe)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	approved := make(chan error, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				approved <- ctx.Err()
				return
			case ev := <-events:
				if ev.Kind == event.ApprovalRequested {
					approved <- fixture.engine.ApproveApproval(ctx, sessionID, ev.ApprovalID, engine.ApprovalScopeTurn, nil)
					return
				}
			}
		}
	}()
	return approved
}

func TestExternalMCPAgentHandoff(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	ctx := context.Background()
	sid := "handoff"
	if err := fixture.store.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := func() any { return post("/sessions/handoff/mcp-agents", "", nil, 201)["invite"] }
	connect := func(code any, credential string, status int) map[string]any {
		return post("/agent-mcp/connect", credential, map[string]any{"invite": code, "name": "Same app"}, status)
	}
	old := connect(invite(), "", 200)["credential"].(string)
	abandoned, next := invite(), invite()
	connect(abandoned, "", 404)
	turn := post("/agent-mcp/begin", old, map[string]string{"task": "Current work"}, 200)["turnID"]
	post("/sessions/handoff/mcp-agents", "", nil, 409)
	connect(next, "", 409)
	post("/agent-mcp/end", old, map[string]any{"turnID": turn}, 200)
	newCredential := strings.Repeat("ab", 32)
	if got := connect(next, newCredential, 200)["credential"]; got != newCredential {
		t.Fatal("prepared credential was not accepted")
	}
	connect(next, "", 404)
	post("/agent-mcp/begin", old, map[string]string{"task": "Stale chat"}, 404)
	nextTurn := post("/agent-mcp/begin", newCredential, map[string]string{"task": "New work"}, 200)["turnID"]
	post("/agent-mcp/end", newCredential, map[string]any{"turnID": nextTurn}, 200)
	// The end response precedes the external turn's final queue and task queries.
	fixture.engine.Wait()
	bindings, err := fixture.store.ListAgentBindings(ctx, sid)
	if err != nil || len(bindings) != 1 {
		t.Fatalf("bindings=%v err=%v", bindings, err)
	}
}

func TestExternalMCPPageEditUsesOneBoundTurn(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	ctx := context.Background()
	for _, sid := range []string{"bound", "other"} {
		if err := fixture.store.CreateSession(ctx, &store.Session{ID: sid, Provider: "mock", Model: "mock-model", ActiveMode: store.ModeChat}); err != nil {
			t.Fatal(err)
		}
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	bind := func(sid string, branded bool) string {
		invite := post("/sessions/"+sid+"/mcp-agents", "", nil, 201)["invite"]
		in := map[string]any{"invite": invite, "name": "Example Agent"}
		if branded {
			in["title"] = "Example App"
			in["iconPNGBase64"] = debugMCPTestPNG
		} else {
			in["icons"] = []map[string]string{{"src": "data:image/png;base64," + debugMCPTestPNG}}
		}
		credential := post("/agent-mcp/connect", "", in, 200)["credential"].(string)
		post("/agent-mcp/connect", "", in, 404)
		return credential
	}
	credential, other := bind("bound", true), bind("other", false)
	bindings, err := fixture.store.ListAgentBindings(ctx, "bound")
	if err != nil || len(bindings) != 1 || bindings[0].Title != "Example App" || bindings[0].IconPNGBase64 != debugMCPTestPNG {
		t.Fatalf("stored client identities: %+v, err=%v", bindings, err)
	}
	otherBindings, err := fixture.store.ListAgentBindings(ctx, "other")
	if err != nil || len(otherBindings) != 1 || otherBindings[0].Title != "" || otherBindings[0].IconPNGBase64 != "" {
		t.Fatalf("stored other identity: %+v, err=%v", otherBindings, err)
	}
	turn := post("/agent-mcp/begin", credential, map[string]string{"task": "Edit a page"}, 200)["turnID"].(string)
	execute := func(name string, args map[string]any) map[string]any {
		t.Helper()
		out := post("/agent-mcp/call", credential, map[string]any{"turnID": turn, "tool": name, "arguments": args}, 200)
		content := out["content"].([]any)[0].(map[string]any)["text"].(string)
		if out["isError"] == true {
			t.Fatalf("%s: %s", name, content)
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(content), &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	approved := approveExternalMCPTurnForTest(t, fixture, "bound")
	execute(tool.RequestCapability, map[string]any{"targetMode": "code", "reason": "Edit page for this request", "projectDirs": []string{t.TempDir()}})
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	for binding, mode := range map[string]string{credential: "code", other: "chat"} {
		state := post("/agent-mcp/tools", binding, nil, 200)
		if state["mode"] != mode {
			t.Fatalf("binding mode %v, want %s", state["mode"], mode)
		}
	}
	if guide := execute(tool.PluginLoad, map[string]any{"plugin_id": "page-authoring"}); guide["content"] == nil || guide["instructionStatus"] != "current" {
		t.Fatal("missing current plugin body")
	}
	page := execute(tool.PageCreate, map[string]any{"name": "Test", "body": ""})
	op := execute(tool.PageEdit, map[string]any{"item_id": page["itemID"], "action": "begin", "from": 0, "to": 0, "expected_hash": page["contentHash"]})
	execute(tool.PageEdit, map[string]any{"item_id": page["itemID"], "action": "commit", "operation_id": op["operationID"], "lease_token": op["leaseToken"], "replacement": "saved"})
	if body := execute(tool.PageRead, map[string]any{"item_id": page["itemID"]})["body"]; body != "saved" {
		t.Fatalf("unexpected body %v", body)
	}
	post("/agent-mcp/end", other, map[string]string{"turnID": turn}, 409)
	post("/agent-mcp/end", credential, map[string]string{"turnID": turn, "summary": "Saved"}, 200)
	post("/agent-mcp/call", credential, map[string]string{"turnID": turn, "tool": tool.TimeGetCurrent}, 409)
	history, err := fixture.store.GetConversationTurn(ctx, "bound", turn)
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		ExternalAgent store.ExternalAgentIdentity `json:"externalAgent"`
	}
	if err := json.Unmarshal(history.Messages[0].Metadata, &metadata); err != nil || metadata.ExternalAgent != bindings[0].ExternalAgentIdentity {
		t.Fatalf("external turn identity: %+v, err=%v", metadata, err)
	}
	events, err := fixture.store.EventsAfter(ctx, "bound", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(ev event.Event) bool {
		return ev.Kind == event.TurnStarted && ev.TurnID == turn && bytes.Equal(ev.Payload, history.Messages[0].Metadata)
	}) {
		t.Fatal("turn.started must carry the same external identity as history")
	}
	var calls int
	for _, m := range history.Messages {
		for _, p := range m.Parts {
			if p.Type == store.ContentPartToolUse {
				calls++
			}
		}
	}
	if fresh := post("/agent-mcp/tools", credential, nil, 200); fresh["mode"] != "chat" {
		t.Fatal("turn-only mode survived end")
	}
	if calls != 6 || history.Status != store.TurnCompleted {
		t.Fatalf("stored calls %d, status %s", calls, history.Status)
	}
	t.Run("disconnect one agent during its next turn", func(t *testing.T) {
		id := post("/agent-mcp/begin", credential, map[string]string{"task": "Second task"}, 200)["turnID"].(string)
		resp := req(t, http.MethodDelete, fixture.server.URL+"/sessions/bound/mcp-agents/"+bindings[0].ID, nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("disconnect: %s", resp.Status)
		}
		post("/agent-mcp/status", credential, nil, 404)
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := fixture.engine.WaitSession(wait, "bound"); err != nil {
			t.Fatal(err)
		}
		stopped, err := fixture.store.GetConversationTurn(ctx, "bound", id)
		if err != nil || stopped.Status != store.TurnCancelled {
			t.Fatalf("disconnected turn: %+v, err=%v", stopped, err)
		}
		post("/agent-mcp/status", other, map[string]string{"turnID": id}, 404)
		next := post("/agent-mcp/begin", other, map[string]string{"task": "Continue independently"}, 200)["turnID"].(string)
		post("/agent-mcp/end", other, map[string]string{"turnID": next}, 200)
		post("/agent-mcp/disconnect", other, nil, 200)
		post("/agent-mcp/status", other, nil, 404)
	})
}

func TestExternalMCPSharedEndpointRefreshesPluginSkill(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"value":42}}`))
	}))
	defer endpoint.Close()
	fixture := newDebugMCPTestServer(t)
	dir := filepath.Join(fixture.home, "plugins", "notes")
	skillDir := filepath.Join(dir, "skills", "read")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`id: notes
name: Notes
auth: {required: false}
skills: [skills/read/SKILL.md]
endpoints:
  notes_api: {kind: rest, url: '%[1]s'}
  notes_graph: {kind: graphql, url: '%[1]s'}
`, endpoint.URL)
	if err := os.WriteFile(filepath.Join(dir, plugin.PluginFileName), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	writeGuide := func(body string) string {
		t.Helper()
		document := "---\nname: read\ndescription: Read notes.\n---\n" + body
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(document), 0600); err != nil {
			t.Fatal(err)
		}
		return document
	}
	initialGuide := writeGuide("Initial guide")
	session := &store.Session{
		ID: "notes-session", Provider: "mock", Model: "mock-model", ActiveMode: store.ModeWork,
		ModeLease: store.ModeLeaseSession, LoadedPluginIDs: []string{"notes"},
	}
	if err := fixture.store.CreateSession(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/notes-session/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Reader"}, 200)["credential"].(string)
	brief := post("/agent-mcp/tools", credential, map[string]bool{"namesOnly": true}, 200)
	if names, ok := brief["tools"].([]any); !ok || !slices.Contains(names, any(tool.RESTRequest)) {
		t.Fatalf("missing REST tool in connection catalog: %v", brief)
	}
	for _, field := range []string{"instructions", "projectInstructions", "plugins", "skills", "matches"} {
		if _, exists := brief[field]; exists {
			t.Fatalf("connection catalog includes %s", field)
		}
	}
	discovery := post("/agent-mcp/tools", credential, map[string]string{"query": tool.RESTRequest}, 200)
	for _, field := range []string{"plugins", "skills", "tools"} {
		if _, exists := discovery[field]; exists {
			t.Fatalf("targeted lookup includes %s", field)
		}
	}
	discovered, _ := discovery["instructions"].(map[string]any)
	initial, _ := discovered["plugin_skill:notes"].(map[string]any)
	if initial["content"] != initialGuide {
		t.Fatalf("missing plugin guide in REST tool discovery: %v", discovered)
	}
	batch := post("/agent-mcp/tools", credential, map[string]any{
		"queries": []string{tool.RESTRequest, tool.GraphQLRequest, tool.RESTRequest},
	}, 200)
	matches, _ := batch["matches"].([]any)
	if len(matches) != 2 {
		t.Fatalf("expected 2 deduplicated matches for batch queries, got %v", batch)
	}
	var matchNames []string
	for _, item := range matches {
		if entry, ok := item.(map[string]any); ok {
			if name, ok := entry["name"].(string); ok {
				matchNames = append(matchNames, name)
			}
		}
	}
	if !slices.Contains(matchNames, tool.RESTRequest) || !slices.Contains(matchNames, tool.GraphQLRequest) {
		t.Fatalf("unexpected batch match names: %v", matchNames)
	}
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = tool.RESTRequest
	}
	_ = post("/agent-mcp/tools", credential, map[string]any{"queries": tooMany}, 400)
	turn := post("/agent-mcp/begin", credential, map[string]string{"task": "Read the latest notes"}, 200)["turnID"]
	for _, step := range []struct {
		name, guide string
		args        map[string]string
	}{
		{tool.RESTRequest, "First guide", map[string]string{"endpoint": "notes_api", "path": "/notes"}},
		{tool.GraphQLRequest, "Updated guide", map[string]string{"endpoint": "notes_graph", "query": "{ value }"}},
	} {
		want := writeGuide(step.guide)
		call := post("/agent-mcp/call", credential, map[string]any{"turnID": turn, "tool": step.name, "arguments": step.args}, 200)
		guides, _ := call["instructions"].(map[string]any)
		guide, _ := guides["plugin_skill:notes"].(map[string]any)
		if call["isError"] == true || guide["content"] != want {
			t.Fatalf("expected %s result and its current guide %q, got %v", step.name, want, call)
		}
	}
	post("/agent-mcp/end", credential, map[string]any{"turnID": turn}, 200)
}

func TestExternalMCPSkillReadDeliversOneBodyAndRemainsRefreshable(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	dir := filepath.Join(fixture.home, "skills", "notes")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const body = "UNIQUE_NOTES_GUIDE_BODY"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: notes\ndescription: Read notes.\n---\n"+body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.CreateSession(context.Background(), &store.Session{ID: "notes", Provider: "mock", Model: "mock-model", ActiveMode: store.ModeWork}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/notes/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Reader"}, 200)["credential"].(string)
	turn := post("/agent-mcp/begin", credential, map[string]string{"task": "Read notes skill"}, 200)["turnID"]
	count := func(result map[string]any, want int) {
		t.Helper()
		data, err := json.Marshal(result)
		if err != nil || result["isError"] == true || bytes.Count(data, []byte(body)) != want {
			t.Fatalf("expected %d guide copies, got %s (%v)", want, data, err)
		}
	}
	count(post("/agent-mcp/call", credential, map[string]any{
		"turnID": turn, "tool": tool.SkillRead, "arguments": map[string]string{"skill_id": "notes"},
	}, 200), 1)
	count(post("/agent-mcp/tools", credential, map[string]string{"query": tool.TimeGetCurrent}, 200), 0)
	count(post("/agent-mcp/tools", credential, nil, 200), 1)
	count(post("/agent-mcp/call", credential, map[string]any{"turnID": turn, "tool": tool.TimeGetCurrent}, 200), 1)
	post("/agent-mcp/end", credential, map[string]any{"turnID": turn}, 200)
}

func TestExternalMCPBrowserPluginKeepsTurnApproval(t *testing.T) {
	managed := &fakeBrowserService{tabs: make(map[string]browser.TabSnapshot)}
	fixture := newDebugMCPTestServer(t, tool.WithBrowser(managed))
	ctx := context.Background()
	const sessionID = "browser-approval"
	if err := fixture.store.CreateSession(ctx, &store.Session{ID: sessionID,
		Provider: "mock", Model: "mock-model", ActiveMode: store.ModeChat}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+sessionID+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Example Agent"}, 200)["credential"].(string)
	turnID := post("/agent-mcp/begin", credential, map[string]string{"task": "Inspect browser"}, 200)["turnID"].(string)
	approved := approveExternalMCPTurnForTest(t, fixture, sessionID)
	loaded := post("/agent-mcp/call", credential, map[string]any{
		"turnID": turnID, "tool": tool.PluginLoad, "arguments": map[string]string{"plugin_id": "browser"},
	}, 200)
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	if loaded["isError"] == true {
		t.Fatalf("browser plugin load failed: %v", loaded["content"])
	}
	status := post("/agent-mcp/status", credential, nil, 200)
	if status["mode"] != "work" || status["activeTurnID"] != turnID {
		t.Fatalf("approved browser capability missing from active turn: %v", status)
	}
	result := post("/agent-mcp/call", credential, map[string]string{"turnID": turnID, "tool": tool.BrowserStatus}, 200)
	if result["isError"] == true {
		t.Fatalf("browser status rejected after plugin approval: %v", result["content"])
	}
	tab := managed.create(sessionID, "people")
	index := 7
	managed.observation = browser.ObserveResult{
		Tab: tab, TotalElements: index + 1,
		Elements:    []browser.ObservedElement{{Index: index, Tag: "button", Text: "Edit", Ref: "pudding-ref:people:7"}},
		ControlTree: []browser.ControlTreeNode{{Role: "row", Name: "E-2047"}, {Depth: 1, ElementIndex: &index}},
	}
	observed := post("/agent-mcp/call", credential, map[string]any{
		"turnID": turnID, "tool": tool.BrowserObserve, "arguments": map[string]any{"tabID": tab.ID, "offset": index},
	}, 200)
	content := observed["content"].([]any)[0].(map[string]any)["text"].(string)
	if observed["isError"] == true || !strings.Contains(content, "\nControls:\nrow \"E-2047\"\n  #7 button \"Edit\"") || !strings.Contains(content, "pudding-ref:people:7") {
		t.Fatalf("MCP browser observation lost the actionable row: %s", content)
	}
	root := t.TempDir()
	const projectRule = "Use the project's skill naming convention."
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(projectRule), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.engine.SetSessionDirectories(ctx, sessionID, []string{root}); err != nil {
		t.Fatal(err)
	}
	approved = approveExternalMCPTurnForTest(t, fixture, sessionID)
	loaded = post("/agent-mcp/call", credential, map[string]any{
		"turnID": turnID, "tool": tool.PluginLoad, "arguments": map[string]string{"plugin_id": plugin.BuiltinSkillAuthoringID},
	}, 200)
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	rules, _ := loaded["projectInstructions"].(string)
	if loaded["isError"] == true || !strings.Contains(rules, projectRule) || slices.ContainsFunc(loaded["content"].([]any), func(block any) bool {
		text, _ := block.(map[string]any)["text"].(string)
		return strings.Contains(text, projectRule)
	}) {
		t.Fatal("plugin-triggered Code approval must deliver project rules once in their own field")
	}
	post("/agent-mcp/end", credential, map[string]string{"turnID": turnID}, 200)
	status = post("/agent-mcp/status", credential, nil, 200)
	if status["mode"] != "chat" || status["activeTurnID"] != "" {
		t.Fatalf("browser capability outlived the turn: %v", status)
	}
}

type mcpObservedApp struct {
	computer.Service
	window computer.Observation
}

func (app mcpObservedApp) ListApps(context.Context, string) (computer.AppList, error) {
	apps := make([]computer.Application, 0, 160)
	for i := 0; i < 159; i++ {
		apps = append(apps, computer.Application{AppID: fmt.Sprintf("com.example.Other%d", i), Name: fmt.Sprintf("应用 %d", i), Controllable: i != 0})
	}
	apps = append(apps, computer.Application{AppID: "com.example.Editor", Name: "编辑器", Active: true, Running: true, Controllable: true, Instances: []computer.ApplicationInstance{{PID: 24, AppPath: "/Applications/Editor.app", Active: true}}})
	return computer.AppList{Apps: apps}, nil
}

func (app mcpObservedApp) Observe(context.Context, string, string, uint32, int) (computer.Observation, error) {
	return app.window, nil
}

func (app mcpObservedApp) Pointer(context.Context, string, string, uint32, computer.PointerInput) (computer.NativeAction, error) {
	return computer.NativeAction{}, &computer.OperationError{Code: "computer_background_unavailable", Message: "interrupted", Outcome: "unknown"}
}

func TestExternalMCPComputerObservationAndReadback(t *testing.T) {
	const sessionID, appID = "tree-preview", "com.example.Editor"
	windowID, parent := uint32(42), 0
	windowRole, fieldRole := "AXWindow", "AXTextField"
	snapshot := computer.Observation{AppID: appID, WindowID: &windowID, Elements: []computer.Element{
		{ElementID: "window", WindowID: &windowID, Role: &windowRole},
		{ElementID: "field", WindowID: &windowID, ParentIndex: &parent, Role: &fieldRole, Actions: []string{"set_value"}},
	}}
	fixture := newDebugMCPTestServer(t, tool.WithComputer(computer.NewManager(mcpObservedApp{window: snapshot})))
	ctx := context.Background()
	if err := fixture.store.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock-model", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.GrantComputerApp(ctx, sessionID, appID); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+sessionID+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Viewer"}, 200)["credential"].(string)
	turn := post("/agent-mcp/begin", credential, map[string]string{"task": "Inspect a window"}, 200)["turnID"].(string)
	defer post("/agent-mcp/end", credential, map[string]any{"turnID": turn}, 200)
	call := func(name string, args map[string]any) string {
		t.Helper()
		out := post("/agent-mcp/call", credential, map[string]any{"turnID": turn, "tool": name, "arguments": args}, 200)
		block := out["content"].([]any)[0].(map[string]any)
		if out["isError"] == true || block["type"] != "text" {
			t.Fatalf("%s returned %v", name, block)
		}
		return block["text"].(string)
	}
	call(tool.PluginLoad, map[string]any{"plugin_id": plugin.BuiltinComputerUseID})
	for _, query := range []string{" 编辑 ", "EXAMPLE.editor"} {
		var matches struct{ Result computer.AppList }
		raw := call(tool.ComputerListApps, map[string]any{"query": query})
		if json.Unmarshal([]byte(raw), &matches) != nil || len(matches.Result.Apps) != 1 || matches.Result.Apps[0].AppID != appID || len(matches.Result.Apps[0].Instances) != 1 || matches.Result.Apps[0].Instances[0].PID != 24 {
			t.Fatalf("application query lost its exact instance: %.200s", raw)
		}
	}
	var inventory struct {
		Ref   tool.ResultReference `json:"result_ref"`
		Total int                  `json:"total_apps"`
		Apps  [][]string
	}
	raw := call(tool.ComputerListApps, map[string]any{})
	if len(raw) > tool.ModelPreviewBytes || json.Unmarshal([]byte(raw), &inventory) != nil || inventory.Total != 160 || inventory.Ref.TurnID != turn || len(inventory.Apps) != 160 || !slices.Contains(inventory.Apps[0], "controllable=false") || !slices.Contains(inventory.Apps[159], "active") {
		t.Fatalf("unexpected compact inventory: %d bytes %.160s", len(raw), raw)
	}
	var saved struct{ Items []computer.Application }
	last := call(tool.HistoryGetMessage, map[string]any{"result_ref": inventory.Ref, "field": "/result/apps", "unit": "items", "offset": 159})
	if json.Unmarshal([]byte(last), &saved) != nil || len(saved.Items) != 1 || saved.Items[0].AppID != appID || len(saved.Items[0].Instances) != 1 || saved.Items[0].Instances[0].AppPath != "/Applications/Editor.app" {
		t.Fatalf("original app data lost: %s", last)
	}
	tree := call(tool.ComputerObserve, map[string]any{"appID": appID, "windowID": windowID})
	if !strings.Contains(tree, "\n└─ #1 AXTextField\t") || !strings.Contains(tree, `"elementID":"field"`) {
		t.Fatalf("missing actionable model-facing control: %s", tree)
	}
	header, _, _ := strings.Cut(tree, "\n")
	var meta struct {
		Ref tool.ResultReference `json:"result_ref"`
	}
	if err := json.Unmarshal([]byte(header), &meta); err != nil || meta.Ref.TurnID != turn || meta.Ref.CallID == "" {
		t.Fatalf("invalid result reference: %s", header)
	}
	page := call(tool.HistoryGetMessage, map[string]any{"result_ref": meta.Ref})
	var original struct{ Content string }
	want, err := json.Marshal(map[string]any{"ok": true, "observation": snapshot})
	if err != nil || json.Unmarshal([]byte(page), &original) != nil || original.Content != string(want) {
		t.Fatalf("canonical snapshot changed: %s", page)
	}
	if native := tool.ModelResultContent(tool.ComputerObserve, true, original.Content, turn, meta.Ref.CallID, true); native != tree {
		t.Fatal("native and MCP model views disagree")
	}
	filtered := call(tool.ComputerObserve, map[string]any{"appID": appID, "windowID": windowID, "query": "textfield"})
	if !strings.Contains(filtered, `"match":true`) || !strings.Contains(filtered, `"elementID":"field"`) || !strings.Contains(filtered, "#0 AXWindow") {
		t.Fatalf("MCP query lost matching field or parent: %s", filtered)
	}
	header, _, _ = strings.Cut(filtered, "\n")
	if err := json.Unmarshal([]byte(header), &meta); err != nil {
		t.Fatal(err)
	}
	controls := call(tool.HistoryGetMessage, map[string]any{"result_ref": meta.Ref, "field": "/observation/elements", "unit": "items", "offset": 1})
	if !strings.Contains(controls, `"elementID":"field"`) || !strings.Contains(controls, `"total_items":2`) {
		t.Fatalf("missing original AX control: %s", controls)
	}
	interrupted := post("/agent-mcp/call", credential, map[string]any{"turnID": turn, "tool": tool.ComputerAct, "arguments": map[string]any{
		"appID": appID, "windowID": windowID, "actions": []map[string]any{{"type": "click", "x": 0.1, "y": 0.2}},
	}}, 200)
	text := interrupted["content"].([]any)[0].(map[string]any)["text"].(string)
	if interrupted["isError"] != true || !strings.Contains(text, `"outcome":"unknown"`) || !strings.Contains(text, "\n└─ #1 AXTextField\t") {
		t.Fatalf("uncertain action must keep both the error and the tree: %v", interrupted)
	}
	header, _, _ = strings.Cut(text, "\n")
	if err := json.Unmarshal([]byte(header), &meta); err != nil {
		t.Fatal(err)
	}
	page = call(tool.HistoryGetMessage, map[string]any{"result_ref": meta.Ref})
	if json.Unmarshal([]byte(page), &original) != nil || !strings.Contains(original.Content, `"elements":[`) || !strings.Contains(original.Content, `"failedIndex":0`) {
		t.Fatalf("missing canonical action or observation: %s", page)
	}
}

func TestExternalMCPFilePreviews(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	root := t.TempDir()
	var lines []string
	for i := 1; i <= 30; i++ {
		lines = append(lines, fmt.Sprintf("sample line %02d", i))
	}
	if err := os.WriteFile(filepath.Join(root, "sample.txt"), []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const sessionID = "file-previews"
	if err := fixture.store.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock-model", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.engine.SetSessionDirectories(ctx, sessionID, []string{root}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+sessionID+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Code Agent"}, 200)["credential"].(string)
	turn := post("/agent-mcp/begin", credential, map[string]string{"task": "Inspect source"}, 200)["turnID"]
	defer post("/agent-mcp/end", credential, map[string]any{"turnID": turn}, 200)
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		out := post("/agent-mcp/call", credential, map[string]any{"turnID": turn, "tool": name, "arguments": args}, 200)
		raw := out["content"].([]any)[0].(map[string]any)["text"].(string)
		var fields map[string]any
		if err := json.Unmarshal([]byte(raw), &fields); err != nil || out["isError"] == true {
			t.Fatalf("%s: %s (%v)", name, raw, err)
		}
		return fields
	}
	slice := call(tool.FileSlice, map[string]any{"scope": "project", "path": "sample.txt", "start": 1, "end": 2})
	if _, duplicate := slice["content"]; duplicate || slice["numberedContent"] != "1: sample line 01\n2: sample line 02" {
		t.Fatalf("expected one numbered copy of source lines: %v", slice)
	}
	search := call(tool.FileSearch, map[string]any{"scope": "project", "path": "sample.txt", "query": "sample"})
	if search["preview_only"] != true || search["matchCount"] != float64(30) || search["shown_matches"] != float64(20) {
		t.Fatalf("unexpected search preview: %v", search)
	}
	page := call(tool.HistoryGetMessage, map[string]any{"result_ref": search["result_ref"], "field": "matches", "unit": "items", "offset": 29})
	items := page["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["text"] != "sample line 30" {
		t.Fatalf("last canonical match missing: %v", page)
	}
	// A non-computer list uses the same snapshot machinery and preserves
	// the tool's own truncation status, independent of the transport preview.
	for i := 0; i < 90; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("entry-%03d.txt", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	list := call(tool.FileList, map[string]any{"scope": "project", "path": root, "max_entries": 100})
	if list["preview_only"] != true || list["totalCount"] != float64(91) || list["truncated"] != false {
		t.Fatalf("listing metadata lost: %v", list["totalCount"])
	}
	next := list["read_more"].(map[string]any)
	args := next["arguments"].(map[string]any)
	n := len(list["entries"].([]any))
	if n == 0 || n >= 91 || args["offset"] != float64(n) || next["tool"] != tool.HistoryGetMessage {
		t.Fatalf("bad listing continuation: %v", next)
	}
	more := call(tool.HistoryGetMessage, args)
	if more["total_items"] != float64(91) || more["items"].([]any)[0].(map[string]any)["name"] != fmt.Sprintf("entry-%03d.txt", n) {
		t.Fatalf("listing gap: %v", more)
	}
}

func TestExternalMCPForegroundCommandLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture uses POSIX commands")
	}
	fixture := newDebugMCPTestServer(t)
	ctx := context.Background()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "build.sh"), []byte("printf 'compiling\\n'\nsleep 1\nprintf 'missing manifest\\n' >&2\nexit 7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	project := &store.Project{ID: "build-project", Name: "Build", RootDirs: []string{root}}
	if err := fixture.store.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	const sessionID = "build-session"
	if err := fixture.store.CreateSession(ctx, &store.Session{ApprovalMode: store.ApprovalFull, ID: sessionID, Provider: "mock", Model: "mock-model",
		ProjectID: project.ID, ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+sessionID+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Build Agent"}, 200)["credential"].(string)
	begin := func() string {
		return post("/agent-mcp/begin", credential, map[string]string{"task": "Run build"}, 200)["turnID"].(string)
	}
	call := func(turnID, name string, args map[string]any) map[string]any {
		t.Helper()
		out := post("/agent-mcp/call", credential, map[string]any{"turnID": turnID, "tool": name, "arguments": args}, 200)
		content := out["content"].([]any)[0].(map[string]any)["text"].(string)
		var result map[string]any
		if err := json.Unmarshal([]byte(content), &result); err != nil || out["isError"] == true {
			t.Fatalf("%s: %s (%v)", name, content, err)
		}
		return result
	}
	t.Run("poll through build failure", func(t *testing.T) {
		turnID := begin()
		defer post("/agent-mcp/end", credential, map[string]string{"turnID": turnID, "status": "failed"}, 200)
		started := call(turnID, tool.CommandRun, map[string]any{"command": "sh build.sh", "scope": "project", "yield_ms": 0})
		if started["yielded"] != true || started["running"] != true {
			t.Fatalf("build did not yield a running process: %v", started)
		}
		result := started
		deadline := time.Now().Add(5 * time.Second)
		for result["running"] == true && time.Now().Before(deadline) {
			result = call(turnID, tool.CommandSession, map[string]any{"action": "poll", "process_id": started["processID"],
				"offset": result["nextOffset"], "wait_ms": 1000})
		}
		if result["running"] != false || result["exitCode"] != float64(7) || result["stderr"] != "missing manifest\n" {
			t.Fatalf("lost the build exit code or failure log after yield: %v", result)
		}
	})
	t.Run("long log retains exit status and exact middle output", func(t *testing.T) {
		log := strings.Repeat("compiling dependency\n", 350) + "middle marker\n" + strings.Repeat("linking dependency\n", 350)
		if err := os.WriteFile(filepath.Join(root, "build.log"), []byte(log), 0600); err != nil {
			t.Fatal(err)
		}
		turnID := begin()
		defer post("/agent-mcp/end", credential, map[string]string{"turnID": turnID, "status": "failed"}, 200)
		result := call(turnID, tool.CommandRun, map[string]any{"command": "cat build.log; exit 7", "scope": "project"})
		if result["preview_only"] != true || result["exitCode"] != float64(7) {
			t.Fatalf("expected bounded log with exit status: %v", result)
		}
		page := call(turnID, tool.HistoryGetMessage, map[string]any{"result_ref": result["result_ref"], "field": "stdout", "unit": "lines", "query": "middle marker"})
		lines := page["lines"].([]any)
		if len(lines) != 1 || strings.TrimSuffix(lines[0].(map[string]any)["text"].(string), "\n") != "middle marker" {
			t.Fatalf("missing original log line: %v", page)
		}
	})
	t.Run("stop a yielded command from Pudding", func(t *testing.T) {
		turnID := begin()
		started := call(turnID, tool.CommandRun, map[string]any{"command": "sleep 30", "scope": "project", "yield_ms": 0})
		if started["yielded"] != true || started["running"] != true {
			t.Fatalf("test command did not yield: %v", started)
		}
		post("/sessions/"+sessionID+"/cancel", "", nil, 202)
		deadline := time.Now().Add(5 * time.Second)
		var status map[string]any
		for time.Now().Before(deadline) {
			status = post("/agent-mcp/status", credential, map[string]string{"turnID": turnID}, 200)
			if status["status"] != "running" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if status["status"] != "cancelled" || status["activeTurnID"] != "" {
			t.Fatalf("agent did not see the cancelled turn: %v", status)
		}
		processURL := fixture.server.URL + "/sessions/" + sessionID + "/processes/" + started["processID"].(string)
		process := decodeJSON[tool.BackgroundProcessLogSnapshot](t, req(t, http.MethodGet, processURL, nil)).Process
		if process.Running || process.Status != "cancelled" {
			t.Fatalf("process did not reach the cancelled state: %+v", process)
		}
	})
}

type mcpScreenshotBrowser struct {
	fakeBrowserService
	capture browser.ScreenshotResult
}

func (f *mcpScreenshotBrowser) Screenshot(ctx context.Context, sessionID, tabID string, _ browser.ScreenshotOptions) (browser.ScreenshotResult, error) {
	tab, err := f.GetTab(ctx, sessionID, tabID)
	result := f.capture
	result.Tab = tab
	return result, err
}

func TestExternalMCPBrowserTabMetadataStaysInHistory(t *testing.T) {
	managed := &fakeBrowserService{tabs: make(map[string]browser.TabSnapshot)}
	fixture := newDebugMCPTestServer(t, tool.WithBrowser(managed))
	ctx := context.Background()
	const id = "browser-icons"
	if err := fixture.store.CreateSession(ctx, &store.Session{ID: id, Provider: "mock", Model: "mock-model",
		ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession, LoadedPluginIDs: []string{"browser"}}); err != nil {
		t.Fatal(err)
	}
	tab := managed.create(id, "feed")
	tab.FaviconURL = "data:image/png;base64," + debugMCPTestPNG
	tab.TargetID = "webContents:17"
	managed.tabs[tab.ID] = tab
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+id+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Example Agent"}, 200)["credential"].(string)
	turnID := post("/agent-mcp/begin", credential, map[string]string{"task": "Read feed"}, 200)["turnID"].(string)
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{tool.BrowserOpen, map[string]any{"tabID": tab.ID, "url": "https://example.org/feed"}, "https://example.org/feed"},
		{tool.BrowserStatus, map[string]any{}, `"tab_count":1`},
		{tool.BrowserScroll, map[string]any{"tabID": tab.ID, "deltaY": 80}, `"y":80`},
	} {
		reply := post("/agent-mcp/call", credential, map[string]any{"turnID": turnID, "tool": tc.name, "arguments": tc.args}, 200)
		content := reply["content"].([]any)[0].(map[string]any)["text"].(string)
		if reply["isError"] == true || strings.Contains(content, "faviconURL") || strings.Contains(content, debugMCPTestPNG) ||
			strings.Contains(content, `"targetID"`) || strings.Contains(content, `"sessionID"`) || strings.Contains(content, `"createdAt"`) != (tc.name == tool.BrowserStatus) ||
			!strings.Contains(content, `"id":"feed"`) || !strings.Contains(content, tc.want) {
			t.Errorf("%s must keep the target and outcome without internal tab metadata", tc.name)
		}
	}
	post("/agent-mcp/end", credential, map[string]string{"turnID": turnID}, 200)
	turn, err := fixture.store.GetConversationTurn(ctx, id, turnID)
	if err != nil {
		t.Fatal(err)
	}
	var originals int
	for _, msg := range turn.Messages {
		for _, part := range msg.Parts {
			if part.Type == store.ContentPartToolResult && strings.Contains(part.Content, tab.FaviconURL) {
				if !strings.Contains(part.Content, tab.TargetID) || !strings.Contains(part.Content, `"sessionID":"browser-icons"`) || !strings.Contains(part.Content, `"createdAt"`) {
					t.Fatalf("%s: stored tab lost metadata", part.Name)
				}
				originals++
			}
		}
	}
	if originals != 3 {
		t.Fatalf("stored %d original tab snapshots with icons, want 3", originals)
	}
}

func TestExternalMCPBrowserScreenshotProvidesLocalFallback(t *testing.T) {
	const width, height = 1920, 1080
	var original bytes.Buffer
	if err := png.Encode(&original, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	managed := &mcpScreenshotBrowser{fakeBrowserService{tabs: make(map[string]browser.TabSnapshot)}, browser.ScreenshotResult{
		MIME: "image/png", DataBase64: base64.StdEncoding.EncodeToString(original.Bytes()), Width: width, Height: height,
		ViewportWidth: width, ViewportHeight: height,
	}}
	fixture := newDebugMCPTestServer(t, tool.WithBrowser(managed))
	ctx := context.Background()
	post := externalMCPPostForTest(t, fixture.server.URL)
	homeDir, err := filepath.EvalSymlinks(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(homeDir, "temp", "mcp-screenshots")
	var savedPath string

	for _, id := range []string{"screenshots", "blocked"} {
		if err := fixture.store.CreateSession(ctx, &store.Session{ID: id, Provider: "mock", Model: "mock-model",
			ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession, LoadedPluginIDs: []string{"browser"}}); err != nil {
			t.Fatal(err)
		}
		tab := managed.create(id, id+"-tab")
		tab.FaviconURL = "https://example.org/icon.png"
		managed.tabs[tab.ID] = tab
		invite := post("/sessions/"+id+"/mcp-agents", "", nil, 201)["invite"]
		credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Example Agent"}, 200)["credential"].(string)
		turn := post("/agent-mcp/begin", credential, map[string]string{"task": "Capture a browser screenshot"}, 200)["turnID"].(string)
		if id == "blocked" {
			managed.capture = browser.ScreenshotResult{MIME: "image/png", DataBase64: debugMCPTestPNG,
				Width: 1, Height: 1, ViewportWidth: 1, ViewportHeight: 1}
			if err := os.WriteFile(filepath.Join(folder, id), []byte("blocking file"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		call := post("/agent-mcp/call", credential, map[string]any{
			"turnID": turn, "tool": tool.BrowserScreenshot, "arguments": map[string]string{"tabID": tab.ID},
		}, 200)
		if call["isError"] == true {
			t.Fatalf("browser capture failed: %v", call)
		}
		blocks := call["content"].([]any)
		var metadata struct {
			AttachmentKey string `json:"attachmentKey"`
			Path          string `json:"localImagePath"`
			Folder        string `json:"localImageFolder"`
			ExportError   string `json:"localImageExportError"`
			ExportHint    string `json:"exportHint"`
			ModelWidth    int    `json:"modelWidth"`
			ModelHeight   int    `json:"modelHeight"`
		}
		text := blocks[0].(map[string]any)["text"].(string)
		if strings.Contains(text, "faviconURL") || !strings.Contains(text, tab.ID) {
			t.Fatal("screenshot metadata must keep the tab ID without its icon")
		}
		if err := json.Unmarshal([]byte(text), &metadata); err != nil {
			t.Fatal(err)
		}
		block := blocks[1].(map[string]any)
		if block["type"] != "image" || block["mimeType"] != "image/png" {
			t.Fatalf("unexpected screenshot block: %v / %v", block["type"], block["mimeType"])
		}
		pixels, err := png.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(block["data"].(string))))
		if err != nil || pixels.Width != metadata.ModelWidth || pixels.Height != metadata.ModelHeight || pixels.Width >= width {
			t.Fatalf("inline image %dx%d does not match the scaled click coordinate metadata %dx%d: %v", pixels.Width, pixels.Height, metadata.ModelWidth, metadata.ModelHeight, err)
		}
		if id == "blocked" {
			if block["data"] != debugMCPTestPNG {
				t.Fatal("small screenshot did not retain its original inline bytes")
			}
			if metadata.ExportError == "" || metadata.Path != "" || metadata.ExportHint != "" {
				t.Fatalf("expected the inline image with a visible export error, got %+v", metadata)
			}
		} else {
			savedPath = filepath.Join(folder, id, filepath.Base(metadata.AttachmentKey))
			if metadata.Path != savedPath || metadata.Folder != folder || metadata.ExportError != "" {
				t.Fatalf("unexpected fallback metadata: %+v", metadata)
			}
			for _, key := range []string{"localImagePath", "localImageFolder", "read_file", "view_file", "captureBounds"} {
				if !strings.Contains(metadata.ExportHint, key) {
					t.Fatalf("local image guidance lost %s: %s", key, metadata.ExportHint)
				}
			}
			data, err := os.ReadFile(savedPath)
			if err != nil || !bytes.Equal(data, original.Bytes()) {
				t.Fatalf("expected the original PNG on disk, err=%v", err)
			}
		}
		post("/agent-mcp/end", credential, map[string]string{"turnID": turn}, 200)
	}

	req, err := http.NewRequest(http.MethodDelete, fixture.server.URL+"/sessions/screenshots", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete session: %d", resp.StatusCode)
	}
	if _, err := os.Stat(savedPath); !os.IsNotExist(err) {
		t.Fatalf("deleted session's screenshot remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, "blocked")); err != nil {
		t.Fatalf("cleanup removed a different session's path: %v", err)
	}
}

func TestExternalMCPWithoutLocalModel(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	ctx := context.Background()
	if err := fixture.store.DeleteProviderProfile(ctx, "mock"); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	if out := post("/sessions", "", map[string]any{}, 400); out["error"] != "no_model" {
		t.Fatalf("ordinary conversation without a model: %v", out)
	}
	request := map[string]any{"externalAgent": true, "clientRequestID": "agent-first"}
	session := post("/sessions", "", request, 201)
	id := session["id"].(string)
	if session["provider"] != "" || session["model"] != "" || post("/sessions", "", request, 201)["id"] != id {
		t.Fatal("expected one empty conversation on create and retry")
	}
	if out := post("/sessions/"+id+"/submit", "", map[string]string{"clientMessageID": "local", "text": "Hello"}, 400); out["error"] != "no_model" {
		t.Fatalf("local submit without a model: %v", out)
	}
	invite := post("/sessions/"+id+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "External"}, 200)["credential"].(string)
	turnID := post("/agent-mcp/begin", credential, map[string]string{"task": "Check time"}, 200)["turnID"].(string)
	result := post("/agent-mcp/call", credential, map[string]any{"turnID": turnID, "tool": tool.TimeGetCurrent, "arguments": map[string]any{}}, 200)
	if result["isError"] == true || result["content"] == nil {
		t.Fatalf("external time tool: %v", result)
	}
	post("/agent-mcp/end", credential, map[string]string{"turnID": turnID, "summary": "Time checked"}, 200)
	turn, err := fixture.store.GetConversationTurn(ctx, id, turnID)
	if err != nil || turn.Status != store.TurnCompleted {
		t.Fatalf("persisted external turn: %+v, %v", turn, err)
	}
	provider, model := "mock", "local-model"
	updated, err := fixture.store.UpdateSession(ctx, id, store.SessionUpdate{Provider: &provider, Model: &model})
	if err != nil || updated.Model != model || updated.Provider != provider {
		t.Fatalf("select local model on same conversation: %+v, %v", updated, err)
	}
}

func TestExternalMCPProjectInstructionsDeferredUntilCodeTool(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	root := t.TempDir()
	const projectRule = "Always preserve existing error boundaries."
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(projectRule), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const sessionID = "deferred-rules"
	if err := fixture.store.CreateSession(ctx, &store.Session{
		ID: sessionID, Provider: "mock", Model: "mock-model",
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.engine.SetSessionDirectories(ctx, sessionID, []string{root}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+sessionID+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Code Agent"}, 200)["credential"].(string)

	began := post("/agent-mcp/begin", credential, map[string]string{"task": "Check time"}, 200)
	turnID := began["turnID"].(string)
	defer post("/agent-mcp/end", credential, map[string]any{"turnID": turnID}, 200)
	if _, exists := began["projectInstructions"]; exists {
		t.Fatalf("begin unexpectedly sent full projectInstructions: %v", began)
	}
	dirs, _ := began["projectDirectories"].([]any)
	wantDir, err := filepath.EvalSymlinks(root)
	if err != nil {
		wantDir = root
	}
	if len(dirs) != 1 || dirs[0] != wantDir {
		t.Fatalf("expected projectDirectories [%s], got %v", wantDir, began["projectDirectories"])
	}

	nonCodeLookup := post("/agent-mcp/tools", credential, map[string]string{"query": tool.TimeGetCurrent}, 200)
	if _, exists := nonCodeLookup["projectInstructions"]; exists {
		t.Fatalf("non-code tool lookup should omit projectInstructions: %v", nonCodeLookup)
	}
	nonCodeCall := post("/agent-mcp/call", credential, map[string]any{"turnID": turnID, "tool": tool.TimeGetCurrent, "arguments": map[string]any{}}, 200)
	if nonCodeCall["isError"] == true {
		t.Fatalf("time tool failed: %v", nonCodeCall)
	}
	if _, exists := nonCodeCall["projectInstructions"]; exists {
		t.Fatalf("non-code tool call should omit projectInstructions: %v", nonCodeCall)
	}

	codeLookup := post("/agent-mcp/tools", credential, map[string]string{"query": tool.FileSlice}, 200)
	if rules, _ := codeLookup["projectInstructions"].(string); !strings.Contains(rules, projectRule) {
		t.Fatalf("code tool lookup must deliver projectInstructions, got %v", codeLookup)
	}
	codeCall := post("/agent-mcp/call", credential, map[string]any{
		"turnID": turnID, "tool": tool.FileList, "arguments": map[string]string{"scope": "project", "path": "."},
	}, 200)
	if codeCall["isError"] == true {
		t.Fatalf("file list failed: %v", codeCall)
	}
	if rules, _ := codeCall["projectInstructions"].(string); !strings.Contains(rules, projectRule) {
		t.Fatalf("code tool call must deliver projectInstructions, got %v", codeCall)
	}

	extraRoot := t.TempDir()
	const extraRule = "Keep reports in the newly authorized directory."
	if err := os.WriteFile(filepath.Join(extraRoot, "AGENTS.md"), []byte(extraRule), 0600); err != nil {
		t.Fatal(err)
	}
	approved := approveExternalMCPTurnForTest(t, fixture, sessionID)
	cachedToolCall := post("/agent-mcp/call", credential, map[string]any{
		"turnID": turnID,
		"tool":   "request_capability",
		"arguments": map[string]any{
			"targetMode": "code", "reason": "Open another project folder", "projectDirs": []string{extraRoot},
		},
	}, 200)
	if cachedToolCall["isError"] == true {
		t.Fatalf("request with cached capability name failed: %v", cachedToolCall)
	}
	if err := <-approved; err != nil {
		t.Fatal(err)
	}
	if rules, _ := cachedToolCall["projectInstructions"].(string); !strings.Contains(rules, extraRule) {
		t.Fatalf("approved directory must deliver its project instructions, got %v", cachedToolCall)
	}
}

func TestExternalMCPTurnRecoveryConflictHints(t *testing.T) {
	fixture := newDebugMCPTestServer(t)
	ctx := context.Background()
	const sessionID = "recovery-hints"
	if err := fixture.store.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock-model", ActiveMode: store.ModeChat}); err != nil {
		t.Fatal(err)
	}
	post := externalMCPPostForTest(t, fixture.server.URL)
	invite := post("/sessions/"+sessionID+"/mcp-agents", "", nil, 201)["invite"]
	credential := post("/agent-mcp/connect", "", map[string]any{"invite": invite, "name": "Recovery Agent"}, 200)["credential"].(string)

	turnID := post("/agent-mcp/begin", credential, map[string]string{"task": "First pass"}, 200)["turnID"].(string)
	ownConflict := post("/agent-mcp/begin", credential, map[string]string{"task": "Forgot turnID"}, 409)
	if ownConflict["activeTurnID"] != turnID {
		t.Fatalf("expected own activeTurnID %q, got %+v", turnID, ownConflict)
	}
	ownErr, _ := ownConflict["error"].(string)
	if !strings.Contains(ownErr, turnID) || !strings.Contains(ownErr, "pudding_session_status") || !strings.Contains(ownErr, "pudding_turn_end") {
		t.Fatalf("unexpected own conflict hint: %q", ownErr)
	}

	post("/agent-mcp/end", credential, map[string]string{"turnID": turnID}, 200)
	endedCall := post("/agent-mcp/call", credential, map[string]string{"turnID": turnID, "tool": tool.TimeGetCurrent}, 409)
	endedErr, _ := endedCall["error"].(string)
	if !strings.Contains(endedErr, "pudding_session_status") || !strings.Contains(endedErr, "pudding_turn_begin") {
		t.Fatalf("unexpected inactive turn hint: %q", endedErr)
	}

	if _, err := fixture.store.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: sessionID, TurnID: "turn_other_running", UserMessageID: "msg_other",
		ClientMessageID: "other_client", UserText: "Other active turn",
	}); err != nil {
		t.Fatal(err)
	}
	otherConflict := post("/agent-mcp/begin", credential, map[string]string{"task": "Wait for other"}, 409)
	if _, leaked := otherConflict["activeTurnID"]; leaked {
		t.Fatalf("must not expose another turn's ID: %+v", otherConflict)
	}
	otherErr, _ := otherConflict["error"].(string)
	if strings.Contains(otherErr, "turn_other_running") || !strings.Contains(otherErr, "pudding_turn_begin") {
		t.Fatalf("unexpected foreign conflict hint: %q", otherErr)
	}
}
