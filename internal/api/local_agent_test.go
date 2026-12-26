package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
	"github.com/teatak/pudding-core/internal/engine"
	fixturehost "github.com/teatak/pudding-core/internal/engine/testdata/host"
	"github.com/teatak/pudding-core/internal/event"
	puddinghome "github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/skill"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
	"github.com/teatak/pudding-core/internal/turnfiles"
)

func TestLocalAgentRemoteBoundary(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "local", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	assistant, err := st.OpenAssistant(ctx, "Puddy", "mock", "mock", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ method, path, body string }{
		{"GET", "/remote/models/acp?provider=local_agent:codex", ""},
		{"GET", "/remote/quota/acp?provider=local_agent:antigravity", ""},
		{"GET", "/desktop/local-agent-catalog", ""},
		{"GET", "/desktop/agents", ""},
		{"POST", "/desktop/agents", "{}"},
		{"POST", "/desktop/agent-test", "{}"},
		{"PATCH", "/desktop/agents/local_agent:antigravity", "{}"},
		{"DELETE", "/desktop/agents/local_agent:antigravity", ""},
		{"GET", "/desktop/acp-catalog?provider=local_agent:qoder", ""},
		{"GET", "/desktop/acp-quota?provider=local_agent:qoder", ""},
		{"GET", "/desktop/local-agent-quota?refresh=1", ""},
		{"GET", "/desktop/codex/account", ""},
		{"GET", "/desktop/codex/models", ""},
		{"POST", "/desktop/codex/account/login", "{}"},
		{"POST", "/desktop/codex/account/logout", "{}"},
		{"PATCH", "/sessions/" + assistant.Assistant.SessionID, `{"provider":"local_agent:antigravity","model":"flash"}`},
		{"PATCH", "/sessions/" + assistant.Assistant.SessionID, `{"executionModel":{"provider":"local_agent:codex","model":"worker"}}`},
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
	if session, err := st.GetSession(ctx, assistant.Assistant.SessionID); err != nil || session.Provider != "mock" || session.ExecutionModel != nil {
		t.Fatalf("remote model selection changed the assistant: %v, %v", session, err)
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

// Exercise the native API tool loop against the same project and assertions as
// the hosted transports. Decide from the actual request, never from its peer.
type orchestrationClient struct{}

func (orchestrationClient) Name() string { return "fixture" }
func (orchestrationClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	call := func(name, id, args string) []provider.Chunk {
		return []provider.Chunk{{Tool: &provider.ToolCallChunk{CallID: id, Name: name, ArgsDelta: args}}, {Done: true, Finish: provider.FinishToolCalls}}
	}
	var last provider.Part
	var input strings.Builder
	for _, message := range req.Messages {
		input.WriteString(message.Text)
		for _, p := range message.Parts {
			if p.Type == provider.PartToolResult {
				last = p
			}
		}
	}
	var chunks []provider.Chunk
	lead := !tool.HasDefinition(req.Tools, "builtin_submit_review")
	canHandoff := tool.HasDefinition(req.Tools, "builtin_handoff_execution")
	if !lead && canHandoff || lead && last.CallID == "" && !canHandoff {
		return nil, fmt.Errorf("handoff tools must be scoped to their roles")
	}
	gap := fixturehost.GapReceipt(input.String())
	direct := lead && strings.Contains(input.String(), "handoff fixture direct")
	if !lead && gap != "" {
		chunks = call("builtin_submit_review", "review", gap)
	} else if lead && gap != "" && last.CallID != "" {
		if !tool.HasDefinition(req.Tools, tool.FilePatch) || canHandoff != (last.CallID == "handoff") {
			return nil, fmt.Errorf("incorrect planner permissions after %q", last.CallID)
		}
		switch {
		case strings.Contains(last.Content, "request revision"):
			plan, _ := json.Marshal(map[string]string{"plan": fixturehost.ReworkPlan})
			chunks = call("builtin_handoff_execution", "revision", string(plan))
		case strings.Contains(last.Content, "fixture gap"):
			chunks = call(tool.FilePatch, "repair", `{"scope":"project","path":"notes.txt","old_text":"original","new_text":"verified"}`)
		case last.Name == tool.FilePatch && last.Ok:
			chunks = call(tool.FileSlice, "verify", `{"scope":"project","path":"notes.txt"}`)
		case last.Name == tool.FileSlice && last.Ok && strings.Contains(last.Content, "verified"):
			chunks = []provider.Chunk{{Delta: "planner verified repair"}}
		default:
			return nil, fmt.Errorf("unexpected planner repair result %q", last.Content)
		}
	} else if lead && !direct {
		denied := strings.Contains(last.Content, "declined approval")
		if tool.HasDefinition(req.Tools, tool.FilePatch) == denied || canHandoff == denied {
			return nil, fmt.Errorf("unexpected edit permission after %q", last.CallID)
		}
		if last.CallID == "" {
			plan, _ := json.Marshal(map[string]string{"plan": fixturehost.Plan})
			chunks = call("builtin_handoff_execution", "handoff", string(plan))
		} else if last.CallID == "handoff" && !last.Ok && strings.Contains(last.Content, `"status":"blocked"`) {
			if strings.Contains(input.String(), "Only inspect now") {
				plan, _ := json.Marshal(map[string]string{"plan": fixturehost.InspectPlan})
				chunks = call("builtin_handoff_execution", "revision", string(plan))
			} else {
				chunks = []provider.Chunk{{Delta: "reviewed blocker"}}
			}
		} else if (last.CallID == "handoff" || last.CallID == "revision") && last.Ok && strings.Contains(last.Content, "fixture verified") {
			chunks = []provider.Chunk{{Delta: "reviewed verified result"}}
		} else {
			return nil, fmt.Errorf("unexpected planner result %q", last.Content)
		}
	} else {
		if !direct && (strings.Contains(input.String(), "private lead history") || !strings.Contains(input.String(), "handoff fixture") || !strings.Contains(input.String(), fixturehost.Plan) || !tool.HasDefinition(req.Tools, tool.FilePatch)) {
			return nil, fmt.Errorf("incorrect API executor context")
		}
		switch last.Name {
		case "":
			// Independent providers can both call their first operation "handoff".
			chunks = call(tool.FilePatch, "handoff", `{"scope":"project","path":"notes.txt","old_text":"original","new_text":"verified"}`)
		case tool.FilePatch:
			if last.CallID != "handoff" {
				return nil, fmt.Errorf("provider lost its native patch id: %s", last.CallID)
			}
			if direct && !last.Ok && strings.Contains(input.String(), "handoff fixture direct-deny") {
				plan, _ := json.Marshal(map[string]string{"plan": fixturehost.Plan})
				chunks = call("builtin_handoff_execution", "denied-plan", string(plan))
				break
			}
			if !last.Ok {
				return nil, fmt.Errorf("patch failed %s", last.Content)
			}
			chunks = call(tool.FileSlice, "verify", `{"scope":"project","path":"notes.txt"}`)
		case tool.FileSlice:
			if !last.Ok || !strings.Contains(last.Content, "verified") {
				return nil, fmt.Errorf("readback failed")
			}
			if direct {
				chunks = []provider.Chunk{{Delta: "direct verified result"}}
			} else {
				_, tail, ok := strings.Cut(last.Content, "[verification ID: ")
				id, _, closed := strings.Cut(tail, "]")
				if last.CallID != "verify" || !ok || !closed {
					return nil, fmt.Errorf("readback lost its native or verification id")
				}
				chunks = call("builtin_submit_review", "review", fmt.Sprintf(`{"status":"completed","summary":"fixture verified","verification":[%q],"remaining":[]}`, id))
			}
		case "builtin_handoff_execution":
			if !direct || last.Ok || !strings.Contains(last.Content, "declined approval") {
				return nil, fmt.Errorf("denial bypassed via handoff: %s", last.Content)
			}
			chunks = []provider.Chunk{{Delta: "direct blocked"}}
		default:
			return nil, fmt.Errorf("unexpected executor tool %q", last.Name)
		}
	}
	return mock.New(mock.WithChunks(chunks), mock.WithDelay(0)).Stream(ctx, req)
}

func TestInteractiveLocalAgentsFromDesktopAndRemote(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	// Isolate the parent CLI profile before any launcher can read its paths.
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CODEX_SQLITE_HOME", filepath.Join(home, ".codex"))
	for _, cli := range []struct{ name, fixture string }{{"agy", "acp"}, {"codex", "codex"}, {"qodercli", "acp"}, {"qoderclicn", "acp"}, {"fixture-acp", "acp"}} {
		name := cli.name
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if output, err := exec.Command("go", "build", "-o", filepath.Join(bin, name), "../engine/testdata/"+cli.fixture).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v %s", cli.name, err, output)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("LOCALAPPDATA", home)

	const accountID, accessToken = "desktop-registration", "fixture-active-account"
	cipher := credentialtest.Cipher{}
	creds := credentialstore.NewScoped(home, "codex", cipher)
	authorized := func(id, email, token string) map[string]any {
		t.Helper()
		credential, err := json.Marshal(map[string]any{"access_token": token, "deadline": time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		ref, err := creds.Write(id, credential)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"id": id, "email": email, "ref": ref, "planEnabled": true}
	}
	accountState, err := json.Marshal(map[string]any{"active": accountID, "accounts": []any{
		authorized(accountID, "desktop@example.test", accessToken),
		authorized("work-registration", "work@example.test", "fixture-work-account"),
		authorized("rejected-registration", "rejected@example.test", "fixture-rejected-grant"),
		map[string]any{"id": "signed-out", "email": "private@example.test"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	accountFile := filepath.Join(home, "config", "codex-accounts.json")
	if err := os.WriteFile(accountFile, accountState, 0600); err != nil {
		t.Fatal(err)
	}

	upstream := http.DefaultTransport
	http.DefaultTransport = googleOAuthRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.openai.com" {
			return upstream.RoundTrip(r)
		}
		model := "fixture-model"
		switch r.Header.Get("Authorization") {
		case "Bearer " + accessToken:
		case "Bearer fixture-work-account":
			model = "work-model"
		case "Bearer fixture-rejected-grant":
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"invalid_token"}`))}, nil
		default:
			return nil, fmt.Errorf("unexpected Codex catalog request")
		}
		if r.URL.Path != "/v1/models" {
			return nil, fmt.Errorf("unexpected Codex catalog path")
		}
		extra := ""
		if model == "work-model" {
			extra = `,{"slug":"fixture-model","visibility":"list","supported_reasoning_levels":[{"effort":"low"}]}`
		} else if model == "fixture-model" {
			extra = `,{"slug":"fixture-planner","visibility":"list","supported_reasoning_levels":[{"effort":"high"}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			fmt.Sprintf(`{"models":[{"slug":%q,"display_name":"Fixture Codex","visibility":"list","default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]}%s]}`, model, extra),
		))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = upstream })

	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	codex := codexaccount.New(home, cipher)
	plugins := plugin.NewService(home, ms)
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(home), engine.WithCodexAccounts(codex), engine.WithPlugins(plugins))
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithCodexAccounts(codex).WithPlugins(plugins).Handler(testToken, nil))
	defer srv.Close()
	defer func() { eng.Stop(); eng.Wait() }()
	requestFrom := func(t *testing.T, source, method, path string, body any, expected int, dst any) string {
		t.Helper()
		input, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		if source == "remote" {
			req.Header.Set(engine.RequestSourceHeader, source)
		}
		response, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != expected {
			t.Fatalf("%s %s: %d %s %v", method, path, response.StatusCode, data, err)
		}
		if dst != nil && json.Unmarshal(data, dst) != nil {
			t.Fatalf("%s %s: invalid response: %s", method, path, data)
		}
		return string(data)
	}
	var initial struct {
		Agents []config.AgentProfile `json:"agents"`
	}
	requestFrom(t, "desktop", "GET", "/desktop/agents", nil, 200, &initial)
	if len(initial.Agents) != 0 {
		t.Fatal("fresh install must not discover agents from PATH")
	}
	requestFrom(t, "desktop", "GET", "/desktop/acp-catalog?provider=local_agent:qoder", nil, 400, nil)
	agy := config.AgentProfile{DisplayName: "Antigravity", Command: "agy", Args: []string{"acp"}, Enabled: true}
	requestFrom(t, "desktop", "POST", "/desktop/agents", agy, 200, nil)
	t.Run("Antigravity discovery preserves the legacy catalog", func(t *testing.T) {
		var legacy, catalog, probe acp.Catalog
		requestFrom(t, "desktop", "GET", "/desktop/local-agent-catalog", nil, 200, &legacy)
		// Even a requested model must not trigger a model switch or another probe.
		requestFrom(t, "desktop", "GET", "/desktop/acp-catalog?provider=local_agent%3Aantigravity&model=pro", nil, 200, &catalog)
		requestFrom(t, "desktop", "POST", "/desktop/agent-test", agy, 200, &probe)
		if catalog.Status != "ready" || catalog.CurrentModelID != "" || len(catalog.Models) != 2 ||
			catalog.Models[0].DefaultReasoning != "high" || len(catalog.Models[1].ReasoningOptions) != 3 ||
			!reflect.DeepEqual(catalog, legacy) || !reflect.DeepEqual(catalog, probe) {
			t.Fatalf("legacy: %+v, ACP: %+v, connection test: %+v", legacy, catalog, probe)
		}
	})
	t.Run("paired manual schedule uses the linked Codex account", func(t *testing.T) {
		var session store.Session
		requestFrom(t, "remote", "POST", "/sessions", map[string]string{"provider": codexaccount.Provider, "model": "work-model", "codexAccountID": "work-registration"}, 201, &session)
		var task store.ScheduledTask
		requestFrom(t, "remote", "POST", "/scheduled-tasks", map[string]any{
			"sessionID": session.ID, "name": "check", "prompt": "account probe", "requestID": "codex-schedule",
			"schedule": map[string]string{"kind": "once", "timezone": "UTC"}, "delaySeconds": 60,
		}, 201, &task)
		var first, retry engine.ScheduledRunView
		path := "/scheduled-tasks/" + task.ID + "/runs"
		body := map[string]string{"requestID": "manual"}
		requestFrom(t, "remote", "POST", path, body, 202, &first)
		eng.Wait()
		requestFrom(t, "remote", "POST", path, body, 202, &retry)
		if retry.ID != first.ID || retry.Status != "completed" || retry.Source != "manual" {
			t.Fatalf("paired manual run: %+v %s", retry, retry.Reason)
		}
		turn, _, err := ms.LookupSubmission(ctx, session.ID, first.ClientMessageID)
		if err != nil || turn == nil {
			t.Fatalf("missing remote submission: %v", err)
		}
		var cfg provider.ModelConfig
		if err := json.Unmarshal(turn.ModelConfig, &cfg); err != nil || cfg.LocalAgent == nil || cfg.LocalAgent.Source != "remote-conversation" || cfg.LocalAgent.AccountID != "work-registration" {
			t.Fatalf("paired origin or account changed: %+v %v", cfg.LocalAgent, err)
		}
	})
	t.Run("paired Qoder access follows the enabled desktop profile", func(t *testing.T) {
		var saved config.AgentProfile
		qoder := config.AgentProfile{DisplayName: "Qoder", Command: "qodercli", Args: []string{"--acp"}, Enabled: true}
		var probe acp.Catalog
		requestFrom(t, "desktop", "POST", "/desktop/agent-test", qoder, 200, &probe)
		if probe.Status != "ready" || probe.SessionRestore != "resume" || probe.CurrentModelID != "flash" || !probe.EmbeddedContext {
			t.Fatalf("connection test: %+v", probe)
		}
		requestFrom(t, "desktop", "GET", "/desktop/acp-catalog?provider=local_agent:qoder", nil, 400, nil)
		requestFrom(t, "desktop", "POST", "/desktop/agents", qoder, 200, &saved)
		if saved.ID != acp.QoderProvider {
			t.Fatalf("lost profile identity: %+v", saved)
		}
		requestFrom(t, "desktop", "POST", "/desktop/agents", qoder, 409, nil)
		saved.Enabled = false
		requestFrom(t, "desktop", "PATCH", "/desktop/agents/"+saved.ID, saved, 200, nil)
		requestFrom(t, "desktop", "GET", "/desktop/acp-catalog?provider=local_agent:qoder", nil, 400, nil)
		requestFrom(t, "desktop", "GET", "/desktop/acp-quota?provider=local_agent:qoder", nil, 400, nil)
		saved.Enabled = true
		saved.DisplayName = "Qoder Work"
		requestFrom(t, "desktop", "PATCH", "/desktop/agents/"+saved.ID, saved, 200, nil)
		var catalog acp.Catalog
		requestFrom(t, "desktop", http.MethodGet, "/desktop/acp-catalog?provider=local_agent%3Aqoder", nil, http.StatusOK, &catalog)
		if catalog.Status != "ready" || catalog.SessionRestore != probe.SessionRestore || catalog.CurrentModelID != probe.CurrentModelID || len(catalog.Models) != 2 || catalog.Models[0].ID != "flash" {
			t.Fatalf("Qoder catalog: %+v", catalog)
		}
		if m := catalog.Models[0].CostMultiplier; m == nil || *m != 0.18 || catalog.Models[1].CostMultiplier != nil {
			t.Fatalf("Qoder model multipliers: %+v", catalog.Models)
		}
		var selected acp.Catalog
		requestFrom(t, "desktop", http.MethodGet, "/desktop/acp-catalog?provider=local_agent%3Aqoder&model=pro", nil, http.StatusOK, &selected)
		if selected.CurrentModelID != "pro" || len(selected.Models) != 2 || len(selected.Models[0].ReasoningOptions) != 0 ||
			selected.Models[1].DefaultReasoning != "high" || len(selected.Models[1].ReasoningOptions) != 2 || selected.Models[1].ReasoningOptions[1].Value != "none" {
			t.Fatalf("model-specific ACP catalog: %+v", selected)
		}
		var quota acp.CreditQuota
		requestFrom(t, "desktop", "GET", "/desktop/acp-quota?provider=local_agent:qoder", nil, 200, &quota)
		if len(quota.Credits) != 1 || quota.Credits[0].Kind != "plan" || quota.Credits[0].Remaining != 0 ||
			quota.Credits[0].Total == nil || *quota.Credits[0].Total != 100 || quota.ExpiresAt == nil || quota.ExpiresAt.UnixMilli() != 1800000000000 {
			t.Fatalf("Qoder quota: %+v", quota)
		}
		choice := map[string]string{"provider": acp.QoderProvider, "model": catalog.Models[0].ID}
		var session store.Session
		requestFrom(t, "remote", http.MethodPost, "/sessions", choice, http.StatusCreated, &session)
		schedule := map[string]any{"name": "check", "prompt": "status", "schedule": map[string]string{"kind": "once", "timezone": "UTC"}, "delaySeconds": 60, "requestID": "new", "sessionID": session.ID}
		var task store.ScheduledTask
		requestFrom(t, "remote", "POST", "/scheduled-tasks", schedule, http.StatusCreated, &task)
		var remoteCatalog acp.Catalog
		var remoteQuota acp.CreditQuota
		requestFrom(t, "remote", "GET", "/remote/models/acp?provider=local_agent%3Aqoder&model=pro", nil, 200, &remoteCatalog)
		requestFrom(t, "remote", "GET", "/remote/quota/acp?provider=local_agent%3Aqoder", nil, 200, &remoteQuota)
		if !reflect.DeepEqual(selected, remoteCatalog) || !reflect.DeepEqual(quota, remoteQuota) {
			t.Fatalf("remote selection or quota differs: %+v %+v", remoteCatalog, remoteQuota)
		}
		requestFrom(t, "remote", "GET", "/desktop/acp-catalog?provider=local_agent:qoder", nil, 403, nil)
		requestFrom(t, "remote", "GET", "/desktop/acp-quota?provider=local_agent:qoder", nil, 403, nil)
		requestFrom(t, "remote", "GET", "/desktop/agents", nil, 403, nil)
		requestFrom(t, "remote", "POST", "/sessions", map[string]string{"provider": "local_agent:unknown", "model": "test"}, 400, nil)
		requestFrom(t, "remote", "PATCH", "/scheduled-tasks/"+task.ID, map[string]any{"revision": task.Revision, "prompt": "change"}, 200, nil)
		requestFrom(t, "remote", "PATCH", "/sessions/"+session.ID, choice, 200, nil)
		var run engine.ScheduledRunView
		requestFrom(t, "remote", "POST", "/scheduled-tasks/"+task.ID+"/runs", map[string]string{"requestID": "manual"}, 202, &run)
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := eng.WaitSession(wait, session.ID); err != nil {
			t.Fatal(err)
		}
		var completed struct{ Runs []engine.ScheduledRunView }
		requestFrom(t, "remote", "GET", "/scheduled-tasks/"+task.ID+"/runs", nil, 200, &completed)
		if len(completed.Runs) != 1 || completed.Runs[0].ID != run.ID || completed.Runs[0].Status != "completed" {
			t.Fatalf("remote run failed: %+v", completed)
		}
		saved.Enabled = false
		requestFrom(t, "desktop", "PATCH", "/desktop/agents/"+saved.ID, saved, 200, nil)
		requestFrom(t, "remote", "POST", "/sessions", choice, 400, nil)
		requestFrom(t, "remote", "GET", "/remote/models/acp?provider=local_agent:qoder", nil, 503, nil)
		requestFrom(t, "remote", "GET", "/remote/quota/acp?provider=local_agent:qoder", nil, 400, nil)
		requestFrom(t, "remote", "PATCH", "/sessions/"+session.ID, choice, 400, nil)
		if raw := requestFrom(t, "remote", "GET", "/remote/models", nil, 200, nil); strings.Contains(raw, saved.ID) {
			t.Fatal("disabled agent still appears in remote models")
		}
		// A delayed run must not turn a disabled profile into a local launch.
		schedule["requestID"] = "disabled"
		requestFrom(t, "remote", "POST", "/scheduled-tasks", schedule, 403, nil)
		delete(schedule, "sessionID")
		schedule["newSession"] = choice
		requestFrom(t, "remote", "POST", "/scheduled-tasks", schedule, 403, nil)
		requestFrom(t, "remote", "PATCH", "/scheduled-tasks/"+task.ID, map[string]any{"revision": task.Revision + 1, "prompt": "blocked"}, 403, nil)
		requestFrom(t, "remote", "POST", "/scheduled-tasks/"+task.ID+"/runs", map[string]string{"requestID": "disabled"}, 403, nil)
		requestFrom(t, "remote", "POST", "/sessions/"+session.ID+"/submit", map[string]string{"clientMessageID": "disabled", "text": "blocked"}, 400, nil)
		requestFrom(t, "remote", "GET", "/sessions/"+session.ID, nil, 200, nil)
		saved.Enabled = true
		requestFrom(t, "desktop", "PATCH", "/desktop/agents/"+saved.ID, saved, 200, nil)
		requestFrom(t, "remote", "GET", "/remote/models/acp?provider=local_agent:qoder", nil, 200, nil)
		requestFrom(t, "desktop", "DELETE", "/desktop/agents/"+saved.ID, nil, 204, nil)
		requestFrom(t, "desktop", "GET", "/desktop/acp-catalog?provider=local_agent:qoder", nil, 400, nil)
		if _, err := ms.GetSession(ctx, session.ID); err != nil {
			t.Fatalf("deleting the configuration deleted history: %v", err)
		}
	})
	testACP := config.AgentProfile{DisplayName: "Custom ACP", Command: "fixture-acp", Args: []string{"acp"}, Enabled: true}
	t.Run("independent commit drafts use only the selected model and staged changes", func(t *testing.T) {
		custom, err := ms.SaveAgent("", testACP)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ms.SaveAgent("", config.AgentProfile{DisplayName: "Qoder CN", Command: "qoderclicn", Args: []string{"--acp"}, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			for _, id := range []string{custom.ID, acp.QoderCNProvider} {
				if err := ms.DeleteAgent(id); err != nil {
					t.Error(err)
				}
			}
		})
		root := t.TempDir()
		runProjectGit(t, root, "init", "--quiet")
		for _, file := range []string{"included.txt", "unrelated.txt"} {
			if err := os.WriteFile(filepath.Join(root, file), []byte(file), 0600); err != nil {
				t.Fatal(err)
			}
		}
		runProjectGit(t, root, "add", "included.txt")
		createProjectSession(t, ms, "draft-project", "draft-session", root)
		path := "/sessions/draft-session/project/"
		var tree struct{ Roots []projectRootView }
		requestFrom(t, "desktop", "GET", path+"tree", nil, 200, &tree)
		body := map[string]string{"rootID": tree.Roots[0].ID, "language": "en"}
		path += "git/commit/draft"
		requestFrom(t, "desktop", "POST", path, body, 400, nil)
		for _, test := range []struct{ provider, model, prefix string }{{codexaccount.Provider, "fixture-model", "fixture reply low "}, {acp.Provider, "pro", "pro/low: "}, {custom.ID, "pro", "pro/high: "}, {acp.QoderCNProvider, "pro", "pro/high: "}} {
			body["provider"], body["model"] = test.provider, test.model
			requestFrom(t, "remote", "POST", path, body, 403, nil)
			var result projectGitGenerateCommitMessageResp
			requestFrom(t, "desktop", "POST", path, body, 200, &result)
			if !strings.HasPrefix(result.Message, test.prefix) || !strings.Contains(result.Message, "included.txt") || strings.Contains(result.Message, "unrelated.txt") {
				t.Fatalf("wrong draft from %s: %q", test.provider, result.Message)
			}
			body["model"] = "removed"
			var failure map[string]string
			requestFrom(t, "desktop", "POST", path, body, 400, &failure)
			if failure["error"] != "no_model" {
				t.Fatalf("removed model: %v", failure)
			}
		}
		body["provider"], body["model"], body["codexAccountID"] = codexaccount.Provider, "work-model", "work-registration"
		var draft projectGitGenerateCommitMessageResp
		requestFrom(t, "desktop", "POST", path, body, 200, &draft)
		if !strings.Contains(draft.Message, "included.txt") {
			t.Fatal("no draft from second login")
		}
		body["codexAccountID"] = accountID
		requestFrom(t, "desktop", "POST", path, body, 400, nil)
		sess, err := ms.GetSession(ctx, "draft-session")
		if err != nil || sess.Model != "mock" || sess.Provider != "mock" {
			t.Fatalf("draft changed session model: %+v %v", sess, err)
		}
	})
	t.Run("Codex sessions retain independent accounts and threads", func(t *testing.T) {
		create := func(id string) store.Session {
			var sess store.Session
			requestFrom(t, "desktop", "POST", "/sessions", map[string]string{"provider": codexaccount.Provider, "model": "fixture-model", "codexAccountID": id}, 201, &sess)
			return sess
		}
		a, b := create(""), create("work-registration")
		if a.CodexAccountID != accountID || b.CodexAccountID != "work-registration" {
			t.Fatalf("accounts: %s, %s", a.CodexAccountID, b.CodexAccountID)
		}
		probe := func(sid, message string, work, resumed bool) {
			t.Helper()
			var res engine.SubmitResult
			requestFrom(t, "desktop", "POST", "/sessions/"+sid+"/submit", map[string]string{"clientMessageID": message, "text": "account probe"}, 202, &res)
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := eng.WaitSession(wait, sid); err != nil {
				t.Fatal(err)
			}
			turn, err := ms.GetConversationTurn(ctx, sid, res.TurnID)
			want := fmt.Sprintf("work=%t continued=%t", work, resumed)
			if err != nil || turn.Status != store.TurnCompleted || !slices.ContainsFunc(turn.Messages, func(m *store.Message) bool { return m.Role == store.RoleAssistant && m.Text == want }) {
				t.Fatalf("missing %q for %s, err=%v", want, message, err)
			}
		}
		probe(a.ID, "a1", false, false)
		change := func(id string, status int) {
			requestFrom(t, "desktop", "PATCH", "/sessions/"+a.ID, map[string]string{"provider": codexaccount.Provider, "model": "fixture-model", "codexAccountID": id}, status, nil)
		}
		// Hold one turn at a real approval while switching its next request
		// and running an independent conversation on the other account.
		var active engine.SubmitResult
		path := "/sessions/" + a.ID
		requestFrom(t, "desktop", "POST", path+"/submit", map[string]string{"clientMessageID": "in-flight", "text": "permission-test"}, 202, &active)
		defer eng.Cancel(a.ID)
		deadline := time.Now().Add(5 * time.Second)
		for len(eng.PendingApprovals(a.ID)) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		pending := eng.PendingApprovals(a.ID)
		if len(pending) != 1 || pending[0].TurnID != active.TurnID {
			t.Fatal("expected approval for first account")
		}
		change("work-registration", 200)
		probe(b.ID, "b1", true, false)
		requestFrom(t, "desktop", "POST", path+"/approvals/"+pending[0].ID+"/approve", map[string]string{"optionID": "accept"}, 202, nil)
		eng.Wait()
		turn, _, err := ms.LookupSubmission(ctx, a.ID, "in-flight")
		var cfg provider.ModelConfig
		if err != nil || turn == nil || turn.ID != active.TurnID || turn.Status != store.TurnCompleted || json.Unmarshal(turn.ModelConfig, &cfg) != nil || cfg.LocalAgent == nil || cfg.LocalAgent.AccountID != accountID {
			t.Fatalf("in-flight turn lost original account: %v", err)
		}
		probe(a.ID, "a2", true, false)
		change("signed-out", 409)
		probe(b.ID, "b2", true, true)
		change(accountID, 200)
		probe(a.ID, "a3", false, true)
		state, err := codex.Status()
		if err != nil || state.Active != accountID {
			t.Fatal("chat changed default")
		}
	})
	t.Run("orchestration", func(t *testing.T) {
		if runtime.GOOS != "darwin" && acp.SupportsReadOnlyProjects() {
			t.Fatal("read-only planner advertised without a host policy")
		}
		t.Setenv("PUDDING_TEST_ACP_RPC_LOG", filepath.Join(home, "planner.log"))
		db, events := storetest.New(t), event.NewHub()
		if _, err := db.SaveAgent("", agy); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Qoder CN", Command: "qoderclicn", Args: []string{"--acp"}, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		runner := tool.NewBuiltinRunner(tool.WithHomeDir(home))
		if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "fixture", DisplayName: "fixture", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "api"}, {ID: "api-planner"}}}); err != nil {
			t.Fatal(err)
		}
		host := engine.New(db, events, registry.Static(orchestrationClient{}), db, engine.WithTools(runner), engine.WithAttachmentHome(home), engine.WithCodexAccounts(codex))
		server := httptest.NewServer(New(host, db, db, events).WithCodexAccounts(codex).WithHome(home).Handler(testToken, nil))
		defer server.Close()
		defer func() { host.Stop(); host.Wait() }()
		host.SetLocalHostEndpoint(server.URL + "/local-agent-mcp")
		type source struct{ name, provider, model, effort string }
		api, agy, cli := source{"api", "fixture", "api", ""}, source{"agy", acp.Provider, "flash", "low"}, source{"codex", codexaccount.Provider, "fixture-model", "low"}
		cn := source{"qoder-cn", acp.QoderCNProvider, "flash", ""}
		other, err := db.SaveAgent("", testACP)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Qoder", Command: "qodercli", Args: []string{"--acp"}, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		custom := source{"custom", other.ID, "flash", "low"}
		intl := source{"qoder", acp.QoderProvider, "flash", ""}
		catalog, err := host.ACPCatalog(engine.WithRequestSource(ctx, "desktop"), cn.provider, "")
		if err != nil || len(catalog.Models) == 0 {
			t.Fatalf("Qoder CN catalog: %+v %v", catalog, err)
		}
		for _, model := range catalog.Models {
			if model.CanPlan != acp.SupportsReadOnlyProjects() || model.CanExecute != acp.SupportsReadOnlyProjects() {
				t.Fatalf("Qoder CN role: %+v", model)
			}
		}
		sources := []source{api, cli}
		if runtime.GOOS == "darwin" {
			sources = append(sources, agy)
		}
		type scenario struct {
			lead, worker source
			action       string
		}
		cases := []scenario{{api, cli, "projectless-apply"}, {cli, cli, "accounts-apply"}}
		for _, lead := range sources {
			if lead != api {
				for _, action := range []string{"shared-apply", "shared-rework", "shared-steer", "same-direct"} {
					cases = append(cases, scenario{lead, lead, action})
				}
			}
			for _, worker := range sources {
				for _, action := range []string{"apply", "direct", "takeover", "rework"} {
					cases = append(cases, scenario{lead, worker, action})
				}
			}
		}
		cases = append(cases, scenario{api, cli, "direct-deny"}, scenario{api, cli, "deny"}, scenario{api, cli, "revise"}, scenario{cli, api, "steer"})
		if runtime.GOOS == "darwin" {
			cases = append(cases, scenario{agy, cli, "puddy-apply"}, scenario{api, agy, "projectless-apply"})
			for _, lead := range sources {
				cases = append(cases, scenario{lead, cn, "apply"}, scenario{cn, lead, "apply"})
			}
			cases = append(cases, scenario{cli, cn, "steer"}, scenario{cn, cn, "apply"}, scenario{custom, intl, "apply"}, scenario{intl, custom, "rework"}, scenario{custom, custom, "shared-rework"})
			for _, action := range []string{"direct", "deny", "cancel", "rework", "revise", "retry"} {
				cases = append(cases, scenario{cn, cli, action})
			}
			for _, action := range []string{"deny", "cancel", "rework", "revise"} {
				cases = append(cases, scenario{api, cn, action})
			}
			cases = append(cases, scenario{cli, agy, "steer"})
			for _, action := range []string{"deny", "cancel", "steer", "unfinished", "queue", "retry"} {
				cases = append(cases, scenario{agy, cli, action})
			}
		}
		for _, test := range cases {
			lead, worker := test.lead, test.worker
			action, shared := strings.CutPrefix(test.action, "shared-")
			action, same := strings.CutPrefix(action, "same-")
			action, puddy := strings.CutPrefix(action, "puddy-")
			action, projectless := strings.CutPrefix(action, "projectless-")
			name := lead.name + "-to-" + worker.name + "-" + test.action
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(engine.WithRequestSource(context.Background(), "desktop"), 12*time.Second)
				defer cancel()
				if worker == cn || lead == cn {
					t.Setenv("PUDDING_TEST_ACP_RPC_LOG", filepath.Join(t.TempDir(), "acp.log"))
				}
				dir, sid := t.TempDir(), "pair-"+name
				sess := &store.Session{ID: sid, Provider: lead.provider, Model: lead.model, ApprovalMode: store.ApprovalAsk,
					ExecutionModel: &store.ExecutionModel{Provider: worker.provider, Model: worker.model, ReasoningEffort: worker.effort}}
				action, accounts := strings.CutPrefix(action, "accounts-")
				input := "handoff fixture " + action
				switch {
				case accounts:
					sess.CodexAccountID, sess.ExecutionModel.CodexAccountID = accountID, "work-registration"
					sess.ReasoningModelKey, sess.ReasoningEffort = lead.provider+":"+lead.model, worker.effort
				case shared:
					sess.ReasoningModelKey, sess.ReasoningEffort = lead.provider+":"+lead.model, "high"
					// With one level unspecified, pin the adapter's default
					// before switching and restore it on every revision.
					if action == "rework" {
						if lead == agy || lead == custom {
							sess.ReasoningEffort = "" // ACP starts at high.
						} else {
							sess.ExecutionModel.ReasoningEffort = "" // Codex defaults to low.
						}
					}
					input += " shared"
				case same:
					sess.ReasoningModelKey, sess.ReasoningEffort = lead.provider+":"+lead.model, worker.effort
					input += " same"
				case lead == worker:
					// Keep the isolated, same-source fixture matrix on distinct models.
					sess.Model = map[source]string{api: "api-planner", agy: "pro", cli: "fixture-planner", cn: "pro"}[lead]
				}
				if action == "unfinished" {
					sess.ApprovalMode = store.ApprovalFull
				}
				switch {
				case puddy:
					assistant, err := db.OpenAssistant(ctx, "Puddy", lead.provider, lead.model, store.AssistantAppearance{"version": 1})
					if err != nil {
						t.Fatal(err)
					}
					sid = assistant.Assistant.SessionID
					mode, lease := store.ModeCode, store.ModeLeaseSession
					if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ActiveMode: &mode, ModeLease: &lease, ApprovalMode: &sess.ApprovalMode, ExecutionModel: sess.ExecutionModel}); err != nil {
						t.Fatal(err)
					}
					dir, err = puddinghome.PrepareSessionWorkspace(home, sid)
					if err != nil {
						t.Fatal(err)
					}
				case projectless:
					sess.ActiveMode, sess.ModeLease = store.ModeCode, store.ModeLeaseSession
					if err := db.CreateSession(ctx, sess); err != nil {
						t.Fatal(err)
					}
					if _, err := host.SetSessionDirectories(ctx, sid, []string{dir}); err != nil {
						t.Fatal(err)
					}
				default:
					sess.ProjectID = sid
					if err := db.CreateProject(ctx, &store.Project{ID: sid, Name: sid, RootDirs: []string{dir}}); err != nil {
						t.Fatal(err)
					}
					if err := db.CreateSession(ctx, sess); err != nil {
						t.Fatal(err)
					}
				}
				file := filepath.Join(dir, "notes.txt")
				if err := os.WriteFile(file, []byte("original\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "prior-" + sid, ClientMessageID: "intro", UserMessageID: "intro-" + sid, UserText: "private lead history"}); err != nil {
					t.Fatal(err)
				}
				finishPrior := func() {
					t.Helper()
					if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "prior-" + sid, Status: store.TurnCompleted}); err != nil {
						t.Fatal(err)
					}
				}
				if action != "queue" {
					finishPrior()
				}
				sub, unsubscribe := events.Subscribe(sid)
				defer unsubscribe()
				var livePlan, livePatch string
				res, err := host.Submit(ctx, engine.SubmitInput{SessionID: sid, ClientMessageID: "run", Text: input})
				if err != nil || res.Queued != (action == "queue") {
					t.Fatalf("submit %v %v", res, err)
				}
				if action == "queue" {
					if err := codex.Select(ctx, "work-registration"); err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := codex.Select(context.Background(), accountID); err != nil {
							t.Error(err)
						}
					}()
					if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ExecutionModel: &store.ExecutionModel{Disabled: true}}); err != nil {
						t.Fatal(err)
					}
					finishPrior()
					host.TryDrainQueued(sid)
					action = "apply" // The queued account was still authorized. Exercise approval, execution and undo.
				}
				if action != "unfinished" {
				wait:
					for {
						select {
						case ev := <-sub:
							if ev.TurnID == "prior-"+sid {
								continue
							}
							if ev.Kind == event.TurnTool && ev.Phase == "running" {
								switch ev.Name {
								case "builtin_handoff_execution":
									livePlan = ev.CallID
								case tool.FilePatch:
									livePatch = ev.CallID
								}
							}
							if ev.Kind == event.ApprovalRequested {
								if lead == api && worker == api && action == "apply" &&
									(livePlan == "" || livePatch == "" || livePatch == livePlan || ev.CallID != livePatch) {
									t.Errorf("live handoff=%q patch=%q approval=%q", livePlan, livePatch, ev.CallID)
								}
								if res.Queued {
									running, _, err := db.LookupSubmission(ctx, sid, "run")
									if err != nil || running == nil {
										t.Fatalf("queued turn did not start: %v", err)
									}
									res.TurnID = running.ID
								}
								if ev.TurnID != res.TurnID || ev.SessionID != sid {
									t.Fatalf("wrong approval %+v", ev)
								}
								switch action {
								case "deny", "direct-deny":
									err = host.DenyApproval(ctx, sid, ev.ApprovalID, "declined")
								case "cancel":
									err = host.Cancel(sid)
								case "steer", "revise":
									_, err = host.Steer(ctx, engine.SteerInput{SessionID: sid, TurnID: res.TurnID, ClientMessageID: "new", Text: "Only inspect now"})
								default:
									err = host.ApproveApproval(ctx, sid, ev.ApprovalID, engine.ApprovalScopeTurn, nil)
								}
								if err != nil {
									t.Fatal(err)
								}
								break wait
							}
							if ev.Kind == event.TurnFailed || ev.Kind == event.TurnCancelled || ev.Kind == event.TurnCompleted {
								t.Fatalf("no tool approval: %+v", ev)
							}
						case <-ctx.Done():
							t.Fatal("timed out before approval")
						}
					}
				}
				if err := host.WaitSession(ctx, sid); err != nil {
					t.Fatalf("%v, pending approvals: %d", err, len(host.PendingApprovals(sid)))
				}
				page, err := db.ListTurnsPage(ctx, sid, "", 10)
				if err != nil || len(page.Turns) != 2 {
					t.Fatalf("turns %+v %v", page, err)
				}
				turn := page.Turns[1]
				if accounts || test.action == "queue" {
					var snapshot struct {
						Execution struct{ Config provider.ModelConfig }
					}
					expected := accountID
					if accounts {
						expected = "work-registration"
					}
					stored, _, err := db.LookupSubmission(ctx, sid, "run")
					if err != nil || stored == nil {
						t.Fatalf("no snapshot: %v", err)
					}
					if err := json.Unmarshal(stored.ModelConfig, &snapshot); err != nil || snapshot.Execution.Config.LocalAgent == nil || snapshot.Execution.Config.LocalAgent.AccountID != expected {
						t.Fatalf("executor lost registration %s: %v", expected, err)
					}
				}
				status := store.TurnCompleted
				if action == "cancel" {
					status = store.TurnCancelled
				}
				if action == "unfinished" || action == "retry" {
					status = store.TurnFailed
				}
				if turn.Status != status || turn.Provider != lead.provider {
					t.Fatalf("turn %s %s: %s", turn.Status, turn.Provider, turn.Error)
				}
				want := map[string]string{"direct": "direct verified result", "direct-deny": "direct blocked", "apply": "reviewed verified result", "revise": "reviewed verified result", "deny": "reviewed blocker", "steer": "reviewed new instructions"}[action]
				applied := action == "apply" || action == "retry" || action == "direct"
				repair := action == "takeover" || action == "rework"
				wantReview := `"status":"completed"`
				if repair {
					want = "planner verified repair"
					wantReview = `"status":"blocked"`
				}
				var uses, results, patches int
				var planID, reviewID, final string
				var reviews, reviewResults int
				for _, msg := range turn.Messages {
					if msg.Role == store.RoleAssistant && msg.Kind == store.MessageKindText && msg.Text != "" {
						final = msg.Text
					}
					if strings.Contains(msg.Text, "private executor text") || strings.Contains(msg.Text, "irrelevant acknowledgement") {
						t.Fatal("internal output leaked")
					}
					for _, p := range msg.Parts {
						if lead == api && worker == api && action == "apply" &&
							(p.Name == tool.FilePatch && p.CallID != livePatch || p.Name == "builtin_handoff_execution" && p.CallID != livePlan) {
							t.Fatalf("history disagrees with live tool %s: %q", p.Name, p.CallID)
						}
						if p.Name == "builtin_handoff_execution" {
							if p.Type == store.ContentPartToolUse {
								uses++
								planID = p.CallID
							}
							if p.Type == store.ContentPartToolResult && p.CallID == planID && p.Ok == (applied || action == "revise" && uses == 2) {
								if action == "revise" && lead == api && p.Ok && planID != "revision" {
									t.Fatalf("revised API plan lost its call ID: %s", planID)
								}
								if action == "steer" && p.SummaryKind != tool.SummaryHandoffSteered {
									t.Fatalf("steered handoff has summary kind %q", p.SummaryKind)
								}
								results++
							}
						}
						if p.Name == "builtin_submit_review" {
							if p.Type == store.ContentPartToolUse && p.CallID != "" && p.CallID != planID {
								reviews++
								reviewID = p.CallID
							}
							if p.Type == store.ContentPartToolResult && p.CallID == reviewID && p.Ok == !repair && strings.Contains(p.Content, wantReview) {
								reviewResults++
							}
						}
						if p.Name == tool.FilePatch && p.Type == store.ContentPartToolUse {
							patches++
						}
					}
				}
				wantPlans := 1
				wantReviews := 0
				if action == "apply" || action == "revise" || action == "retry" || repair {
					wantReviews = 1
				}
				if action == "rework" {
					wantPlans, wantReviews = 2, 2
				}
				if repair && !slices.ContainsFunc(store.PlanningMessages(turn.Messages), func(m *store.Message) bool {
					return slices.ContainsFunc(m.Parts, func(p store.ContentPart) bool {
						return p.Name == tool.FilePatch && p.Type == store.ContentPartToolResult && p.Ok
					})
				}) {
					t.Fatal("the planner's repair was missing from its own history")
				}
				if reviews != wantReviews || reviewResults != wantReviews {
					t.Fatalf("review submissions=%d results=%d, want %d", reviews, reviewResults, wantReviews)
				}
				if action == "direct" {
					wantPlans = 0
				}
				if strings.HasPrefix(action, "direct") && (patches != 1 || len(store.PlanningMessages(turn.Messages)) != len(turn.Messages)) {
					t.Fatalf("direct work ran on the executor or repeated an edit")
				}
				if action == "revise" {
					wantPlans = 2
					if patches != 1 || len(host.PendingApprovals(sid)) != 0 {
						t.Fatalf("revised read-only plan repeated an edit or left a stale approval")
					}
				}
				if uses != wantPlans || results != wantPlans || final != want || action == "unfinished" && patches != 0 {
					t.Fatalf("uses=%d results=%d edits=%d final=%q", uses, results, patches, final)
				}
				if action == "apply" || action == "direct" || action == "direct-deny" || action == "unfinished" {
					response := req(t, http.MethodGet, server.URL+"/sessions/"+sid+"/usage", nil)
					usage := decodeJSON[engine.SessionUsageInfo](t, response)
					if response.StatusCode != http.StatusOK {
						t.Fatalf("usage endpoint status %d", response.StatusCode)
					}
					if action == "apply" {
						agyUsage := store.TurnTokenUsage{InputUncachedTokens: 7, InputCachedTokens: 3, OutputContentTokens: 2, OutputReasoningTokens: 5}
						// Only AGY reports reasoning and cache as subsets of the totals.
						standardUsage := store.TurnTokenUsage{InputUncachedTokens: 10, InputCachedTokens: 3, OutputContentTokens: 7, OutputReasoningTokens: 5}
						codexPlan := store.TurnTokenUsage{InputUncachedTokens: 132, InputCachedTokens: 44, CacheCreationTokens: 22, OutputContentTokens: 11, OutputReasoningTokens: 11}
						codexWork := store.TurnTokenUsage{InputUncachedTokens: 60, InputCachedTokens: 20, CacheCreationTokens: 10, OutputContentTokens: 5, OutputReasoningTokens: 5}
						want := []store.TurnRoleUsage{
							{Role: store.TurnUsagePlanner, Provider: lead.provider, Model: sess.Model, Tokens: map[source]*store.TurnTokenUsage{agy: &agyUsage, cli: &codexPlan, cn: &standardUsage, intl: &standardUsage, custom: &standardUsage}[lead]},
							{Role: store.TurnUsageExecutor, Provider: worker.provider, Model: worker.model, Tokens: map[source]*store.TurnTokenUsage{agy: &agyUsage, cn: &standardUsage, intl: &standardUsage, custom: &standardUsage, cli: &codexWork}[worker]},
						}
						if !slices.EqualFunc(usage.LastTurnRoleUsage, want, func(a, b store.TurnRoleUsage) bool {
							return a.Role == b.Role && a.Provider == b.Provider && a.Model == b.Model &&
								(a.Tokens == nil && b.Tokens == nil || a.Tokens != nil && b.Tokens != nil && *a.Tokens == *b.Tokens)
						}) {
							t.Fatalf("role usage %+v, want %+v", usage.LastTurnRoleUsage, want)
						}
					} else if len(usage.LastTurnRoleUsage) != 0 {
						t.Fatalf("unused handoff had role usage: %+v", usage.LastTurnRoleUsage)
					}
				}
				if action == "apply" && lead == worker && lead != api {
					usage, err := db.SessionUsage(ctx, sid)
					want := map[source]int{agy: 34, cli: 320, cn: 50}[lead]
					if err != nil || usage == nil || usage.CumulativeTotalTokens() != want || usage.LastProvider != lead.provider {
						t.Fatalf("same-provider usage %+v, %v", usage, err)
					}
				}
				if action == "apply" && lead == agy && worker == cli {
					usage, err := db.SessionUsage(ctx, sid)
					if err != nil || usage == nil || usage.CumulativeTotalTokens() != 117 || usage.CumulativeInputCachedTokens != 23 ||
						usage.LastProvider != acp.Provider || usage.LastInputTokens() != 10 ||
						usage.LastOutputContentTokens != 2 || usage.LastOutputReasoningTokens != 5 {
						t.Fatalf("combined usage and planner context: %+v, %v", usage, err)
					}
				}
				contents, err := os.ReadFile(file)
				changed := applied || repair
				if err != nil || (changed && (string(contents) != "verified\n" || len(turn.FileChanges) != 1 || patches != 1)) || (!changed && (string(contents) != "original\n" || len(turn.FileChanges) != 0)) {
					t.Fatalf("file %q changes %v err %v", contents, turn.FileChanges, err)
				}
				if action == "apply" || action == "direct" || repair {
					replayer := turnfiles.NewReplayer(db)
					revision := turn.FileChangeRevision
					for _, step := range []struct {
						direction turnfiles.ReplayDirection
						want      string
					}{{turnfiles.ReplayUndo, "original\n"}, {turnfiles.ReplayRedo, "verified\n"}} {
						replay, err := replayer.Apply(ctx, sid, turn.ID, step.direction, []string{dir}, revision)
						if err != nil {
							t.Fatal(err)
						}
						revision = replay.Revision
						if data, err := os.ReadFile(file); err != nil || string(data) != step.want {
							t.Fatalf("%s: %q, %v", step.direction, data, err)
						}
					}
				}
				if action == "retry" {
					if !strings.Contains(turn.Error, "lost review") {
						t.Fatalf("unexpected review error: %s", turn.Error)
					}
					retry, err := host.Retry(ctx, sid, turn.ID, "review")
					if err != nil {
						t.Fatal(err)
					}
					if err := host.WaitSession(ctx, sid); err != nil {
						t.Fatal(err)
					}
					review, err := db.GetConversationTurn(ctx, sid, retry.TurnID)
					if err != nil || review.Status != store.TurnCompleted || len(review.FileChanges) != 0 ||
						!slices.ContainsFunc(review.Messages, func(m *store.Message) bool { return m.Text == "reviewed saved receipt" }) {
						t.Fatalf("retry did not resume review: %+v %v", review, err)
					}
				}
				if _, err := os.Stat(filepath.Join(dir, "forbidden.txt")); !os.IsNotExist(err) {
					t.Fatal("planner wrote a project file")
				}
				if children, err := db.ListChildSessions(ctx, sid); err != nil || len(children) != 0 {
					t.Fatalf("child sessions %v %v", children, err)
				}
				if worker == cn {
					host.Wait() // Temporary executor cleanup follows the visible turn result.
					log, err := os.ReadFile(os.Getenv("PUDDING_TEST_ACP_RPC_LOG"))
					if err != nil || strings.Count(string(log), `"session/delete"`) != 1 {
						t.Fatalf("expected one temporary Qoder CN session cleanup: %v", err)
					}
					if action == "apply" || action == "rework" {
						wantStops := wantReviews
						if lead == cn {
							wantStops++
						}
						if stops := strings.Count(string(log), `"session/cancel"`); stops != wantStops {
							t.Fatalf("stopped %d Qoder CN prompts, want %d", stops, wantStops)
						}
					}
				}
				for _, local := range []source{agy, cli, cn} {
					account := ""
					if local == cli {
						account = accountID
					}
					state, err := db.GetLocalAgentState(ctx, sid, local.provider, account)
					if local != lead && err != store.ErrNotFound {
						t.Fatalf("executor replaced ordinary %s state %v %v", local.name, state, err)
					}
					if local == lead && (err != nil || state.AgentSessionID == "") {
						t.Fatalf("missing planner state %v %v", state, err)
					}
				}
			})
		}
	})
	t.Run("agy delegates to Codex and follows up", func(t *testing.T) {
		eng.SetLocalHostEndpoint(srv.URL + "/local-agent-mcp")
		defer eng.SetLocalHostEndpoint("")
		parent := &store.Session{ID: "collaboration", Title: "Collaboration", Provider: acp.Provider, Model: "flash", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession, LoadedPluginIDs: []string{plugin.BuiltinSubagentID}}
		if err := ms.CreateSession(ctx, parent); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Submit(engine.WithRequestSource(ctx, "desktop"), engine.SubmitInput{SessionID: parent.ID, ClientMessageID: "dispatch", Text: "delegate to fixture Codex"}); err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		children, err := ms.ListChildSessions(ctx, parent.ID)
		if err != nil || len(children) != 1 {
			t.Fatalf("expected one Codex child, got %v, %v", children, err)
		}
		child := children[0]
		if child.Provider != codexaccount.Provider || child.Model != "fixture-model" || child.CodexAccountID != accountID {
			t.Fatalf("wrong model: %s/%s", child.Provider, child.Model)
		}
		page, err := ms.ListTurnsPage(ctx, child.ID, "", 3)
		if err != nil || len(page.Turns) != 2 {
			t.Fatalf("expected two turns in child: %+v, %v", page, err)
		}
		for i, want := range []string{"first answer from Codex", "second answer from resumed Codex"} {
			turn := page.Turns[i]
			receipt, err := ms.GetMessage(ctx, parent.ID, "collaboration_result_"+turn.ID)
			if turn.Status != store.TurnCompleted || err != nil || !strings.Contains(receipt.Text, want) {
				t.Fatalf("missing result %q for %s (%s): %+v %v", want, turn.ID, turn.Error, receipt, err)
			}
		}
		parentPage, err := ms.ListTurnsPage(ctx, parent.ID, "", 4)
		if err != nil || len(parentPage.Turns) != 2 || parentPage.Turns[0].Status != store.TurnCompleted || parentPage.Turns[1].Status != store.TurnCompleted || parentPage.Turns[1].ClientMessageID != "collaboration_wake_"+page.Turns[0].ID+"_" {
			t.Fatalf("expected the Codex child result to wake its Antigravity parent: %+v %v", parentPage, err)
		}
		received := false
		for _, msg := range parentPage.Turns[1].Messages {
			if msg.Role == store.RoleAssistant && msg.Text == "agy received both Codex answers" {
				received = true
			}
		}
		if !received {
			t.Fatalf("agy did not receive the follow-up: %+v", parentPage.Turns[1].Messages)
		}
		if err := codex.Select(ctx, "work-registration"); err != nil {
			t.Fatal(err)
		}
		path := "/sessions/" + child.ID
		followUp := map[string]string{"clientMessageID": "desktop-follow-up", "text": "subsession follow-up"}
		other := "work-registration"
		requestFrom(t, "desktop", http.MethodPatch, path, map[string]string{"provider": codexaccount.Provider, "model": "fixture-model", "codexAccountID": other}, http.StatusConflict, nil)
		// Simulate an actual cross-account dispatch mismatch, independent of the app default.
		if _, err := ms.UpdateSession(ctx, child.ID, store.SessionUpdate{CodexAccountID: &other}); err != nil {
			t.Fatal(err)
		}
		var denial struct{ Error string }
		requestFrom(t, "desktop", http.MethodPost, path+"/submit", followUp, http.StatusConflict, &denial)
		if denial.Error != "codex_account_changed" {
			t.Fatalf("switched account: %+v", denial)
		}
		switched, err := eng.Submit(engine.WithRequestSource(ctx, "desktop"), engine.SubmitInput{SessionID: parent.ID, ClientMessageID: "switched", Text: "ask Codex after account switch"})
		if err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		switchedTurn, err := ms.GetConversationTurn(ctx, parent.ID, switched.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		refused := false
		for _, msg := range switchedTurn.Messages {
			if msg.Role == store.RoleAssistant && strings.Contains(msg.Text, codexaccount.ErrAccountChanged.Error()) {
				refused = true
			}
		}
		if !refused {
			t.Fatal("follow-up did not report the changed Codex account")
		}
		if err := codex.Select(ctx, accountID); err != nil {
			t.Fatal(err)
		}
		original := accountID
		if _, err := ms.UpdateSession(ctx, child.ID, store.SessionUpdate{CodexAccountID: &original}); err != nil {
			t.Fatal(err)
		}
		fresh, err := eng.Submit(engine.WithRequestSource(ctx, "desktop"), engine.SubmitInput{SessionID: parent.ID, ClientMessageID: "reset", Text: "reset fixture Codex"})
		if err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		after, err := ms.GetConversationTurn(ctx, parent.ID, fresh.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		hasAnswer := func(turn *store.ConversationTurn, text string) bool {
			return slices.ContainsFunc(turn.Messages, func(msg *store.Message) bool {
				return msg.Role == store.RoleAssistant && msg.Kind == store.MessageKindText && strings.Contains(msg.Text, text)
			})
		}
		if !hasAnswer(after, "fresh Codex context") {
			t.Fatalf("reset did not deliver a fresh Codex context: %+v", after.Messages)
		}
		requestFrom(t, "remote", http.MethodPost, path+"/submit", followUp, http.StatusForbidden, nil)
		if err := ms.CreateChildSession(ctx, parent.ID, &store.Session{ID: "unregistered-child", Provider: codexaccount.Provider, Model: "fixture-model"}); err != nil {
			t.Fatal(err)
		}
		requestFrom(t, "desktop", http.MethodPost, "/sessions/unregistered-child/submit", followUp, http.StatusForbidden, nil)
		requestFrom(t, "desktop", http.MethodPost, path+"/submit", followUp, http.StatusAccepted, nil)
		eng.Wait()
		direct, _, err := ms.LookupSubmission(ctx, child.ID, followUp["clientMessageID"])
		if err != nil || direct == nil || direct.Status != store.TurnCompleted {
			t.Fatalf("direct follow-up: %+v %v", direct, err)
		}
		result, err := ms.GetConversationTurn(ctx, child.ID, direct.ID)
		if err != nil || !hasAnswer(result, "second answer from resumed Codex") {
			t.Fatalf("desktop did not resume the Codex child: %+v %v", result, err)
		}
		requestFrom(t, "desktop", http.MethodPost, path+"/submit", map[string]string{"clientMessageID": "failed-child", "text": "subsession retry"}, http.StatusAccepted, nil)
		eng.Wait()
		failed, _, err := ms.LookupSubmission(ctx, child.ID, "failed-child")
		if err != nil || failed == nil || failed.Status != store.TurnFailed {
			t.Fatalf("expected a failed Codex turn to retry: %+v %v", failed, err)
		}
		var retry engine.SubmitResult
		requestFrom(t, "desktop", http.MethodPost, path+"/turns/"+failed.ID+"/retry", map[string]string{"clientMessageID": "desktop-retry"}, http.StatusAccepted, &retry)
		eng.Wait()
		result, err = ms.GetConversationTurn(ctx, child.ID, retry.TurnID)
		if err != nil || result.Status != store.TurnCompleted || result.RetryOfTurnID != failed.ID || !hasAnswer(result, "retried the original request on the resumed Codex thread") {
			t.Fatalf("desktop retry did not resume the original child: %+v %v", result, err)
		}
	})
	t.Run("Puddy opens with Codex and a desktop user switches an API child to Codex", func(t *testing.T) {
		var opened store.AssistantSnapshot
		requestFrom(t, "desktop", http.MethodPost, "/assistant/open", map[string]any{
			"locale": "en", "appearance": store.AssistantAppearance{"version": 1},
			"provider": codexaccount.Provider, "model": "fixture-model",
		}, http.StatusOK, &opened)
		if opened.Assistant == nil || opened.Assistant.SessionID == "" {
			t.Fatal("Codex did not initialize Puddy's conversation")
		}
		const parentID, parentTurn, childID = "api-parent", "api-turn", "api-child"
		if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "mock"}}}); err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateSession(ctx, &store.Session{ID: parentID, Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{SessionID: parentID, TurnID: parentTurn, ClientMessageID: "parent", UserMessageID: "parent-input", UserText: "delegate"}); err != nil {
			t.Fatal(err)
		}
		_, err := ms.DispatchChild(ctx, store.DispatchChildInput{
			ParentSessionID: parentID, ParentTurnID: parentTurn, CallID: "api",
			Child: &store.Session{ID: childID, Provider: "mock", Model: "mock"},
			Input: store.QueueInputInput{SessionID: childID, ClientMessageID: "dispatch_" + parentTurn + "_api", Provider: "mock", Model: "mock", Text: "first task"},
		})
		if err != nil {
			t.Fatal(err)
		}
		eng.TryDrainQueued(childID)
		eng.Wait()
		initial, _, err := ms.LookupSubmission(ctx, childID, "dispatch_"+parentTurn+"_api")
		if err != nil || initial == nil || initial.Status != store.TurnCompleted || initial.Provider != "mock" {
			t.Fatalf("initial API task: %+v %v", initial, err)
		}
		requestFrom(t, "desktop", http.MethodPatch, "/sessions/"+childID, map[string]string{"provider": codexaccount.Provider, "model": "fixture-model"}, http.StatusOK, nil)
		for _, id := range []string{opened.Assistant.SessionID, childID} {
			for _, prompt := range []struct{ id, text, reply string }{
				{"codex-start", "subsession first question", "first answer from Codex"},
				{"codex-continue", "subsession follow-up", "second answer from resumed Codex"},
			} {
				requestFrom(t, "desktop", http.MethodPost, "/sessions/"+id+"/submit", map[string]string{"clientMessageID": prompt.id, "text": prompt.text}, http.StatusAccepted, nil)
				eng.Wait()
				turn, _, err := ms.LookupSubmission(ctx, id, prompt.id)
				if err != nil || turn == nil || turn.Provider != codexaccount.Provider || turn.Status != store.TurnCompleted {
					t.Fatalf("%s/%s: %+v %v", id, prompt.id, turn, err)
				}
				full, err := ms.GetConversationTurn(ctx, id, turn.ID)
				if err != nil || !slices.ContainsFunc(full.Messages, func(m *store.Message) bool { return m.Role == store.RoleAssistant && m.Text == prompt.reply }) {
					t.Fatalf("%s did not receive the Codex reply %q: %v", id, prompt.reply, err)
				}
			}
			requestFrom(t, "remote", http.MethodPost, "/sessions/"+id+"/submit", map[string]string{"clientMessageID": "remote-codex", "text": "follow up"}, http.StatusForbidden, nil)
		}
	})
	t.Run("user selects Antigravity for Puddy and an API-created child", func(t *testing.T) {
		assistant, err := ms.OpenAssistant(ctx, "Puddy", "mock", "mock", store.AssistantAppearance{"version": 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateSession(ctx, &store.Session{ID: "manual-agy-parent", Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateChildSession(ctx, "manual-agy-parent", &store.Session{ID: "manual-agy-child", Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{assistant.Assistant.SessionID, "manual-agy-child"} {
			path := "/sessions/" + id
			requestFrom(t, "desktop", http.MethodPatch, path, map[string]string{"provider": acp.Provider, "model": "flash"}, http.StatusOK, nil)
			requestFrom(t, "desktop", http.MethodPost, path+"/submit", map[string]string{"clientMessageID": "manual", "text": "hello from user"}, http.StatusAccepted, nil)
			eng.Wait()
			page, err := ms.ListTurnsPage(ctx, id, "", 1)
			if err != nil || len(page.Turns) != 1 || page.Turns[0].Provider != acp.Provider || page.Turns[0].Status != store.TurnCompleted ||
				!slices.ContainsFunc(page.Turns[0].Messages, func(m *store.Message) bool {
					return m.Role == store.RoleAssistant && strings.Contains(m.Text, "hello from user")
				}) {
				t.Fatalf("manual Antigravity conversation %s: %+v %v", id, page, err)
			}
		}
	})
	// Newly enabled custom agents are available to paired browsers without launch details.
	testACP.Env = map[string]string{"PRIVATE_VAR": "private-launch-value"}
	var peer config.AgentProfile
	requestFrom(t, "desktop", "POST", "/desktop/agents", testACP, 200, &peer)
	requestFrom(t, "desktop", "POST", "/desktop/agents", config.AgentProfile{DisplayName: "Disabled", Command: "disabled-cli"}, 200, nil)
	var index struct {
		Agents []map[string]string `json:"agents"`
	}
	requestFrom(t, "remote", "GET", "/remote/models", nil, 200, &index)
	if !reflect.DeepEqual(index.Agents, []map[string]string{{"id": peer.ID, "displayName": testACP.DisplayName}}) {
		t.Fatalf("remote profile list exposes extra fields or disabled agents: %+v", index)
	}
	for _, source := range []string{"desktop", "remote"} {
		t.Run(source, func(t *testing.T) {
			request := func(method, path string, body any, expected int, dst any) string {
				t.Helper()
				return requestFrom(t, source, method, path, body, expected, dst)
			}
			selectPath := "/" + source + "/codex/account/select"
			var quotaErr map[string]string
			request(http.MethodGet, "/remote/quota/antigravity?refresh=1", nil, http.StatusBadGateway, &quotaErr)
			if quotaErr["error"] == "" || quotaErr["error"] == "local_agent_desktop_required" {
				t.Fatalf("unexpected remote quota response for %s: %+v", source, quotaErr)
			}
			var accounts codexaccount.State
			raw := request(http.MethodGet, "/remote/codex/account", nil, http.StatusOK, &accounts)
			if len(accounts.Accounts) != 3 || accounts.Active != accountID || strings.Contains(raw, "private@example.test") || strings.Contains(raw, "fixture-active-account") {
				t.Fatalf("unexpected paired account list: %s", raw)
			}
			request(http.MethodPost, selectPath, map[string]string{"id": "work-registration"}, http.StatusOK, nil)
			saved, err := codex.Status()
			if err != nil || saved.Active != "work-registration" || saved.Pending {
				t.Fatalf("global account selection: %v %v", saved, err)
			}
			var workCatalog struct{ Models []acp.CatalogModel }
			request(http.MethodGet, "/remote/models/codex?account=work-registration", nil, http.StatusOK, &workCatalog)
			if len(workCatalog.Models) != 2 || workCatalog.Models[0].ID != "work-model" || workCatalog.Models[1].ID != "fixture-model" {
				t.Fatalf("wrong active account's models: %+v", workCatalog)
			}
			request(http.MethodGet, "/remote/models/codex?account="+accountID, nil, http.StatusOK, &workCatalog)
			if len(workCatalog.Models) != 2 || workCatalog.Models[0].ID != "fixture-model" {
				t.Fatalf("wrong alternate account catalog: %+v", workCatalog)
			}
			request(http.MethodGet, "/remote/models/codex?account=signed-out", nil, http.StatusConflict, nil)
			request(http.MethodPost, selectPath, map[string]string{"id": "signed-out"}, http.StatusConflict, nil)
			request(http.MethodGet, "/remote/codex/account", nil, http.StatusOK, &accounts)
			if accounts.Active != "work-registration" {
				t.Fatal("unavailable account replaced current selection")
			}
			if source == "remote" {
				request(http.MethodPost, selectPath, map[string]string{"id": "rejected-registration"}, http.StatusOK, nil)
				var failure struct{ Error string }
				request(http.MethodGet, "/remote/models/codex?account=rejected-registration", nil, http.StatusConflict, &failure)
				if failure.Error != "codex_signed_out" {
					t.Fatalf("rejected grant reported as %q", failure.Error)
				}
				request(http.MethodGet, "/remote/models/codex", nil, http.StatusOK, &workCatalog)
				if workCatalog.Models == nil || len(workCatalog.Models) != 0 {
					t.Fatalf("discovery returned models for a rejected grant: %+v", workCatalog)
				}
			}
			request(http.MethodPost, selectPath, map[string]string{"id": accountID}, http.StatusOK, nil)
			for _, test := range []struct{ provider, model, catalog, option, output, approvalOutput string }{
				{peer.ID, "flash", "/remote/models/acp?provider=" + peer.ID, "allow-this", "flash/", "allow-this"},
				{acp.Provider, "flash", "/remote/models/antigravity", "allow-this", "flash/", "allow-this"},
				{codexaccount.Provider, "fixture-model", "/remote/models/codex", "accept", "fixture reply", "approval decision accept"},
			} {
				t.Run(test.provider, func(t *testing.T) {
					if source == "remote" {
						var catalog acp.Catalog
						raw := request(http.MethodGet, test.catalog, nil, http.StatusOK, &catalog)
						if test.provider == acp.Provider && catalog.SessionRestore != "resume" {
							t.Errorf("remote AGY session restore = %q, want resume", catalog.SessionRestore)
						}
						if len(catalog.Models) == 0 || catalog.Models[0].ID != test.model || len(catalog.Models[0].ReasoningOptions) == 0 ||
							strings.Contains(raw, accountID) || strings.Contains(raw, "desktop@example.test") || strings.Contains(raw, accessToken) {
							t.Fatalf("unexpected remote catalog: %s", raw)
						}
					}
					var session store.Session
					request(http.MethodPost, "/sessions", map[string]string{"provider": test.provider, "model": test.model}, http.StatusCreated, &session)
					sessionPath := "/sessions/" + session.ID
					request(http.MethodPatch, sessionPath, map[string]string{"provider": test.provider, "model": test.model}, http.StatusOK, &session)
					submit := func(id, prompt string) string {
						t.Helper()
						var result engine.SubmitResult
						request(http.MethodPost, sessionPath+"/submit", map[string]string{"clientMessageID": id, "text": prompt}, http.StatusAccepted, &result)
						return result.TurnID
					}
					waitTurn := func(id string, status store.TurnStatus, text string) *store.ConversationTurn {
						t.Helper()
						wait, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						if err := eng.WaitSession(wait, session.ID); err != nil {
							t.Fatal(err)
						}
						turn, err := ms.GetConversationTurn(ctx, session.ID, id)
						if err != nil {
							t.Fatal(err)
						}
						var output strings.Builder
						for _, message := range turn.Messages {
							if message.Role == "assistant" {
								output.WriteString(message.Text)
							}
						}
						if turn.Status != status || !strings.Contains(output.String(), text) {
							t.Fatalf("turn %s: %s (%s), output %q", id, turn.Status, turn.Error, output.String())
						}
						return turn
					}
					waitApproval := func() string {
						t.Helper()
						for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
							var pending struct{ Approvals []approvalView }
							request(http.MethodGet, sessionPath+"/approvals", nil, http.StatusOK, &pending)
							if len(pending.Approvals) == 1 && pending.Approvals[0].ApprovalKind == engine.ApprovalKindAgentPermission {
								return pending.Approvals[0].ID
							}
						}
						t.Fatal("missing agent approval")
						return ""
					}
					waitTurn(submit("hello", "hello"), store.TurnCompleted, test.output)
					pending := submit("approve", "permission-test")
					request(http.MethodPost, sessionPath+"/approvals/"+waitApproval()+"/approve", map[string]string{"optionID": test.option}, http.StatusAccepted, nil)
					waitTurn(pending, store.TurnCompleted, test.approvalOutput)
					stopped := submit("stop", "permission-test")
					waitApproval()
					request(http.MethodPost, sessionPath+"/cancel", nil, http.StatusAccepted, nil)
					waitTurn(stopped, store.TurnCancelled, "")
					// A fresh thread lets the retry fixture fail from its own
					// input without matching an earlier approval in replayed history.
					request(http.MethodPost, "/sessions", map[string]string{"provider": test.provider, "model": test.model}, http.StatusCreated, &session)
					sessionPath = "/sessions/" + session.ID
					failed := submit("fail", "crash")
					waitTurn(failed, store.TurnFailed, "")
					var retried engine.SubmitResult
					request(http.MethodPost, sessionPath+"/turns/"+failed+"/retry", map[string]string{"clientMessageID": "retry"}, http.StatusAccepted, &retried)
					if turn := waitTurn(retried.TurnID, store.TurnCompleted, test.output); turn.RetryOfTurnID != failed {
						t.Fatalf("retry was not linked to %s: %+v", failed, turn)
					}
				})
			}
			if source == "remote" {
				assistant, err := ms.OpenAssistant(ctx, "Puddy", acp.Provider, "flash", store.AssistantAppearance{"version": 1})
				if err != nil {
					t.Fatal(err)
				}
				id := assistant.Assistant.SessionID
				desktop := engine.WithRequestSource(ctx, "desktop")
				turn, err := eng.Submit(desktop, engine.SubmitInput{SessionID: id, ClientMessageID: "first", Text: "steering-start"})
				if err != nil {
					t.Fatal(err)
				}
				queued, err := eng.Submit(desktop, engine.SubmitInput{SessionID: id, ClientMessageID: "later", Text: "keep original"})
				if err != nil || !queued.Queued {
					t.Fatalf("queue assistant input: %v %v", queued, err)
				}
				path := "/sessions/" + id
				request(http.MethodPost, path+"/turns/"+turn.TurnID+"/steer", map[string]string{"clientMessageID": "follow-up", "text": "follow up"}, http.StatusForbidden, nil)
				request(http.MethodPost, path+"/queued-inputs/later/steer", map[string]string{"turnID": turn.TurnID}, http.StatusForbidden, nil)
				request(http.MethodPatch, path+"/queued-inputs/later", map[string]string{"text": "edit"}, http.StatusForbidden, nil)
				inputs, err := ms.ListQueuedInputs(ctx, id)
				if err != nil || len(inputs) != 1 || inputs[0].Text != "keep original" || inputs[0].Status != store.QueuedInputQueued {
					t.Fatalf("assistant queue changed: %v %v", inputs, err)
				}
				request(http.MethodPatch, path+"/queued-inputs/later", map[string]string{"status": "cancelled"}, http.StatusOK, nil)
				request(http.MethodPost, path+"/cancel", nil, http.StatusAccepted, nil)
			}
		})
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
	if _, err := ms.SaveAgent("", config.AgentProfile{DisplayName: "Antigravity", Command: "agy", Args: []string{"acp"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	skills := skill.NewService(home)
	plugins := plugin.NewService(home, ms)
	builtins := tool.NewBuiltinRunner(tool.WithHomeDir(home), tool.WithSkills(skills), tool.WithPluginEndpoints(plugins))
	t.Cleanup(func() { _ = builtins.Close() })
	plugins.WithBuiltinToolAvailability(builtins.ToolAvailable)
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(home), engine.WithTools(builtins), engine.WithSkills(skills), engine.WithPlugins(plugins))
	apiServer := New(eng, ms, ms, hub).WithHome(home).WithSkills(skills).WithPlugins(plugins)
	srv := httptest.NewServer(apiServer.Handler(testToken, nil))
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
	writeUserPrompt := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "pudding.md"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeGuides("V1")
	writeUserPrompt("HOST_USER_V1")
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
	// The first ACP block contains the current host instructions. Later blocks
	// can include earlier tool calls and other conversation history.
	hostPromptText := func(want int) string {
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
					if len(msg.Params.Prompt) == 0 || msg.Params.Prompt[0].Type != "text" {
						t.Fatalf("ACP prompt %d has no initial host text", want)
					}
					return msg.Params.Prompt[0].Text
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("ACP prompt %d not received", want)
		return ""
	}
	if text := hostPromptText(1); !strings.Contains(text, "HOST_RULE_V1") || !strings.Contains(text, "HOST_USER_V1") || !strings.Contains(text, `"userInstructions"`) || strings.Contains(text, "HOST_SKILL_V1") || strings.Contains(text, tool.AttachmentPresent) {
		t.Fatalf("prompt must supply current project and user rules without unselected Skills or %s: %s", tool.AttachmentPresent, text)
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
			if server.Name != "pudding_host" {
				t.Fatalf("ACP host name = %q", server.Name)
			}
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
	status, initialized := call(secret, "initialize", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("host initialize: %d", status)
	}
	if info := initialized["result"].(map[string]any)["serverInfo"].(map[string]any); info["name"] != "pudding_host" {
		t.Fatalf("host serverInfo = %v", info)
	}
	if instructions, _ := initialized["result"].(map[string]any)["instructions"].(string); !strings.Contains(instructions, prompt.SessionLinkInstruction) {
		t.Fatalf("host initialization omitted conversation links: %s", instructions)
	}
	status, catalog := call(secret, "tools/list", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("host catalog: %d", status)
	}
	var names []string
	var runDescription string
	for _, item := range catalog["result"].(map[string]any)["tools"].([]any) {
		def := item.(map[string]any)
		name := def["name"].(string)
		names = append(names, name)
		if name == "run_tool" {
			runDescription, _ = def["description"].(string)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"discover_tools", "run_tool"}) {
		t.Fatalf("host tools = %v", names)
	}
	for _, want := range []string{tool.AttachmentPresent, `{"scope":"antigravity","path":"<filename>"}`, `{"scope":"project"|"temp","path":"<path>"}`} {
		if !strings.Contains(runDescription, want) {
			t.Fatalf("run_tool description missing %q: %s", want, runDescription)
		}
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
		map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}}},
		map[string]any{"name": "discover_tools", "arguments": map[string]any{"query": "builtin_time_get_current"}},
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
		return hostText("run_tool", map[string]any{"tool": name, "arguments": args})
	}
	// Deliver a native artifact through the bound host. Only its receipt travels
	// back over MCP, while the transcript and HTTP attachment keep the image.
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	artifacts := filepath.Join(brain, state.AgentSessionID)
	other := filepath.Join(brain, "00000000-0000-4000-8000-000000000001")
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewGray(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{artifacts, other} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cat.png"), imageData.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	present := func(path string) map[string]any {
		t.Helper()
		status, out := call(secret, "tools/call", map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": tool.AttachmentPresent, "arguments": map[string]string{"scope": "antigravity", "path": path}}})
		if status != http.StatusOK {
			t.Fatalf("host delivery HTTP status: %d", status)
		}
		return out["result"].(map[string]any)
	}
	result := present("cat.png")
	blocks := result["content"].([]any)
	if result["isError"] == true || len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "text" {
		t.Fatalf("expected a text-only image receipt: %+v", result)
	}
	var receipt struct{ URL, AttachmentKey string }
	if err := json.Unmarshal([]byte(blocks[0].(map[string]any)["text"].(string)), &receipt); err != nil || receipt.URL == "" {
		t.Fatalf("missing delivery receipt: %v %+v", err, receipt)
	}
	savedTurn, err := ms.GetConversationTurn(ctx, "host", submit.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	var saved []store.Attachment
	for _, msg := range savedTurn.Messages {
		saved = append(saved, store.AttachmentsFromParts(msg.Parts)...)
	}
	if len(saved) != 1 || saved[0].AttachmentKey != receipt.AttachmentKey || saved[0].URL != receipt.URL {
		t.Fatalf("unexpected persisted attachments: %+v", saved)
	}
	req, _ := http.NewRequest("GET", srv.URL+receipt.URL, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(blob, imageData.Bytes()) {
		t.Fatalf("could not open delivered image: status=%d err=%v", resp.StatusCode, err)
	}
	for _, path := range []string{filepath.Join(other, "cat.png"), "../" + filepath.Base(other) + "/cat.png"} {
		if result := present(path); result["isError"] != true {
			t.Fatalf("cross-session path accepted: %q", path)
		}
	}
	if err := os.Symlink(filepath.Join(other, "cat.png"), filepath.Join(artifacts, "link.png")); err != nil {
		t.Fatal(err)
	}
	if result := present("link.png"); result["isError"] != true {
		t.Fatal("image symlink delivered a different session's artifact")
	}
	if err := os.Rename(artifacts, artifacts+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, artifacts); err != nil {
		t.Fatal(err)
	}
	if result := present("cat.png"); result["isError"] != true {
		t.Fatal("symlinked session directory delivered a different session's artifact")
	}
	// Agents naturally search for "file read" before knowing builtin_file_slice.
	// All words must match, while an exact name still selects only that tool.
	for _, query := range []string{"file read", "BuIlTiN_fIlE_sLiCe", "file no-such-operation"} {
		var catalog struct{ Matches []debugMCPTool }
		if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]string{"query": query})), &catalog); err != nil {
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
			found = found || match.Name == tool.FileSlice
			if query == "BuIlTiN_fIlE_sLiCe" {
				if !json.Valid(match.InputSchema) {
					t.Fatalf("exact query omitted the schema: %+v", match)
				}
			} else if len(match.InputSchema) != 0 || len([]rune(match.Description)) > 160 {
				t.Fatalf("keyword discovery returned a verbose definition: %+v", match)
			}
		}
		if !found || (query == "BuIlTiN_fIlE_sLiCe" && len(catalog.Matches) != 1) {
			t.Fatalf("query %q did not find the required tool: %+v", query, catalog.Matches)
		}
	}
	// Searching "session" used to return large schemas for incidental mentions
	// in descriptions, hiding the collaboration tools in native-client previews.
	var sessionCatalog struct{ Matches []debugMCPTool }
	if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]any{"query": "session", "includeInstructions": false})), &sessionCatalog); err != nil {
		t.Fatal(err)
	}
	foundSessions := map[string]bool{}
	descriptionMatches := false
	for _, match := range sessionCatalog.Matches {
		foundSessions[match.Name] = true
		if len(match.InputSchema) != 0 || len([]rune(match.Description)) > 160 {
			t.Fatalf("session keyword result is not compact: %+v", match)
		}
		if !strings.Contains(match.Name, "session") {
			descriptionMatches = true
		} else if descriptionMatches {
			t.Fatalf("name match ranked after a description-only match: %+v", sessionCatalog.Matches)
		}
	}
	if !foundSessions[tool.SessionList] || !foundSessions[tool.SessionRead] || !foundSessions[tool.SessionSend] || !descriptionMatches {
		t.Fatalf("session discovery lost eligible candidates: %+v", sessionCatalog.Matches)
	}
	var sendDescription string
	var sendSchema json.RawMessage
	for _, def := range tool.SessionDefinitions() {
		if def.Name == tool.SessionSend {
			sendDescription, sendSchema = def.Description, def.InputSchema
		}
	}
	for _, queries := range [][]string{{"session", tool.SessionSend}, {tool.SessionSend, "session"}} {
		var mixed struct{ Matches []debugMCPTool }
		if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]any{"queries": queries})), &mixed); err != nil {
			t.Fatal(err)
		}
		if len(mixed.Matches) < 2 || mixed.Matches[0].Name != tool.SessionSend {
			t.Fatalf("exact query must rank first: %+v", mixed.Matches)
		}
		sendCount := 0
		for _, match := range mixed.Matches {
			if match.Name == tool.SessionSend {
				sendCount++
				if match.Description != sendDescription || !bytes.Equal(match.InputSchema, sendSchema) {
					t.Fatalf("mixed query shortened the explicitly requested tool: %+v", match)
				}
			} else if len(match.InputSchema) != 0 || len([]rune(match.Description)) > 160 {
				t.Fatalf("mixed query expanded a keyword-only candidate: %+v", match)
			}
		}
		if sendCount != 1 {
			t.Fatalf("mixed query returned %d copies of the exact tool", sendCount)
		}
	}
	// Large batches must keep each requested schema whole. Querying the
	// remaining names must always make progress without duplicates.
	pending := []string{tool.FileSearch, tool.FileSlice, tool.FilePatch, tool.CommandRun, tool.CommandSession, tool.FileList, tool.HistoryGetMessage}
	gotSchemas := map[string]bool{}
	for len(pending) > 0 {
		text := hostText("discover_tools", map[string]any{"queries": pending, "includeInstructions": false})
		var batch struct {
			Matches        []debugMCPTool
			RemainingTools []string
		}
		if err := json.Unmarshal([]byte(text), &batch); err != nil || len(batch.Matches) == 0 || len(batch.Matches)+len(batch.RemainingTools) != len(pending) {
			t.Fatalf("incomplete tool batch (%d names): %.180s", len(pending), text)
		}
		if len(text) > tool.ModelPreviewBytes && len(batch.Matches) > 1 {
			t.Fatalf("oversized discovery batch: %d bytes", len(text))
		}
		for _, m := range batch.Matches {
			if gotSchemas[m.Name] || !slices.Contains(pending, m.Name) || !json.Valid(m.InputSchema) || m.Description == "" {
				t.Fatalf("duplicate or incomplete definition for %s", m.Name)
			}
			gotSchemas[m.Name] = true
		}
		pending = batch.RemainingTools
	}
	// The shared catalog used by invited-agent REST clients keeps full schemas;
	// only the local host's discovery response is shortened.
	sess, err := ms.GetSession(ctx, "host")
	if err != nil {
		t.Fatal(err)
	}
	sharedCatalog, err := apiServer.sessionToolCatalog(ctx, sess, submit.TurnID, store.ModeCode, []string{"file read"}, false)
	if err != nil {
		t.Fatal(err)
	}
	sharedMatches := sharedCatalog["matches"].([]debugMCPTool)
	if len(sharedMatches) == 0 {
		t.Fatal("shared catalog lost keyword matches")
	}
	for _, match := range sharedMatches {
		if !json.Valid(match.InputSchema) {
			t.Fatalf("shared catalog lost a full schema: %+v", match)
		}
	}
	if text := hostText("discover_tools", map[string]any{}); !strings.Contains(text, "HOST_RULE_V1") || !strings.Contains(text, "HOST_USER_V1") || !strings.Contains(text, "host-refresh") {
		t.Fatalf("initial rules or skill catalog missing: %s", text)
	}
	batchText := hostText("discover_tools", map[string]any{"queries": []string{tool.FileSearch, tool.FileSlice, tool.FileSearch}})
	var batchCatalog struct {
		Matches             []debugMCPTool `json:"matches"`
		ProjectInstructions *string        `json:"projectInstructions"`
		UserInstructions    *string        `json:"userInstructions"`
	}
	if err := json.Unmarshal([]byte(batchText), &batchCatalog); err != nil {
		t.Fatal(err)
	}
	if len(batchCatalog.Matches) != 2 || batchCatalog.ProjectInstructions != nil || batchCatalog.UserInstructions != nil || strings.Contains(batchText, "HOST_RULE_V1") || strings.Contains(batchText, "HOST_USER_V1") {
		t.Fatalf("unexpected batch catalog or repeated rules: %s", batchText)
	}
	batchNames := map[string]bool{}
	for _, match := range batchCatalog.Matches {
		if len(match.InputSchema) == 0 {
			t.Fatalf("batch match missing inputSchema: %+v", match)
		}
		batchNames[match.Name] = true
	}
	if !batchNames[tool.FileSearch] || !batchNames[tool.FileSlice] {
		t.Fatalf("batch queries missing expected tools: %+v", batchCatalog.Matches)
	}
	tooManyQueries := make([]string, 17)
	for i := range tooManyQueries {
		tooManyQueries[i] = tool.FileSlice
	}
	if status, out := call(secret, "tools/call", map[string]any{"name": "discover_tools", "arguments": map[string]any{"queries": tooManyQueries}}); status != 200 || out["result"].(map[string]any)["isError"] != true {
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
		hostText("discover_tools", map[string]any{"query": tool.FileSlice}),
	} {
		if strings.Contains(text, "HOST_RULE_V2") || strings.Contains(text, "projectInstructions") || strings.Contains(text, "HOST_SKILL_V2") {
			t.Fatalf("unchanged instructions repeated: %s", text)
		}
	}
	if text := hostText("discover_tools", map[string]any{}); strings.Contains(text, "HOST_RULE_V1") || strings.Contains(text, "HOST_SKILL_V1") || !strings.Contains(text, "HOST_RULE_V2") || strings.Count(text, "HOST_SKILL_V2") != 1 {
		t.Fatalf("unfiltered catalog must keep returning latest rules: %s", text)
	}
	query := map[string]string{"query": tool.SkillValidate}
	if text := hostText("discover_tools", query); strings.Contains(text, `"name":"builtin_skill_validate"`) {
		t.Fatalf("unloaded plugin tool visible: %s", text)
	}
	loadArgs := map[string]string{"plugin_id": plugin.BuiltinSkillAuthoringID}
	var loaded struct{ Content string }
	if err := json.Unmarshal([]byte(business(tool.PluginLoad, loadArgs)), &loaded); err != nil || loaded.Content == "" {
		t.Fatalf("first load missing plugin document: %v", err)
	}
	for _, text := range []string{business(tool.PluginLoad, loadArgs), hostText("discover_tools", query)} {
		if strings.Contains(text, `"content":`) {
			t.Fatalf("unchanged plugin document repeated: %s", text)
		}
	}
	for range 2 {
		var catalog struct {
			Instructions map[string]struct{ Content string }
		}
		if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]any{})), &catalog); err != nil {
			t.Fatal(err)
		}
		if catalog.Instructions[tool.PluginSkillReference+":"+plugin.BuiltinSkillAuthoringID].Content != loaded.Content {
			t.Fatal("unfiltered catalog did not restore the complete loaded plugin document")
		}
	}
	lightCatalogText := hostText("discover_tools", map[string]any{"includeInstructions": false})
	var lightCatalog struct {
		Tools               []string                   `json:"tools"`
		Plugins             []map[string]any           `json:"plugins"`
		Skills              []map[string]any           `json:"skills"`
		Instructions        map[string]json.RawMessage `json:"instructions"`
		ProjectInstructions *string                    `json:"projectInstructions"`
		UserInstructions    *string                    `json:"userInstructions"`
	}
	if err := json.Unmarshal([]byte(lightCatalogText), &lightCatalog); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(lightCatalog.Tools, tool.FileSearch) || len(lightCatalog.Plugins) == 0 || len(lightCatalog.Skills) == 0 {
		t.Fatalf("lightweight catalog missing tools/plugins/skills: %s", lightCatalogText)
	}
	if lightCatalog.ProjectInstructions != nil || lightCatalog.UserInstructions != nil || len(lightCatalog.Instructions) != 0 || strings.Contains(lightCatalogText, "HOST_RULE_V2") || strings.Contains(lightCatalogText, "HOST_USER_V1") {
		t.Fatalf("lightweight catalog repeated unchanged instructions: %s", lightCatalogText)
	}
	if text := hostText("discover_tools", query); !strings.Contains(text, `"name":"builtin_skill_validate"`) || !strings.Contains(text, "inputSchema") {
		t.Fatalf("loaded plugin tool unavailable: %s", text)
	}
	for _, name := range []string{"pudding_session_tools", "pudding_session_call"} {
		_, out := call(secret, "tools/call", map[string]any{"name": name, "arguments": map[string]any{}})
		result := out["result"].(map[string]any)
		if result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "unknown tool") {
			t.Fatalf("external tool %s on host: %+v", name, result)
		}
	}
	// Verify strict schema separation and rejection of mixed/unknown fields.
	for i, invalid := range []any{
		map[string]any{"name": "discover_tools", "arguments": map[string]any{"tool": "builtin_time_get_current"}},
		map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}, "query": "extra"}},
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
	_, out := call(secret, "tools/call", map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}}})
	if out["result"].(map[string]any)["isError"] != true {
		t.Fatal("idle host executed a call")
	}
	writeGuides("V3")
	writeUserPrompt("HOST_USER_V3")
	if _, err := eng.Submit(ctx, engine.SubmitInput{SessionID: "host", ClientMessageID: "next", Text: "hold"}); err != nil {
		t.Fatal(err)
	}
	if text := hostPromptText(2); !strings.Contains(text, "HOST_RULE_V3") || !strings.Contains(text, "HOST_USER_V3") || strings.Count(text, "HOST_SKILL_V3") != 1 || strings.Contains(text, "HOST_RULE_V2") || strings.Contains(text, "HOST_USER_V1") || strings.Contains(text, "HOST_SKILL_V2") || !strings.Contains(text, plugin.BuiltinSkillAuthoringID) || strings.Contains(text, tool.PluginSkillReference+":"+plugin.BuiltinSkillAuthoringID) || strings.Contains(text, tool.AttachmentPresent) {
		t.Fatalf("next prompt must refresh rules, user instructions, selected Skills and loaded plugins without %s: %s", tool.AttachmentPresent, text)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, release, err := eng.AcquireLocalHost(secret); err == nil {
			release()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if text := hostText("discover_tools", map[string]any{}); !strings.Contains(text, "HOST_RULE_V3") || !strings.Contains(text, "HOST_USER_V3") || !strings.Contains(text, "HOST_SKILL_V3") || strings.Contains(text, "HOST_SKILL_V2") || strings.Contains(text, "HOST_USER_V1") {
		t.Fatalf("next turn did not refresh selected instructions: %s", text)
	}
	writeUserPrompt("")
	if text := hostText("discover_tools", map[string]any{"query": tool.FileSlice}); !strings.Contains(text, `"userInstructions":""`) || strings.Contains(text, "HOST_USER_V3") {
		t.Fatalf("clearing pudding.md must deliver an empty userInstructions update once: %s", text)
	}
	if text := hostText("discover_tools", map[string]any{"query": tool.FileSlice}); strings.Contains(text, "userInstructions") {
		t.Fatalf("cleared userInstructions repeated unexpectedly: %s", text)
	}
	if text := hostText("discover_tools", map[string]any{}); strings.Contains(text, "userInstructions") || strings.Contains(text, "HOST_USER_V3") {
		t.Fatalf("unfiltered catalog must omit empty userInstructions: %s", text)
	}
	if err := eng.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
}

func TestLocalHostToolsAttachmentGuidance(t *testing.T) {
	tools := localHostTools(false)
	var runDescription string
	for _, item := range tools {
		if item.Name == "run_tool" {
			runDescription = item.Description
			break
		}
	}
	if !strings.Contains(runDescription, tool.AttachmentPresent) || !strings.Contains(runDescription, `{"scope":"project"|"temp","path":"<path>"}`) {
		t.Fatalf("non-antigravity run_tool description missing attachment guidance: %s", runDescription)
	}
	if strings.Contains(runDescription, "antigravity") || strings.Contains(runDescription, "Antigravity") {
		t.Fatalf("non-antigravity run_tool description unexpectedly mentions antigravity: %s", runDescription)
	}
}
