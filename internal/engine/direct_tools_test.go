package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func newDirectToolEngine(t *testing.T, opts ...Option) (*Engine, *storetest.Store) {
	t.Helper()
	db := storetest.New(t)
	if err := db.PutProviderProfile(context.Background(), &store.ProviderProfile{
		ID: "configured", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "configured-model"}},
	}); err != nil {
		t.Fatal(err)
	}
	// There is deliberately no model client: direct tools must not resolve one.
	eng := New(db, event.NewHub(), nil, db, append([]Option{WithAttachmentHome(t.TempDir())}, opts...)...)
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	return eng, db
}

type directToolRunner struct {
	defs []provider.ToolDef
	run  func(context.Context, tool.Call) tool.Result
}

func (r directToolRunner) Definitions(context.Context, string) ([]provider.ToolDef, error) {
	return r.defs, nil
}
func (r directToolRunner) Call(ctx context.Context, call tool.Call) tool.Result {
	return r.run(ctx, call)
}

func TestDirectToolCallUsesCanonicalTurn(t *testing.T) {
	ctx := plugin.WithRuntimeID(context.Background(), "desktop-runtime")
	var called tool.Call
	eng, db := newDirectToolEngine(t)
	eng.tools = directToolRunner{
		defs: []provider.ToolDef{{Name: tool.TimeGetCurrent, Capability: store.ModeChat, InputSchema: json.RawMessage(`{"type":"object"}`)}},
		run: func(ctx context.Context, call tool.Call) tool.Result {
			called = call
			turn, err := db.GetConversationTurn(ctx, call.SessionID, call.TurnID)
			if err != nil || turn.Status != store.TurnRunning || plugin.RuntimeIDFromContext(ctx) != "desktop-runtime" {
				t.Fatalf("tool lost its canonical turn or runtime: turn=%+v, err=%v", turn, err)
			}
			return tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: `{"time":"12:00"}`}
		},
	}
	session, err := eng.DebugSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reused, err := eng.DebugSession(ctx)
	if err != nil || reused.ID != session.ID || reused.ActiveMode != store.ModeCode || reused.ModeLease != store.ModeLeaseSession || reused.Provider != "configured" {
		t.Fatalf("debug session not reused with configured Code capability: %+v, %v", reused, err)
	}
	defs, err := eng.ToolDefinitions(ctx, session.ID, store.ModeCode)
	if err != nil || !tool.HasDefinition(defs, tool.TimeGetCurrent) {
		t.Fatalf("core tool not listed: %+v, %v", defs, err)
	}
	events, unsubscribe := eng.hub.Subscribe(session.ID)
	defer unsubscribe()
	result, err := eng.CallTool(ctx, session.ID, store.ModeCode, tool.TimeGetCurrent, json.RawMessage(`{"timezone":"UTC"}`))
	if err != nil || !result.Ok || called.Mode != store.ModeCode || called.CallID == "" {
		t.Fatalf("direct call failed: %+v, %v", result, err)
	}
	turn, err := db.GetConversationTurn(ctx, session.ID, called.TurnID)
	if err != nil || turn.Status != store.TurnCompleted {
		t.Fatalf("tool turn not completed: %+v, %v", turn, err)
	}
	var use, output bool
	for _, message := range turn.Messages {
		for _, part := range message.Parts {
			if part.CallID != called.CallID {
				continue
			}
			use = use || part.Type == store.ContentPartToolUse
			output = output || part.Type == store.ContentPartToolResult && part.Ok && part.Content == result.Content
		}
	}
	if !use || !output || eng.running[session.ID] != nil {
		t.Fatal("tool history or normal turn cleanup missing")
	}
	unsubscribe()
	sawInput := false
	for ev := range events {
		if ev.Kind == event.TurnTool && ev.CallID == called.CallID && ev.Phase == "running" {
			sawInput = true
			if ev.ArgsText != string(called.Args) {
				t.Fatalf("live tool input differs from execution: %q, want %s", ev.ArgsText, called.Args)
			}
		}
	}
	if !sawInput {
		t.Fatal("missing live tool execution")
	}
}

func TestChatRecoversUnloadedWidgetTools(t *testing.T) {
	ctx := plugin.WithRuntimeID(context.Background(), "desktop")
	const interaction = "widget-interaction"
	const authoring = "widget-authoring"
	interactionTools := []string{"widget_list", "widget_open", "widget_targets", "widget_observe"}
	runner := &recordingToolRunner{result: tool.Result{Ok: true, Content: `{"ok":true}`}}
	for _, name := range interactionTools {
		runner.defs = append(runner.defs, provider.ToolDef{Name: name, PluginID: interaction, Capability: store.ModeChat})
	}
	runner.defs = append(runner.defs, provider.ToolDef{Name: "widget_draft_open", PluginID: authoring, Capability: store.ModeCode})
	eng, db := newDirectToolEngine(t, WithTools(runner), WithPlugins(&mutablePluginSource{defs: []*plugin.Definition{
		{ID: interaction, Enabled: true, RequiredMode: "chat"},
		{ID: authoring, Enabled: true, RequiredMode: "code"},
	}}))
	const sid = "widget-chat"
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: "configured", Model: "configured-model", ActiveMode: store.ModeChat}); err != nil {
		t.Fatal(err)
	}
	call := func(name, args string) tool.Result {
		t.Helper()
		result, err := eng.CallTool(ctx, sid, store.ModeChat, name, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, name := range interactionTools {
		result := call(name, `{}`)
		var guidance struct{ Reason, PluginID string }
		if err := json.Unmarshal([]byte(result.Content), &guidance); err != nil || result.Ok || guidance.Reason != "plugin_not_loaded" || guidance.PluginID != interaction {
			t.Fatalf("%s: expected a hint to load %s, got %s", name, interaction, result.Content)
		}
	}
	if result := call("widget_draft_open", `{}`); result.Ok || !strings.Contains(result.Content, `"reason":"capability_required"`) {
		t.Fatalf("draft editing must require Code: %s", result.Content)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("unavailable tools reached the runner: %v", runner.calls)
	}
	if result := call(tool.PluginLoad, `{"plugin_id":"widget-interaction"}`); !result.Ok {
		t.Fatal(result.Content)
	}
	if result := call("widget_open", `{"id":"saved"}`); !result.Ok || len(runner.calls) != 1 || runner.calls[0].Mode != store.ModeChat {
		t.Fatalf("widget_open should execute in Chat after load: %+v, calls: %v", result, runner.calls)
	}
}

type directPluginSource struct{}

func (directPluginSource) ListDefinitions(context.Context) ([]*plugin.Definition, error) {
	return []*plugin.Definition{{ID: "sample", Name: "Sample", Enabled: true, RequiredMode: "code"}}, nil
}
func (directPluginSource) ReadSkill(context.Context, string, string) (*plugin.SkillDetail, error) {
	return nil, errors.New("sample has no skills")
}

func TestDirectToolPluginLoadAndUnload(t *testing.T) {
	ctx := context.Background()
	eng, _ := newDirectToolEngine(t, WithPlugins(directPluginSource{}), WithTools(directToolRunner{
		defs: []provider.ToolDef{{Name: "sample_tool", PluginID: "sample", Capability: store.ModeCode, InputSchema: json.RawMessage(`{"type":"object"}`)}},
		run: func(_ context.Context, call tool.Call) tool.Result {
			return tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: "sample result"}
		},
	}))
	session, err := eng.DebugSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepared := map[string]bool{}
	if err := eng.PrepareDebugPlugins(ctx, session.ID, store.ModeCode, prepared); err != nil {
		t.Fatal(err)
	}
	result, err := eng.CallTool(ctx, session.ID, store.ModeCode, "sample_tool", json.RawMessage(`{}`))
	if err != nil || !result.Ok {
		t.Fatalf("prepared plugin unavailable: %+v, %v", result, err)
	}
	result, err = eng.CallTool(ctx, session.ID, store.ModeCode, tool.PluginUnload, json.RawMessage(`{"plugin_id":"sample"}`))
	if err != nil || !result.Ok {
		t.Fatalf("plugin unload failed: %+v, %v", result, err)
	}
	if err := eng.PrepareDebugPlugins(ctx, session.ID, store.ModeCode, prepared); err != nil {
		t.Fatal(err)
	}
	defs, err := eng.ToolDefinitions(ctx, session.ID, store.ModeCode)
	if err != nil || tool.HasDefinition(defs, "sample_tool") {
		t.Fatalf("preparation undid explicit unload: %+v, %v", defs, err)
	}
	result, err = eng.CallTool(ctx, session.ID, store.ModeCode, tool.PluginLoad, json.RawMessage(`{"plugin_id":"sample"}`))
	if err != nil || !result.Ok {
		t.Fatalf("plugin reload failed: %+v, %v", result, err)
	}
	defs, err = eng.ToolDefinitions(ctx, session.ID, store.ModeCode)
	if err != nil || !tool.HasDefinition(defs, "sample_tool") {
		t.Fatalf("loaded plugin not listed: %+v, %v", defs, err)
	}
}

// A broken plugin skill must not prevent the debug session from exposing other
// plugins or executing ordinary tools.
type directBrokenPluginSource struct{ directPluginSource }

func (directBrokenPluginSource) ListDefinitions(context.Context) ([]*plugin.Definition, error) {
	return []*plugin.Definition{
		{ID: "broken", Name: "Broken", Enabled: true, RequiredMode: "code", DefaultSkillID: "missing"},
		{ID: "healthy", Name: "Healthy", Enabled: true, RequiredMode: "code"},
	}, nil
}

func TestDirectToolDebugPluginFailureDoesNotBlockOtherTools(t *testing.T) {
	ctx := context.Background()
	eng, _ := newDirectToolEngine(t, WithPlugins(directBrokenPluginSource{}), WithTools(directToolRunner{
		defs: []provider.ToolDef{
			{Name: "broken_tool", PluginID: "broken", Capability: store.ModeCode, InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Name: "healthy_tool", PluginID: "healthy", Capability: store.ModeCode, InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		run: func(_ context.Context, call tool.Call) tool.Result {
			return tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: "healthy result"}
		},
	}))
	session, err := eng.DebugSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepared := map[string]bool{}
	for range 2 {
		if err := eng.PrepareDebugPlugins(ctx, session.ID, store.ModeCode, prepared); err != nil {
			t.Fatalf("one broken plugin blocked debug preparation: %v", err)
		}
		defs, err := eng.ToolDefinitions(ctx, session.ID, store.ModeCode)
		if err != nil || !tool.HasDefinition(defs, "healthy_tool") || tool.HasDefinition(defs, "broken_tool") {
			t.Fatalf("healthy tool unavailable or broken tool exposed: defs=%+v err=%v", defs, err)
		}
	}
	if prepared["broken"] || !prepared["healthy"] {
		t.Fatalf("incorrect prepared plugin state: %v", prepared)
	}
	result, err := eng.CallTool(ctx, session.ID, store.ModeCode, "healthy_tool", json.RawMessage(`{}`))
	if err != nil || !result.Ok || result.Content != "healthy result" {
		t.Fatalf("healthy tool call blocked by broken plugin: %+v, %v", result, err)
	}
}

func TestDirectToolEngineDispatchAndSessionScope(t *testing.T) {
	ctx := context.Background()
	eng, db := newDirectToolEngine(t)
	session, err := eng.DebugSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct{ name, args string }{
		{tool.RequestCapability, `{"targetMode":"code","reason":"debug"}`},
		{tool.ScheduledTask, `{"action":"list"}`},
	} {
		result, err := eng.CallTool(ctx, session.ID, store.ModeCode, call.name, json.RawMessage(call.args))
		if err != nil || !result.Ok {
			t.Fatalf("engine tool %s failed: %+v, %v", call.name, result, err)
		}
	}
	profile, err := db.OpenAssistant(ctx, "Assistant", "configured", "configured-model", store.AssistantAppearance{
		"version": 1, "palette": "original", "body": "classic", "eyes": "classic", "mouth": "classic",
		"headwear": "antenna", "arms": "classic", "eyewear": "classic", "faceSticker": "blush",
	})
	if err != nil {
		t.Fatal(err)
	}
	defs, err := eng.ToolDefinitions(ctx, session.ID, store.ModeCode)
	if err != nil || tool.HasDefinition(defs, tool.AssistantMemory) {
		t.Fatalf("ordinary session exposed assistant tools: %v", err)
	}
	assistantID := profile.Assistant.SessionID
	defs, err = eng.ToolDefinitions(ctx, assistantID, store.ModeChat)
	if err != nil || !tool.HasDefinition(defs, tool.AssistantMemory) {
		t.Fatalf("assistant session missing its tools: %v", err)
	}
	result, err := eng.CallTool(ctx, assistantID, store.ModeChat, tool.AssistantUserName, json.RawMessage(`{"name":"Developer"}`))
	if err != nil || !result.Ok || !strings.Contains(result.Content, "Developer") {
		t.Fatalf("assistant engine call failed: %+v, %v", result, err)
	}
}

func TestAssistantLiveSearchBeforeMCPPreview(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	content := `{"results":[{"title":"first","snippet":"` + strings.Repeat("a", tool.ModelPreviewBytes) + `"},{"title":"second"}]}`
	runner := directToolRunner{
		defs: []provider.ToolDef{{Name: tool.WebSearch, Capability: store.ModeChat}, {Name: tool.HistoryGetMessage, Capability: store.ModeChat}},
		run: func(_ context.Context, call tool.Call) tool.Result {
			return tool.Result{CallID: call.CallID, Name: call.Name, Ok: true, Content: content, SummaryKind: tool.SummaryReturnedItems, SummaryCount: 2}
		},
	}
	eng, db := newDirectToolEngine(t, WithTools(runner), WithPlugins(&mutablePluginSource{defs: []*plugin.Definition{
		{ID: plugin.BuiltinWebSearchFetchID, Enabled: true, RequiredMode: "chat"},
	}}))
	p, err := db.OpenAssistant(ctx, "Puddy", "configured", "configured-model", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := p.Assistant.SessionID
	loaded, err := eng.CallTool(ctx, sid, store.ModeChat, tool.PluginLoad, mustJSON(map[string]string{"plugin_id": plugin.BuiltinWebSearchFetchID}))
	if err != nil || !loaded.Ok {
		t.Fatalf("load search plugin: %s %v", loaded.Content, err)
	}
	args := json.RawMessage(`{"query":"example"}`)
	mcp, err := eng.CallTool(ctx, sid, store.ModeChat, tool.WebSearch, args)
	if err != nil || !mcp.Ok || !strings.Contains(mcp.Content, `"preview_only":true`) || !strings.Contains(mcp.Content, `"result_ref"`) {
		t.Fatalf("MCP did not receive a readback preview: ok=%v length=%d err=%v", mcp.Ok, len(mcp.Content), err)
	}
	got, _, err := eng.CallAssistantLiveTool(ctx, sid, "live_test", tool.WebSearch, "search example", args)
	if err != nil || !got.Ok || got.Content != content {
		t.Fatalf("Live lost results before filtering: ok=%v length=%d err=%v", got.Ok, len(got.Content), err)
	}
}

func TestAssistantLiveToolsUseSessionScopeWithoutModel(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(t.TempDir()))
	defer runner.Close()
	eng, db := newDirectToolEngine(t, WithTools(runner), WithPlugins(directPluginSource{}))
	profile, err := db.OpenAssistant(ctx, "Puddy", "configured", "configured-model", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := profile.Assistant.SessionID
	defs, err := eng.AssistantLiveTools(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{tool.TimeGetCurrent, tool.WeatherGet, tool.AssistantTaskList, tool.AssistantMemory, tool.AssistantProject, tool.ScheduledTask, tool.MediaRead, tool.SessionRead} {
		if !tool.HasDefinition(defs, name) {
			t.Errorf("missing %s", name)
		}
	}
	for _, name := range []string{tool.CameraCapture, tool.DesktopScreenshot, tool.WebFetch, tool.AssistantRename, tool.FileWrite, tool.PluginLoad, tool.CommandRun, tool.SessionSend, tool.AssistantTaskDispatch} {
		if tool.HasDefinition(defs, name) {
			t.Errorf("unexpected %s", name)
		}
	}
	for _, c := range []struct{ name, args string }{
		{tool.AssistantMemory, `{"action":"save","content":"hello"}`},
		{tool.AssistantMemory, `{"action":"search","Action":"delete"}`},
		{tool.AssistantProject, `{"action":"create","name":"new"}`},
		{tool.ScheduledTask, `{"action":"run","taskID":"other"}`},
		{tool.ScheduledTask, `{"action":"delete_many","tasks":[{"taskID":"other","revision":1}]}`},
		{tool.MediaRead, `{"source":"file","path":"private"}`},
		{tool.HistoryGetMessage, `{"session_id":"other","message_id":"secret"}`},
		{tool.CommandRun, `{}`}, {tool.PluginLoad, `{"plugin_id":"capture"}`},
		{tool.WeatherGet, `{}`},
	} {
		if _, _, err := eng.CallAssistantLiveTool(ctx, sid, "live_test", c.name, "question", json.RawMessage(c.args)); !errors.Is(err, errLiveOperation) {
			t.Fatalf("%s %s allowed: %v", c.name, c.args, err)
		}
	}
	result, inspect, err := eng.CallAssistantLiveTool(ctx, sid, "live_test", tool.TimeGetCurrent, "What time is it?", json.RawMessage(`{"timezone":"UTC"}`))
	if err != nil || !result.Ok || inspect || !strings.Contains(result.Content, "UTC") {
		t.Fatalf("time: %+v %v", result, err)
	}
	msgs, err := db.ListMessages(ctx, sid, 30)
	if err != nil {
		t.Fatal(err)
	}
	users := 0
	for _, m := range msgs {
		if m.Role == store.RoleUser {
			users++
			if m.Text != "What time is it?" {
				t.Fatalf("unexpected user input %q", m.Text)
			}
		}
	}
	if users != 1 {
		t.Fatalf("got %d requests for one valid operation", users)
	}
}
