package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

type collaborationPlugins struct{ enabled atomic.Bool }

func (a *collaborationPlugins) ListDefinitions(context.Context) ([]*plugin.Definition, error) {
	defs := plugin.BuiltinDefinitions()
	for _, d := range defs {
		if d.ID == plugin.BuiltinSubagentID {
			d.Enabled = a.enabled.Load()
		}
	}
	return defs, nil
}
func (*collaborationPlugins) ReadSkill(_ context.Context, id, skill string) (*plugin.SkillDetail, error) {
	d, _ := plugin.ReadBuiltinSkill(id, skill)
	return d, nil
}

func newCollaborationEngine(t *testing.T, client provider.Client) (*Engine, *storetest.Store, *collaborationPlugins) {
	t.Helper()
	ctx := context.Background()
	st := storetest.New(t)
	plugins := &collaborationPlugins{}
	plugins.enabled.Store(true)
	if err := st.CreateSession(ctx, &store.Session{ID: "root", Title: "Root", Provider: client.Name(), Model: "model", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession, LoadedPluginIDs: []string{plugin.BuiltinSubagentID}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutProviderProfile(ctx, &store.ProviderProfile{ID: client.Name(), Protocol: "openai-compatible", BaseURL: "http://example.invalid", Models: []store.ProviderModel{{ID: "model"}}}); err != nil {
		t.Fatal(err)
	}
	eng := New(st, event.NewHub(), mapResolver{client.Name(): client}, st, WithPlugins(plugins))
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	return eng, st, plugins
}

func TestCollaborationAdmissionStopAndGate(t *testing.T) {
	ctx := context.Background()
	eng, st, plugins := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"waiting"}), mock.WithDelay(time.Minute)))
	root, err := eng.Submit(ctx, SubmitInput{SessionID: "root", ClientMessageID: "root_input", Text: "ROOT"})
	if err != nil {
		t.Fatal(err)
	}
	var children []*store.Session
	for _, id := range []string{"one", "two", "three"} {
		child, err := eng.dispatchChild(ctx, "root", root.TurnID, id, childDispatch{Title: id, Prompt: "CHILD"}, store.ModeWork)
		if err != nil {
			t.Fatal(err)
		}
		children = append(children, child)
	}
	replay, err := eng.dispatchChild(ctx, "root", root.TurnID, "one", childDispatch{Title: "replay", Prompt: "CHILD"}, store.ModeWork)
	if err != nil || replay.ID != children[0].ID {
		t.Fatalf("dispatch replay: %+v %v", replay, err)
	}
	running := 0
	for _, child := range children {
		if _, err := st.RunningTurn(ctx, child.ID); err == nil {
			running++
		}
	}
	if running != 3 {
		t.Fatalf("running children=%d", running)
	}
	if _, err := eng.dispatchChild(ctx, "root", root.TurnID, "four", childDispatch{Title: "four", Prompt: "CHILD"}, store.ModeWork); !errors.Is(err, store.ErrSubtaskLimit) {
		t.Fatalf("fourth dispatch: %v", err)
	}
	// Previously existing children can still receive work; the concurrency
	// cap remains independent of the new-child creation budget.
	if err := st.CreateChildSession(ctx, "root", &store.Session{ID: "existing", Provider: "mock", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.sendChild(ctx, "root", root.TurnID, "existing", "reuse", "CHILD"); err != nil {
		t.Fatal(err)
	}
	if queued, _ := st.HasQueuedInputs(ctx, "existing"); !queued {
		t.Fatal("reused fourth child should queue")
	}
	// Children do not even receive the recursive tool definitions.
	ids := []string{plugin.BuiltinSubagentID}
	if _, err := st.UpdateSession(ctx, children[0].ID, store.SessionUpdate{LoadedPluginIDs: &ids}); err != nil {
		t.Fatal(err)
	}
	defs, err := eng.toolDefinitions(ctx, children[0].ID, store.ModeWork)
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range defs {
		if tool.IsSubtaskTool(def.Name) {
			t.Fatal("recursive tools exposed")
		}
	}
	plugins.enabled.Store(false)
	if _, err := eng.dispatchChild(ctx, "root", root.TurnID, "disabled", childDispatch{Title: "disabled", Prompt: "CHILD"}, store.ModeWork); err == nil {
		t.Fatal("disabled App accepted dispatch")
	}
	if busy, err := eng.childrenBusy(ctx, "root"); err != nil || !busy {
		t.Fatal("disabling App cancelled accepted work")
	}
	if err := eng.StopCollaboration(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := eng.waitForChildren(waitCtx, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RunningTurn(ctx, "root"); err != nil {
		t.Fatal("stop collaboration cancelled main")
	}
	plugins.enabled.Store(true)
	if _, err := eng.dispatchChild(ctx, "root", root.TurnID, "late", childDispatch{Title: "late", Prompt: "CHILD"}, store.ModeWork); err == nil {
		t.Fatal("stop did not block late dispatch")
	}
	if err := eng.Cancel("root"); err != nil {
		t.Fatal(err)
	}
}

func TestCollaborationWakeUsesLatestRetry(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"integrated"})))
	if err := st.CreateChildSession(ctx, "root", &store.Session{ID: "child", Provider: "mock", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"root", "child"} {
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: id, TurnID: id + "_failed", ClientMessageID: id + "_input", UserMessageID: id + "_message", UserText: "work"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id + "_failed", Status: store.TurnFailed}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.BeginSystemTurn(ctx, store.BeginSystemTurnInput{SessionID: id, TurnID: id + "_retry", RetryOfTurnID: id + "_failed", ClientMessageID: id + "_retry_input", SystemMessageID: id + "_retry_message", Text: "retry"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id + "_retry", Status: store.TurnCompleted}); err != nil {
			t.Fatal(err)
		}
	}
	eng.wakeForChildResults("root")
	eng.Wait()
	page, err := st.ListTurnsPage(ctx, "root", "", 1)
	if err != nil || len(page.Turns) != 1 || page.Turns[0].ClientMessageID != "collaboration_wake_child_retry_" || page.Turns[0].Status != store.TurnCompleted {
		t.Fatalf("latest retry did not wake main: %+v %v", page, err)
	}
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: "child", ClientMessageID: "next", Text: "revise"}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	eng.childTurnFinished("child", store.TurnCompleted)
	eng.Wait()
	latest, _, err := st.LookupSubmission(ctx, "child", "next")
	if err != nil || latest == nil {
		t.Fatalf("missing second child result: %+v %v", latest, err)
	}
	page, err = st.ListTurnsPage(ctx, "root", "", 8)
	if err != nil || len(page.Turns) != 4 || page.Turns[3].ClientMessageID != "collaboration_wake_"+latest.ID+"_" || page.Turns[3].Status != store.TurnCompleted {
		t.Fatalf("second result did not wake the API parent exactly once: %+v %v", page, err)
	}
}

func TestAntigravityWakesOnceForEachChildResult(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	st := storetest.New(t)
	if err := st.CreateSession(ctx, &store.Session{ID: "root", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	eng := New(st, event.NewHub(), mapResolver{}, st, WithAttachmentHome(t.TempDir()))
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: "root", ClientMessageID: "start", Text: "coordinate"}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	children := []string{"first", "second"}
	for _, id := range children {
		if err := st.CreateChildSession(ctx, "root", &store.Session{ID: id, Provider: "mock", Model: "model"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: id, TurnID: id + "_turn", ClientMessageID: id + "_input", UserMessageID: id + "_message", UserText: "work"}); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range children {
		result := id + " result"
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id + "_turn", Status: store.TurnCompleted, AssistantParts: store.TextPart(result)}); err != nil {
			t.Fatal(err)
		}
		eng.childTurnFinished(id, store.TurnCompleted)
		eng.Wait()
		eng.childTurnFinished(id, store.TurnCompleted)
		eng.Wait()
		page, err := st.ListTurnsPage(ctx, "root", "", 10)
		if err != nil || len(page.Turns) != i+2 || page.Turns[i+1].Status != store.TurnCompleted {
			t.Fatalf("expected one completed result turn after %s: %+v, %v", id, page, err)
		}
		msg, err := st.GetMessage(ctx, "root", "collaboration_result_"+id+"_turn")
		if err != nil || msg.TurnID != page.Turns[i+1].ID || !strings.Contains(msg.Text, result) {
			t.Fatalf("parent did not receive %s: %+v, %v", id, msg, err)
		}
		var reply string
		for _, message := range page.Turns[i+1].Messages {
			if message.Role == store.RoleAssistant {
				reply += store.TextFromParts(message.Parts)
			}
		}
		if !strings.Contains(reply, result) {
			t.Fatalf("ACP parent did not see %q in its prompt: %s", result, reply)
		}
	}
}

func TestStandardACPSubsessionDispatch(t *testing.T) {
	eng, st, _ := newCollaborationEngine(t, mock.New())
	eng.attachmentHome = t.TempDir()
	custom := saveTestACP(t, st, buildLocalAgentFixture(t))
	parent := &resolvedModel{providerName: "mock", model: "model"}
	ctx := context.WithValue(context.Background(), parentTurnModelKey{}, parent)
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "request", UserMessageID: "input", UserText: "delegate"}); err != nil {
		t.Fatal(err)
	}
	args := childDispatch{Title: "Review", Prompt: "review", Provider: custom, Model: "pro"}
	for _, source := range []string{"desktop", remoteConversationSource} {
		parent.config.ConversationSource = source
		providers, err := eng.childModelChoices(ctx, "root", "*")
		if err != nil || !slices.Contains(providers, custom) {
			t.Fatalf("%s custom ACP missing: %v %v", source, providers, err)
		}
		child, err := eng.dispatchChild(ctx, "root", "parent", "custom_"+source, args, store.ModeWork)
		if err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		page, err := st.ListTurnsPage(ctx, child.ID, "", 1)
		if err != nil || len(page.Turns) != 1 || page.Turns[0].Status != store.TurnCompleted || page.Turns[0].Provider != custom || page.Turns[0].Model != "pro" {
			t.Fatalf("%s custom ACP child turn: %+v %v", source, page, err)
		}
	}
	// A raw remote source has not been admitted as a paired conversation.
	parent.config.ConversationSource = "remote"
	providers, err := eng.childModelChoices(ctx, "root", "*")
	if err != nil || slices.Contains(providers, custom) {
		t.Fatalf("unexpected remote child choices: %v %v", providers, err)
	}
	if err := eng.validateChildSelection(ctx, "root", args); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("remote child selection: %v", err)
	}
}

func TestAntigravitySubsessionDispatchAndManualSelection(t *testing.T) {
	eng, st, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"finished"})))
	eng.attachmentHome = t.TempDir()
	configureTestAgy(t, st)
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	parent := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	ctx := context.WithValue(context.Background(), parentTurnModelKey{}, parent)
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "request", UserMessageID: "input", UserText: "delegate"}); err != nil {
		t.Fatal(err)
	}
	providers, err := eng.childModelChoices(ctx, "root", "*")
	if err != nil || !slices.Contains(providers, "mock") || !slices.Contains(providers, acp.Provider) {
		t.Fatalf("delegation choices: %v %v", providers, err)
	}
	args := childDispatch{Title: "Review", Prompt: "review", Provider: acp.Provider, Model: "flash"}
	explicit, err := eng.dispatchChild(ctx, "root", "parent", "explicit", args, store.ModeWork)
	if err != nil || explicit.Provider != acp.Provider || explicit.Model != "flash" {
		t.Fatalf("explicit Antigravity dispatch: %+v %v", explicit, err)
	}
	eng.Wait()
	if err := st.DeleteProviderProfile(ctx, "mock"); err != nil {
		t.Fatal(err)
	}
	args.Provider, args.Model = "", ""
	child, err := eng.dispatchChild(ctx, "root", "parent", "implicit", args, store.ModeWork)
	if err != nil || child.Provider != acp.Provider || child.Model != "flash" {
		t.Fatalf("inherit Antigravity without an API model: %+v %v", child, err)
	}
	eng.Wait()
	for _, target := range []*store.Session{explicit, child} {
		page, err := st.ListTurnsPage(ctx, target.ID, "", 1)
		if err != nil || len(page.Turns) != 1 || page.Turns[0].Status != store.TurnCompleted || page.Turns[0].Provider != acp.Provider {
			t.Fatalf("Antigravity child turn: %+v %v", page, err)
		}
	}
	if _, err := eng.collectChildResults(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.sendChild(ctx, "root", "parent", child.ID, "send", "follow up"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	page, err := st.ListTurnsPage(ctx, child.ID, "", 1)
	if err != nil || len(page.Turns) != 1 || page.Turns[0].ClientMessageID != "send" || page.Turns[0].Status != store.TurnCompleted {
		t.Fatalf("follow-up: %+v %v", page, err)
	}
	if _, err := eng.collectChildResults(ctx, "root"); err != nil {
		t.Fatal(err)
	}
	prompt := "new task"
	reset, err := eng.resetSubagent(ctx, "root", "parent", "reset-send", child.ID, page.Turns[0].ID, &prompt, store.ModeWork)
	if err != nil || !reset.Queued {
		t.Fatalf("reset-and-send to Antigravity: %+v %v", reset, err)
	}
	eng.Wait()
	page, err = st.ListTurnsPage(ctx, child.ID, "", 1)
	if err != nil || len(page.Turns) != 1 || page.Turns[0].Provider != acp.Provider || page.Turns[0].Status != store.TurnCompleted || page.Turns[0].ClientMessageID != reset.ClientMessageID {
		t.Fatalf("reset turn: %+v %v", page, err)
	}
}

func TestAntigravityRecoversDelegatedAndHumanQueuedMessages(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	if err := st.CreateSession(ctx, &store.Session{ID: "root", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "user", UserMessageID: "input", UserText: "review"}); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	config, err := json.Marshal(provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop", CWD: cwd}})
	if err != nil {
		t.Fatal(err)
	}
	queued := store.QueueInputInput{SessionID: "child", ClientMessageID: "dispatch_parent_old", Text: "old dispatch", Provider: acp.Provider, Model: "flash", Mode: store.ModeWork, ModelConfig: config}
	_, err = st.DispatchChild(ctx, store.DispatchChildInput{ParentSessionID: "root", ParentTurnID: "parent", CallID: "old", Child: &store.Session{ID: "child", Provider: acp.Provider, Model: "flash"}, Input: queued})
	if err != nil {
		t.Fatal(err)
	}
	queued.ClientMessageID, queued.Text = "collaboration_parent_followup", "old follow-up"
	if _, err := st.QueueChildInput(ctx, "root", "parent", queued); err != nil {
		t.Fatal(err)
	}
	queued.ClientMessageID, queued.Text = "dispatch_user_note", "human follow-up"
	if _, err := st.QueueInput(ctx, queued); err != nil {
		t.Fatal(err)
	}
	eng := New(st, event.NewHub(), mapResolver{}, st, WithAttachmentHome(cwd))
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	if err := eng.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	page, err := st.ListTurnsPage(ctx, "child", "", 10)
	if err != nil || len(page.Turns) != 3 {
		t.Fatalf("recovered turns: %+v %v", page, err)
	}
	for i, id := range []string{"dispatch_parent_old", "collaboration_parent_followup", queued.ClientMessageID} {
		turn := page.Turns[i]
		if turn.ClientMessageID != id || turn.Provider != acp.Provider || turn.Status != store.TurnCompleted {
			t.Fatalf("recovered %s: %+v", id, turn)
		}
	}
}

type collaborationClient struct {
	plugins  *collaborationPlugins
	mu       sync.Mutex
	requests []provider.Request
}

func (*collaborationClient) Name() string { return "collaboration-test" }
func (c *collaborationClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	raw, _ := json.Marshal(req.Messages)
	body := string(raw)
	c.mu.Lock()
	c.requests = append(c.requests, req)
	c.mu.Unlock()
	if !strings.Contains(body, "ROOT") {
		c.plugins.enabled.Store(false)
		return mock.New(mock.WithScript([]string{"child result"}), mock.WithDelay(20*time.Millisecond)).Stream(ctx, req)
	}
	out := make(chan provider.Chunk, 2)
	if !strings.Contains(body, tool.SubtaskDispatch) {
		out <- provider.Chunk{Tool: &provider.ToolCallChunk{Index: 0, CallID: "dispatch", Name: tool.SubtaskDispatch, ArgsDelta: `{"title":"Research","prompt":"CHILD"}`}}
		out <- provider.Chunk{Done: true, Finish: provider.FinishToolCalls}
	} else {
		text := "awaiting child"
		if strings.Contains(body, "child result") {
			text = "integrated child result"
		}
		out <- provider.Chunk{Delta: text}
		out <- provider.Chunk{Done: true, Finish: provider.FinishStop}
	}
	close(out)
	return out, nil
}

func TestCollaborationCollectsWithoutEnabledPluginAndAcceptsChildFollowup(t *testing.T) {
	client := &collaborationClient{}
	eng, st, plugins := newCollaborationEngine(t, client)
	client.plugins = plugins
	ctx := context.Background()
	main, err := eng.Submit(ctx, SubmitInput{SessionID: "root", ClientMessageID: "input", Text: "ROOT"})
	if err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	turn, err := st.GetConversationTurn(ctx, "root", main.TurnID)
	if err != nil || turn.Status != store.TurnCompleted {
		t.Fatalf("main: %+v %v", turn, err)
	}
	children, err := st.ListChildSessions(ctx, "root")
	if err != nil || len(children) != 1 {
		t.Fatalf("children: %v %v", children, err)
	}
	messages, err := st.ListMessages(ctx, "root", 0)
	if err != nil {
		t.Fatal(err)
	}
	results := 0
	integrated := false
	for _, msg := range messages {
		if msg.Kind == "collaboration_result" {
			results++
		}
		if msg.Role == store.RoleAssistant && strings.Contains(msg.Text, "integrated child result") {
			integrated = true
		}
	}
	if results != 1 || !integrated {
		t.Fatalf("results=%d integrated=%v", results, integrated)
	}
	if plugins.enabled.Load() {
		t.Fatal("test did not disable App")
	}
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: children[0].ID, ClientMessageID: "followup", Text: "revise CHILD"}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	messages, _ = st.ListMessages(ctx, "root", 0)
	results = 0
	for _, msg := range messages {
		if msg.Kind == "collaboration_result" {
			results++
		}
	}
	if results != 2 {
		t.Fatalf("updated result not delivered exactly once: %d", results)
	}
}

func TestCollaborationResourceWaitIsCancellable(t *testing.T) {
	eng, _, _ := newCollaborationEngine(t, mock.New())
	call := tool.Call{SessionID: "root", Name: tool.CommandRun, Args: json.RawMessage(`{"scope":"project","command":"touch file"}`), ProjectDirs: []string{t.TempDir()}}
	release, err := eng.acquireToolResources(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	call.SessionID = "peer" // A different session must still serialize writes to the same project.
	if second, err := eng.acquireToolResources(ctx, call); err == nil {
		second()
		t.Fatal("overlapping mutation acquired resource")
	}
	release()
	second, err := eng.acquireToolResources(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	second()
}

func TestCollaborationBackgroundProcessAllowsProjectWork(t *testing.T) {
	eng, _, _ := newCollaborationEngine(t, mock.New())
	root := t.TempDir()
	eng.attachmentHome = t.TempDir()
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(eng.attachmentHome))
	eng.tools = runner
	t.Cleanup(func() { _ = runner.Close() })
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := tool.Call{SessionID: "root", TurnID: "background_turn", CallID: "background_call", Name: tool.CommandRun, Mode: store.ModeCode, ProjectDirs: []string{root}, CommandSandbox: tool.CommandSandboxBypass}
	call.Args, _ = json.Marshal(map[string]any{"scope": "project", "command": collaborationCommandHelper(t, "background"), "background": true})
	started := collaborationResourceCall(t, eng, call)
	var process struct {
		ProcessID string `json:"processID"`
		Running   bool   `json:"running"`
	}
	if err := json.Unmarshal([]byte(started.Content), &process); err != nil || !started.Ok || !process.Running || process.ProcessID == "" {
		t.Fatalf("background start: %s (%v)", started.Content, err)
	}
	poll := call
	poll.Name, poll.CallID = tool.CommandSession, "background_ready"
	poll.Args, _ = json.Marshal(map[string]any{"action": "poll", "process_id": process.ProcessID, "wait_ms": 5000})
	if result := collaborationResourceCall(t, eng, poll); !result.Ok || !strings.Contains(result.Content, "ready") {
		t.Fatalf("background helper was not ready: %s", result.Content)
	}
	for _, sessionID := range []string{"root", "peer"} {
		patch := call
		patch.SessionID, patch.TurnID, patch.CallID, patch.Name = sessionID, sessionID+"_edit", sessionID+"_patch", tool.FilePatch
		old, next := "before", "root edit"
		if sessionID == "peer" {
			old, next = "root edit", "peer edit"
		}
		patch.Args, _ = json.Marshal(map[string]any{"scope": "project", "files": []map[string]any{{"path": "notes.txt", "action": "edit", "hunks": []map[string]any{{"old_lines": []string{old}, "new_lines": []string{next}}}}}})
		if _, err := runner.ApprovalDetails(context.Background(), patch); err != nil {
			t.Fatalf("prepare %s edit: %v", sessionID, err)
		}
		if result := collaborationResourceCall(t, eng, patch); !result.Ok {
			t.Fatalf("%s edit while background process is running: %s", sessionID, result.Content)
		}
		if content, err := os.ReadFile(filepath.Join(root, "notes.txt")); err != nil || string(content) != next+"\n" {
			t.Fatalf("%s edit was not applied: %q (%v)", sessionID, content, err)
		}
	}
	check := call
	check.CallID = "background_check"
	check.Args = json.RawMessage(`{"scope":"project","command":"echo checked","yield_ms":5000}`)
	result := collaborationResourceCall(t, eng, check)
	var checked struct {
		ExitCode *int   `json:"exitCode"`
		Stdout   string `json:"stdout"`
	}
	if err := json.Unmarshal([]byte(result.Content), &checked); err != nil || !result.Ok || checked.ExitCode == nil || *checked.ExitCode != 0 || strings.TrimSpace(checked.Stdout) != "checked" {
		t.Fatalf("command did not complete while background process is running: %s (%v)", result.Content, err)
	}
	scratch, err := runner.SessionScratch(call.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	previewPath := filepath.Join(scratch, "preview.txt")
	if err := os.WriteFile(previewPath, []byte("preview ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := call
	read.Name, read.CallID = tool.FileSlice, "background_preview"
	read.Args, _ = json.Marshal(map[string]any{"scope": "temp", "path": "preview.txt"})
	if result := collaborationResourceCall(t, eng, read); !result.Ok || !strings.Contains(result.Content, "preview ready") {
		t.Fatalf("read preview while background process is running: %s", result.Content)
	}
	processes := eng.CommandProcesses(call.SessionID, tool.ExplicitBackgroundProcesses)
	if len(processes) != 1 || processes[0].ProcessID != process.ProcessID || !processes[0].Running {
		t.Fatalf("follow-up work stopped the background process: %+v", processes)
	}
	workspace := call
	workspace.Name, workspace.CallID = tool.FileDelete, "background_workspace"
	workspace.Args = json.RawMessage(`{"scope":"temp","path":".","recursive":true}`)
	if result := collaborationResourceCall(t, eng, workspace); result.Ok {
		t.Fatalf("cleanup must reject the active background process: %s", result.Content)
	}
	if content, err := os.ReadFile(previewPath); err != nil || string(content) != "preview ready" {
		t.Fatalf("rejected cleanup removed the preview: %q (%v)", content, err)
	}
	stop := poll
	stop.CallID = "background_stop"
	stop.Args, _ = json.Marshal(map[string]any{"action": "stop", "process_id": process.ProcessID})
	if result := collaborationResourceCall(t, eng, stop); !result.Ok {
		t.Fatalf("stop background process: %s", result.Content)
	}
	runner.CloseSession(call.SessionID)
	if _, err := os.Stat(previewPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scratch file survived cleanup: %v", err)
	}
}

func TestCollaborationYieldedForegroundRetainsProjectLease(t *testing.T) {
	eng, _, _ := newCollaborationEngine(t, mock.New())
	root := t.TempDir()
	runner := tool.NewBuiltinRunner()
	eng.tools = runner
	t.Cleanup(func() { _ = runner.Close() })
	path, gate := filepath.Join(root, "notes.txt"), filepath.Join(root, "continue")
	if err := os.WriteFile(path, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	call := tool.Call{SessionID: "root", TurnID: "foreground_turn", CallID: "foreground_call", Name: tool.CommandRun, Mode: store.ModeCode, ProjectDirs: []string{root}, CommandSandbox: tool.CommandSandboxBypass}
	call.Args, _ = json.Marshal(map[string]any{"scope": "project", "command": collaborationCommandHelper(t, "foreground", gate, path), "yield_ms": 0, "mutation_paths": []string{path}})
	started := eng.callTrackedTool(ctx, call.SessionID, call.TurnID, store.ModeCode, call)
	var process struct {
		ProcessID string `json:"processID"`
		Yielded   bool   `json:"yielded"`
	}
	if err := json.Unmarshal([]byte(started.Content), &process); err != nil || !started.Ok || !process.Yielded || process.ProcessID == "" {
		t.Fatalf("foreground command did not yield: %s (%v)", started.Content, err)
	}
	patch := call
	patch.SessionID, patch.TurnID, patch.CallID, patch.Name = "peer", "peer_turn", "peer_patch", tool.FilePatch
	patch.Args = json.RawMessage(`{"scope":"project","files":[{"path":"notes.txt","action":"edit","hunks":[{"old_lines":["before"],"new_lines":["blocked"]}]}]}`)
	if _, err := runner.ApprovalDetails(ctx, patch); err != nil {
		t.Fatalf("prepare competing edit: %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	blocked := eng.callTrackedTool(waitCtx, patch.SessionID, patch.TurnID, store.ModeCode, patch)
	waitCancel()
	if blocked.Ok || !strings.Contains(blocked.Content, context.DeadlineExceeded.Error()) {
		t.Fatalf("another session reached the file before foreground completion: %s", blocked.Content)
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "before\n" {
		t.Fatalf("pending foreground mutation changed early: %q (%v)", content, err)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	poll := call
	poll.Name, poll.CallID = tool.CommandSession, "foreground_poll"
	var offset int64
	for {
		poll.Args, _ = json.Marshal(map[string]any{"action": "poll", "process_id": process.ProcessID, "offset": offset, "wait_ms": 5000})
		result := eng.callTrackedTool(ctx, poll.SessionID, poll.TurnID, store.ModeCode, poll)
		var state struct {
			Running    bool  `json:"running"`
			NextOffset int64 `json:"nextOffset"`
			ExitCode   *int  `json:"exitCode"`
		}
		if err := json.Unmarshal([]byte(result.Content), &state); err != nil || !result.Ok || ctx.Err() != nil {
			t.Fatalf("foreground completion: %s (%v, %v)", result.Content, err, ctx.Err())
		}
		offset = state.NextOffset
		if !state.Running {
			if state.ExitCode == nil || *state.ExitCode != 0 {
				t.Fatalf("foreground command failed: %s", result.Content)
			}
			break
		}
	}
	changes, err := eng.turnFiles.Finish(call.TurnID)
	if err != nil || len(changes) != 1 || changes[0].OldContent != "before\n" || changes[0].NewContent != "command\n" || changes[0].Origin != store.FileChangeOriginCommandObserved {
		t.Fatalf("yielded foreground mutation baseline was not completed: %+v (%v)", changes, err)
	}
	patch.Args = json.RawMessage(`{"scope":"project","files":[{"path":"notes.txt","action":"edit","hunks":[{"old_lines":["command"],"new_lines":["after"]}]}]}`)
	if _, err := runner.ApprovalDetails(ctx, patch); err != nil {
		t.Fatalf("prepare edit after foreground completion: %v", err)
	}
	if result := collaborationResourceCall(t, eng, patch); !result.Ok {
		t.Fatalf("project lease was not released after foreground completion: %s", result.Content)
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "after\n" {
		t.Fatalf("following edit was not applied: %q (%v)", content, err)
	}
}

func collaborationResourceCall(t *testing.T, eng *Engine, call tool.Call) tool.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := eng.callTrackedTool(ctx, call.SessionID, call.TurnID, store.ModeCode, call)
	if ctx.Err() != nil {
		t.Fatalf("%s did not complete while the managed process was running: %v", call.Name, ctx.Err())
	}
	return result
}

func collaborationCommandHelper(t *testing.T, args ...string) string {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{executable, "-test.run=^TestCollaborationCommandHelperProcess$", "--"}, args...)
	escapedQuote := "'\\''"
	if runtime.GOOS == "windows" {
		escapedQuote = "''"
	}
	for i, arg := range argv {
		argv[i] = "'" + strings.ReplaceAll(arg, "'", escapedQuote) + "'"
	}
	command := strings.Join(argv, " ")
	if runtime.GOOS == "windows" {
		command = "& " + command
	}
	return command
}

func TestCollaborationCommandHelperProcess(t *testing.T) {
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		return
	}
	switch args[0] {
	case "background":
		_, _ = os.Stdout.WriteString("ready\n")
		time.Sleep(time.Minute)
	case "foreground":
		if len(args) != 3 {
			os.Exit(2)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(args[1]); err == nil {
				break
			}
			if time.Now().After(deadline) {
				os.Exit(3)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := os.WriteFile(args[2], []byte("command\n"), 0o600); err != nil {
			os.Exit(4)
		}
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func TestCollaborationDispatchSelectsAndRetainsModel(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"finished"})))
	profile, err := st.GetProviderProfile(ctx, "mock")
	if err != nil {
		t.Fatal(err)
	}
	profile.Models = append(profile.Models, store.ProviderModel{ID: "reviewer"})
	if err := st.PutProviderProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	_, err = st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "task", UserMessageID: "user-task", UserText: "delegate"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(id, name, args string) tool.Result {
		return eng.executeAllowedTool(ctx, "root", "parent", store.ModeWork, tool.Call{CallID: id, Name: name, Args: json.RawMessage(args)})
	}
	for _, args := range []string{
		`{"model":"reviewer"}`, `{"provider":"mock"}`, `{"model":"missing","provider":"mock"}`, `{"model":"model","provider":"missing"}`,
		`{"model":"fixture-model","provider":"local_agent:codex"}`,
	} {
		args = `{"title":"work","prompt":"task",` + args[1:]
		if res := call("rejected", tool.SubtaskDispatch, args); res.Ok {
			t.Fatalf("accepted %s: %s", args, res.Content)
		}
	}
	children, err := st.ListChildSessions(ctx, "root")
	if err != nil || len(children) != 0 {
		t.Fatalf("failed selection created a child: %v %v", children, err)
	}
	discovery := call("models", tool.SubtaskList, `{"model_provider":"mock"}`)
	if !discovery.Ok || !strings.Contains(discovery.Content, `"reviewer"`) {
		t.Fatal(discovery.Content)
	}
	var selectedID string
	for _, choice := range []struct{ name, fields, model string }{{"inherited", "", "model"}, {"selected", `,"provider":"mock","model":"reviewer"`, "reviewer"}} {
		result := call(choice.name, tool.SubtaskDispatch, `{"title":"child","prompt":"task"`+choice.fields+`}`)
		var child store.Session
		if !result.Ok || json.Unmarshal([]byte(result.Content), &child) != nil || child.Model != choice.model {
			t.Fatalf("%s: %s", choice.name, result.Content)
		}
		if choice.name == "selected" {
			selectedID = child.ID
		}
		eng.Wait()
		send := call(choice.name+"-send", tool.SubtaskSend, `{"session_id":"`+child.ID+`","prompt":"follow up"}`)
		if !send.Ok {
			t.Fatal(send.Content)
		}
		eng.Wait()
		page, err := st.ListTurnsPage(ctx, child.ID, "", 3)
		if err != nil || len(page.Turns) != 2 {
			t.Fatalf("child turns: %+v %v", page, err)
		}
		for _, turn := range page.Turns {
			if turn.Provider != "mock" || turn.Model != choice.model || turn.Status != store.TurnCompleted {
				t.Fatalf("wrong child turn: %+v", turn)
			}
		}
	}
	available := profile.Models
	profile.Models = available[:1]
	if err := st.PutProviderProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := eng.sendChild(ctx, "root", "parent", selectedID, "retry-follow-up", "continue review"); !errors.Is(err, ErrProviderConfig) {
			t.Fatalf("retry with removed model: %v", err)
		}
		saved, err := st.GetSession(ctx, selectedID)
		if err != nil || saved.Provider != "mock" || saved.Model != "reviewer" {
			t.Fatalf("failed send changed model: %+v %v", saved, err)
		}
		if _, err := eng.resolveModel(ctx, saved); !errors.Is(err, ErrProviderConfig) {
			t.Fatalf("session-wide lookup accepted missing model: %v", err)
		}
		if _, err := eng.Submit(ctx, SubmitInput{SessionID: selectedID, ClientMessageID: "desktop-follow-up", Text: "continue"}); !errors.Is(err, ErrProviderConfig) {
			t.Fatalf("direct submit accepted missing model: %v", err)
		}
	}
	profile.Models = available
	if err := st.PutProviderProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.sendChild(ctx, "root", "parent", selectedID, "retry-follow-up", "continue review"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	page, err := st.ListTurnsPage(ctx, selectedID, "", 10)
	if err != nil || len(page.Turns) != 3 || page.Turns[2].Model != "reviewer" || page.Turns[2].Status != store.TurnCompleted {
		t.Fatalf("restored model did not resume the original child: %+v %v", page, err)
	}
}

func TestCodexBackgroundSubsessionDispatch(t *testing.T) {
	for _, source := range []string{scheduledTaskSource, assistantResultSource} {
		t.Run(source, func(t *testing.T) {
			eng, st, _ := newCollaborationEngine(t, mock.New())
			eng.attachmentHome, eng.codexAccounts, _ = newCodexFixtureAccounts(t)
			account := "work"
			parent := &resolvedModel{providerName: codexaccount.Provider, model: "work-model", config: provider.ModelConfig{
				LocalAgent: &provider.LocalAgentConfig{Source: source, AccountID: account},
			}}
			if err := parent.refreshConfigJSON(); err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(context.Background(), parentTurnModelKey{}, parent)
			if _, err := st.UpdateSession(ctx, "root", store.SessionUpdate{Provider: &parent.providerName, Model: &parent.model, CodexAccountID: &account}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "request", UserMessageID: "input", UserText: "delegate", Provider: parent.providerName, Model: parent.model, ModelConfig: parent.configJSON}); err != nil {
				t.Fatal(err)
			}
			child, err := eng.dispatchChild(ctx, "root", "parent", "dispatch", childDispatch{Title: "review", Prompt: "account probe"}, store.ModeWork)
			if err != nil {
				t.Fatal(err)
			}
			eng.Wait()
			if ok, err := eng.CheckCodexChildDispatch(ctx, child.ID, account); !ok || err != nil || child.CodexAccountID != account {
				t.Fatalf("original account cannot continue: %+v %v", child, err)
			}
			if _, err := eng.CheckCodexChildDispatch(ctx, child.ID, "original"); !errors.Is(err, codexaccount.ErrAccountChanged) {
				t.Fatalf("changed account accepted: %v", err)
			}
			page, err := st.ListTurnsPage(ctx, child.ID, "", 5)
			if err != nil || len(page.Turns) != 1 || page.Turns[0].Status != store.TurnCompleted {
				t.Fatalf("Codex child: %+v %v", page, err)
			}
			if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "parent", Status: store.TurnCompleted}); err != nil {
				t.Fatal(err)
			}
			eng.childTurnFinished("root", store.TurnCompleted)
			eng.Wait()
			msg, err := st.GetMessage(ctx, "root", "collaboration_result_"+page.Turns[0].ID)
			if err != nil || !strings.Contains(msg.Text, "work=true") {
				t.Fatalf("parent missed result from work account: %+v %v", msg, err)
			}
		})
	}
}

func TestInheritedCodexDispatchPinsParentAccount(t *testing.T) {
	eng, st, _ := newCollaborationEngine(t, mock.New())
	// "other" is signed out while the active account "original" is usable.
	_, eng.codexAccounts, _ = newCodexFixtureAccounts(t)
	parent := &resolvedModel{providerName: codexaccount.Provider, model: "original-model", config: provider.ModelConfig{
		LocalAgent: &provider.LocalAgentConfig{Source: "desktop", AccountID: "other"},
	}}
	ctx := context.WithValue(context.Background(), parentTurnModelKey{}, parent)
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "request", UserMessageID: "input", UserText: "delegate"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.dispatchChild(ctx, "root", "parent", "dispatch", childDispatch{Title: "review", Prompt: "review changes"}, store.ModeWork); !errors.Is(err, codexaccount.ErrSignedOut) {
		t.Fatalf("expected signed-out parent to stop inherited dispatch, got %v", err)
	}
	if children, err := st.ListChildSessions(ctx, "root"); err != nil || len(children) != 0 {
		t.Fatalf("rejected dispatch created children: %+v %v", children, err)
	}
}
