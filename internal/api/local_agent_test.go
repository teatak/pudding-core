package api

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/skill"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalAgentRemoteBoundary(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "local", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.QueueInput(ctx, store.QueueInputInput{SessionID: "local", ClientMessageID: "queue", Text: "original", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ method, path, body string }{
		{"GET", "/desktop/local-agent-catalog", ""},
		{"GET", "/desktop/codex/account", ""},
		{"GET", "/desktop/codex/models", ""},
		{"POST", "/desktop/codex/account/login", "{}"},
		{"POST", "/desktop/codex/account/logout", "{}"},
		{"POST", "/sessions", `{"provider":"local_agent:antigravity","model":"flash"}`},
		{"PATCH", "/sessions/local", `{"provider":"local_agent:antigravity"}`},
		{"POST", "/sessions/local/submit", `{"clientMessageID":"remote","text":"hello"}`},
		{"POST", "/sessions/local/turns/old/retry", `{"clientMessageID":"retry"}`},
		{"PATCH", "/sessions/local/queued-inputs/queue", `{"text":"remote edit"}`},
	} {
		t.Run(test.path+test.method, func(t *testing.T) {
			request, err := http.NewRequest(test.method, srv.URL+test.path, bytes.NewBufferString(test.body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer "+testToken)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(engine.RequestSourceHeader, "remote")
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var body map[string]any
			_ = json.NewDecoder(response.Body).Decode(&body)
			if response.StatusCode != 403 || body["error"] != "local_agent_desktop_required" {
				t.Fatalf("%d: %+v", response.StatusCode, body)
			}
		})
	}
	_, queued, err := st.LookupSubmission(ctx, "local", "queue")
	if err != nil || queued.Text != "original" {
		t.Fatalf("remote modified local queue: %+v %v", queued, err)
	}
	// Existing history remains readable remotely.
	request, _ := http.NewRequest("GET", srv.URL+"/sessions/local", nil)
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set(engine.RequestSourceHeader, "remote")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
}

func TestLocalAgentHostMCP(t *testing.T) {
	// Use the same subprocess fixture as engine tests, selected through the actual
	// standalone-install discovery path; no developer login or real model needed.
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin", "agy")
	if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", bin, "../engine/testdata/acp").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	t.Setenv("HOME", home)
	ms := storetest.New(t)
	hub := event.NewHub()
	skills := skill.NewService(home)
	plugins := plugin.NewService(home, ms)
	builtins := tool.NewBuiltinRunner(tool.WithHomeDir(home), tool.WithSkills(skills), tool.WithPluginEndpoints(plugins))
	t.Cleanup(func() { _ = builtins.Close() })
	plugins.WithBuiltinToolAvailability(builtins.ToolAvailable)
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(home), engine.WithTools(builtins), engine.WithSkills(skills), engine.WithPlugins(plugins))
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(home).WithSkills(skills).WithPlugins(plugins).Handler(testToken, nil))
	defer srv.Close()
	defer func() { eng.Stop(); eng.Wait() }()
	eng.SetLocalHostEndpoint(srv.URL + "/local-agent-mcp")
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	if err := ms.CreateSession(ctx, &store.Session{ID: "host", Provider: acp.Provider, Model: "flash", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := eng.SetSessionDirectories(ctx, "host", []string{root}); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(home, "skills", "host-refresh")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeGuides := func(version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("HOST_RULE_"+version), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: host-refresh\ndescription: Test live host instructions.\n---\nHOST_SKILL_"+version), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeGuides("V1")
	submit, err := eng.Submit(ctx, engine.SubmitInput{SessionID: "host", ClientMessageID: "one", Text: "hold"})
	if err != nil {
		t.Fatal(err)
	}
	var state *store.LocalAgentState
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		state, err = ms.GetLocalAgentState(ctx, "host", "local_agent:antigravity", "")
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state == nil {
		t.Fatalf("accepted turn did not prepare an ACP session: %v", err)
	}
	// Inspect what the actual ACP subprocess receives before it calls any tool.
	// The second prompt must refresh selected guides without a discovery call.
	promptText := func(want int) string {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			log, err := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, line := range bytes.Split(log, []byte("\n")) {
				var msg struct {
					Method string
					Params struct{ Prompt []acp.Content }
				}
				if json.Unmarshal(line, &msg) != nil || msg.Method != "session/prompt" {
					continue
				}
				count++
				if count == want {
					var text strings.Builder
					for _, part := range msg.Params.Prompt {
						text.WriteString(part.Text)
					}
					return text.String()
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("ACP prompt %d not received", want)
		return ""
	}
	if text := promptText(1); !strings.Contains(text, "HOST_RULE_V1") || strings.Contains(text, "HOST_SKILL_V1") {
		t.Fatalf("prompt must supply current project rules without loading unselected Skills: %s", text)
	}
	log, err := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
	if err != nil {
		t.Fatal(err)
	}
	secret := ""
	for _, line := range bytes.Split(log, []byte("\n")) {
		var msg struct {
			Params struct {
				Servers []acp.MCPServer `json:"mcpServers"`
			}
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		for _, server := range msg.Params.Servers {
			for _, env := range server.Env {
				if env.Name == "PUDDING_MCP_HOST_TOKEN" {
					secret = env.Value
				}
			}
		}
	}
	if secret == "" {
		t.Fatal("no scoped MCP configured")
	}
	call := func(token, method string, params any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		request, _ := http.NewRequest("POST", srv.URL+"/local-agent-mcp", bytes.NewReader(raw))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(response.Body).Decode(&out)
		return response.StatusCode, out
	}
	if status, _ := call(testToken, "tools/list", map[string]any{}); status != 401 {
		t.Fatal("general daemon token opened scoped host")
	}
	if status, out := call(secret, "tools/list", map[string]any{}); status != 200 || len(out["result"].(map[string]any)["tools"].([]any)) != 2 {
		t.Fatal("host catalog")
	}
	// Wait for the user prompt to become active without sending a second prompt.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		turn, release, err := eng.AcquireLocalHost(secret)
		if err == nil {
			if turn.TurnID != submit.TurnID {
				t.Fatal("wrong turn")
			}
			release()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, params := range []any{
		// Calling a known schema never requires a preliminary catalog call.
		map[string]any{"name": "pudding_call", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}}},
		map[string]any{"name": "pudding_tools", "arguments": map[string]any{"query": "builtin_time_get_current"}},
	} {
		status, out := call(secret, "tools/call", params)
		result, ok := out["result"].(map[string]any)
		if status != 200 || !ok || result["isError"] == true {
			t.Fatalf("host call: %d %+v", status, out)
		}
	}
	// Assert the standard MCP text blocks that clients actually consume, not
	// extension fields. Selected skills and project rules must resolve from disk.
	hostText := func(name string, arguments any) string {
		t.Helper()
		status, out := call(secret, "tools/call", map[string]any{"name": name, "arguments": arguments})
		result, ok := out["result"].(map[string]any)
		if status != 200 || !ok || result["isError"] == true {
			t.Fatalf("host text: %d %+v", status, out)
		}
		var text strings.Builder
		for _, block := range result["content"].([]any) {
			if b := block.(map[string]any); b["type"] == "text" {
				text.WriteString(b["text"].(string))
			}
		}
		return text.String()
	}
	business := func(name string, args any) string {
		return hostText("pudding_call", map[string]any{"tool": name, "arguments": args})
	}
	// Agents naturally search for "file read" before knowing builtin_file_read.
	// All words must match, while an exact name still selects only that tool.
	for _, query := range []string{"file read", "BuIlTiN_fIlE_rEaD", "file no-such-operation"} {
		var catalog struct{ Matches []debugMCPTool }
		if err := json.Unmarshal([]byte(hostText("pudding_tools", map[string]string{"query": query})), &catalog); err != nil {
			t.Fatal(err)
		}
		if query == "file no-such-operation" {
			if len(catalog.Matches) != 0 {
				t.Fatalf("query must match every word: %+v", catalog.Matches)
			}
			continue
		}
		found := false
		for _, match := range catalog.Matches {
			found = found || (match.Name == tool.FileRead && len(match.InputSchema) > 0)
		}
		if !found || (query == "BuIlTiN_fIlE_rEaD" && len(catalog.Matches) != 1) {
			t.Fatalf("query %q did not return the required schema: %+v", query, catalog.Matches)
		}
	}
	if text := hostText("pudding_tools", map[string]any{}); !strings.Contains(text, "HOST_RULE_V1") || !strings.Contains(text, "host-refresh") {
		t.Fatalf("initial rules or skill catalog missing: %s", text)
	}
	batchText := hostText("pudding_tools", map[string]any{"queries": []string{tool.FileRead, tool.FileSlice, tool.FileRead}})
	var batchCatalog struct {
		Matches             []debugMCPTool `json:"matches"`
		ProjectInstructions *string        `json:"projectInstructions"`
	}
	if err := json.Unmarshal([]byte(batchText), &batchCatalog); err != nil {
		t.Fatal(err)
	}
	if len(batchCatalog.Matches) != 2 || batchCatalog.ProjectInstructions != nil || strings.Contains(batchText, "HOST_RULE_V1") {
		t.Fatalf("unexpected batch catalog or repeated rules: %s", batchText)
	}
	batchNames := map[string]bool{}
	for _, match := range batchCatalog.Matches {
		if len(match.InputSchema) == 0 {
			t.Fatalf("batch match missing inputSchema: %+v", match)
		}
		batchNames[match.Name] = true
	}
	if !batchNames[tool.FileRead] || !batchNames[tool.FileSlice] {
		t.Fatalf("batch queries missing expected tools: %+v", batchCatalog.Matches)
	}
	tooManyQueries := make([]string, 17)
	for i := range tooManyQueries {
		tooManyQueries[i] = tool.FileRead
	}
	if status, out := call(secret, "tools/call", map[string]any{"name": "pudding_tools", "arguments": map[string]any{"queries": tooManyQueries}}); status != 200 || out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("expected >16 queries rejected: %d %+v", status, out)
	} else if content, _ := json.Marshal(out["result"].(map[string]any)["content"]); !strings.Contains(string(content), "16") {
		t.Fatalf("expected max queries error detail: %s", content)
	}
	if text := business(tool.SkillRead, map[string]string{"skill_id": "host-refresh"}); strings.Count(text, "HOST_SKILL_V1") != 1 {
		t.Fatalf("skill body must be delivered once: %s", text)
	}
	writeGuides("V2")
	if text := business(tool.FileList, map[string]string{"scope": "project", "path": "."}); strings.Contains(text, "HOST_RULE_V1") || strings.Contains(text, "HOST_SKILL_V1") || !strings.Contains(text, "HOST_RULE_V2") || strings.Count(text, "HOST_SKILL_V2") != 1 {
		t.Fatalf("refreshed instructions missing or stale: %s", text)
	}
	for _, text := range []string{
		business(tool.FileList, map[string]string{"scope": "project", "path": "."}),
		hostText("pudding_tools", map[string]any{"query": tool.FileRead}),
	} {
		if strings.Contains(text, "HOST_RULE_V2") || strings.Contains(text, "projectInstructions") || strings.Contains(text, "HOST_SKILL_V2") {
			t.Fatalf("unchanged instructions repeated: %s", text)
		}
	}
	if text := hostText("pudding_tools", map[string]any{}); strings.Contains(text, "HOST_RULE_V1") || strings.Contains(text, "HOST_SKILL_V1") || !strings.Contains(text, "HOST_RULE_V2") || strings.Count(text, "HOST_SKILL_V2") != 1 {
		t.Fatalf("unfiltered catalog must keep returning latest rules: %s", text)
	}
	query := map[string]string{"query": tool.SkillValidate}
	if text := hostText("pudding_tools", query); strings.Contains(text, `"name":"builtin_skill_validate"`) {
		t.Fatalf("unloaded plugin tool visible: %s", text)
	}
	loadArgs := map[string]string{"plugin_id": plugin.BuiltinSkillAuthoringID}
	var loaded struct{ Content string }
	if err := json.Unmarshal([]byte(business(tool.PluginLoad, loadArgs)), &loaded); err != nil || loaded.Content == "" {
		t.Fatalf("first load missing plugin document: %v", err)
	}
	for _, text := range []string{business(tool.PluginLoad, loadArgs), hostText("pudding_tools", query)} {
		if strings.Contains(text, `"content":`) {
			t.Fatalf("unchanged plugin document repeated: %s", text)
		}
	}
	for range 2 {
		var catalog struct {
			Instructions map[string]struct{ Content string }
		}
		if err := json.Unmarshal([]byte(hostText("pudding_tools", map[string]any{})), &catalog); err != nil {
			t.Fatal(err)
		}
		if catalog.Instructions[tool.PluginSkillReference+":"+plugin.BuiltinSkillAuthoringID].Content != loaded.Content {
			t.Fatal("unfiltered catalog did not restore the complete loaded plugin document")
		}
	}
	if text := hostText("pudding_tools", query); !strings.Contains(text, `"name":"builtin_skill_validate"`) || !strings.Contains(text, "inputSchema") {
		t.Fatalf("loaded plugin tool unavailable: %s", text)
	}
	// Verify strict schema separation and rejection of mixed/unknown fields.
	for i, invalid := range []any{
		map[string]any{"name": "pudding_tools", "arguments": map[string]any{"tool": "builtin_time_get_current"}},
		map[string]any{"name": "pudding_call", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}, "query": "extra"}},
	} {
		status, out := call(secret, "tools/call", invalid)
		result, ok := out["result"].(map[string]any)
		if status != 200 || !ok || result["isError"] != true {
			t.Fatalf("expected mixed fields rejected: %d %+v", status, out)
		}
		content, _ := json.Marshal(result["content"])
		field := []string{"tool", "query"}[i]
		if !strings.Contains(string(content), "unknown field") || !strings.Contains(string(content), field) || !strings.Contains(string(content), "Example:") {
			t.Fatalf("field error and corrected example missing: %s", content)
		}
	}
	if err := eng.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	_, out := call(secret, "tools/call", map[string]any{"name": "pudding_call", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}}})
	if out["result"].(map[string]any)["isError"] != true {
		t.Fatal("idle host executed a call")
	}
	writeGuides("V3")
	if _, err := eng.Submit(ctx, engine.SubmitInput{SessionID: "host", ClientMessageID: "next", Text: "hold"}); err != nil {
		t.Fatal(err)
	}
	if text := promptText(2); !strings.Contains(text, "HOST_RULE_V3") || strings.Count(text, "HOST_SKILL_V3") != 1 || strings.Contains(text, "HOST_RULE_V2") || strings.Contains(text, "HOST_SKILL_V2") || !strings.Contains(text, plugin.BuiltinSkillAuthoringID) || strings.Contains(text, tool.PluginSkillReference+":"+plugin.BuiltinSkillAuthoringID) {
		t.Fatalf("next prompt must refresh rules, selected Skills and loaded plugins: %s", text)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, release, err := eng.AcquireLocalHost(secret); err == nil {
			release()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if text := hostText("pudding_tools", map[string]any{}); !strings.Contains(text, "HOST_RULE_V3") || !strings.Contains(text, "HOST_SKILL_V3") || strings.Contains(text, "HOST_SKILL_V2") {
		t.Fatalf("next turn did not refresh selected instructions: %s", text)
	}
	if err := eng.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
}
