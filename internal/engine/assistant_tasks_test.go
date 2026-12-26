package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/codexruntime"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

type assignmentClient struct {
	mu                sync.Mutex
	assistantRequests []provider.Request
	workerRequests    []provider.Request
	releases          [2]chan struct{}
	taskID            string
}

func TestAssistantDelegatesToAntigravityAndReceivesResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(WithRequestSource(context.Background(), "desktop"), 30*time.Second)
	defer cancel()
	eng, db, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"API_WORK_RESULT"})))
	eng.attachmentHome = t.TempDir()
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	p, err := db.OpenAssistant(ctx, "Puddy", acp.Provider, "flash", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := p.Assistant.SessionID
	parent := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	ctx = context.WithValue(ctx, parentTurnModelKey{}, parent)
	if err := parent.refreshConfigJSON(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "assign", ClientMessageID: "user", UserMessageID: "input", Provider: acp.Provider, Model: "flash", ModelConfig: parent.configJSON, UserText: "assign work"}); err != nil {
		t.Fatal(err)
	}
	call := func(id, name string, args map[string]string) tool.Result {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return eng.executeAssistantTask(ctx, sid, "assign", tool.Call{CallID: id, Name: name, Args: raw})
	}
	if err := db.CreateSession(ctx, &store.Session{ID: "agy-target", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	checkWorker := func(result tool.Result) store.AssistantTaskRun {
		t.Helper()
		var run store.AssistantTaskRun
		if !result.Ok || json.Unmarshal([]byte(result.Content), &run) != nil {
			t.Fatalf("assignment: %+v", result)
		}
		eng.Wait()
		turn, _, err := db.LookupSubmission(ctx, run.SessionID, run.ClientMessageID)
		if err != nil || turn == nil || turn.Status != store.TurnCompleted || turn.Provider != acp.Provider || turn.Model != "flash" {
			t.Fatalf("Antigravity worker: %+v %v", turn, err)
		}
		return run
	}
	result := call("explicit", tool.AssistantTaskDispatch, map[string]string{"session_id": "agy-target", "title": "Existing worker", "prompt": "review existing"})
	if existing := checkWorker(result); existing.SessionID != "agy-target" {
		t.Fatalf("wrong target: %+v", existing)
	}
	// Selecting a model for the next user message must not change work dispatched by this turn.
	nextProvider, nextModel := "mock", "model"
	if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{Provider: &nextProvider, Model: &nextModel}); err != nil {
		t.Fatal(err)
	}
	created := checkWorker(call("new", tool.AssistantTaskDispatch, map[string]string{"title": "Antigravity worker", "prompt": "review new"}))
	worker, err := db.GetSession(ctx, created.SessionID)
	if err != nil || worker.Provider != acp.Provider || worker.Model != "flash" {
		t.Fatalf("new work session: %+v %v", worker, err)
	}
	checkWorker(call("send", tool.AssistantTaskSend, map[string]string{"task_id": created.TaskID, "prompt": "AGY_FOLLOWUP_RESULT"}))
	if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{Provider: &parent.providerName, Model: &parent.model}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "assign", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	eng.wakeForAssistantTasks()
	eng.Wait()
	page, err := db.ListTurnsPage(ctx, sid, "", 3)
	if err != nil || len(page.Turns) != 2 || page.Turns[1].Status != store.TurnCompleted || page.Turns[1].Provider != acp.Provider {
		t.Fatalf("automatic work result: %+v %v", page, err)
	}
	wake, _, err := db.LookupSubmission(ctx, sid, page.Turns[1].ClientMessageID)
	if err != nil || wake == nil {
		t.Fatalf("missing result turn: %v", err)
	}
	var config provider.ModelConfig
	if err := json.Unmarshal(wake.ModelConfig, &config); err != nil {
		t.Fatal(err)
	}
	wakeCtx := context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: wake.Provider, config: config})
	if _, err := eng.childLocalContext(wakeCtx, sid, acp.Provider); err != nil {
		t.Fatalf("Antigravity cannot follow up on the assignment: %v", err)
	}
	if _, err := eng.childModelChoices(wakeCtx, sid, codexaccount.Provider); !errors.Is(err, codexaccount.ErrNotInstalled) {
		t.Fatalf("result turn ignored missing Codex installation: %v", err)
	}
	for _, m := range page.Turns[1].Messages {
		if m.Role == store.RoleAssistant && strings.Contains(m.Text, "AGY_FOLLOWUP_RESULT") {
			return
		}
	}
	t.Fatal("Antigravity did not receive the assigned work result")
}

func TestAssistantTaskReturnsAfterSwitchingFromAPIToAntigravity(t *testing.T) {
	for _, source := range []string{"desktop", remoteConversationSource} {
		t.Run(source, func(t *testing.T) {
			ctx := WithRequestSource(context.Background(), "desktop")
			eng, db, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"API_WORK_RESULT"})))
			eng.attachmentHome = t.TempDir()
			eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
			p, err := db.OpenAssistant(ctx, "Puddy", "mock", "model", store.AssistantAppearance{"version": 1})
			if err != nil {
				t.Fatal(err)
			}
			sid := p.Assistant.SessionID
			if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "assign", ClientMessageID: "user", UserMessageID: "input", Provider: "mock", Model: "model", ModelConfig: mustJSON(provider.ModelConfig{ConversationSource: source}), UserText: "assign work"}); err != nil {
				t.Fatal(err)
			}
			ctx = context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: "mock", model: "model", config: provider.ModelConfig{ConversationSource: source}})
			result := eng.executeAssistantTask(ctx, sid, "assign", tool.Call{CallID: "new", Name: tool.AssistantTaskDispatch, Args: json.RawMessage(`{"title":"Review","prompt":"review"}`)})
			if !result.Ok {
				t.Fatal(result.Content)
			}
			eng.Wait()
			agy, model := acp.Provider, "flash"
			if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{Provider: &agy, Model: &model}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "assign", Status: store.TurnCompleted}); err != nil {
				t.Fatal(err)
			}
			eng.wakeForAssistantTasks()
			eng.Wait()
			page, err := db.ListTurnsPage(ctx, sid, "", 3)
			if err != nil || len(page.Turns) != 2 {
				t.Fatalf("expected the returned work to start one more turn: %+v %v", page, err)
			}
			wake := page.Turns[1]
			if wake.Provider != agy || wake.Model != model || wake.Status != store.TurnCompleted {
				t.Fatalf("work result went to the wrong model: %+v", wake)
			}
			accepted, _, err := db.LookupSubmission(ctx, sid, wake.ClientMessageID)
			if err != nil || accepted == nil {
				t.Fatal("missing accepted result turn", err)
			}
			var config provider.ModelConfig
			if err := json.Unmarshal(accepted.ModelConfig, &config); err != nil {
				t.Fatal(err)
			}
			if config.LocalAgent == nil || config.LocalAgent.Source != assistantResultSource {
				t.Fatal("result wake changed local-agent admission", config)
			}
			if source == remoteConversationSource && config.ConversationSource != source {
				t.Fatal("provider switch lost remote scope", config)
			}
			wakeCtx := context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: agy, config: config})
			defs, err := eng.ToolDefinitions(wakeCtx, sid, store.ModeChat)
			if err != nil {
				t.Fatal(err)
			}
			if tool.HasDefinition(defs, tool.SessionRead) != (source == "desktop") {
				t.Fatal("provider switch changed collaboration scope", source, defs)
			}
			for _, m := range wake.Messages {
				if m.Role == store.RoleAssistant && strings.Contains(m.Text, "API_WORK_RESULT") {
					return
				}
			}
			t.Fatal("Antigravity did not receive the existing work result after the switch")
		})
	}
}

func newCodexFixtureAccounts(t *testing.T) (string, *codexaccount.Service, func(string)) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("CODEX_SQLITE_HOME", filepath.Join(home, ".codex"))
	exe := "codex"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if output, err := exec.Command("go", "build", "-o", filepath.Join(bin, exe), "./testdata/codex").CombinedOutput(); err != nil {
		t.Fatalf("fixture: %s %v", output, err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cipher := credentialtest.Cipher{}
	creds := credentialstore.NewScoped(home, "codex", cipher)
	payload, _ := json.Marshal(map[string]any{"access_token": "fixture-active-account", "deadline": time.Now().Add(time.Hour)})
	ref, err := creds.Write("original", payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	workToken, _ := json.Marshal(map[string]any{"access_token": "fixture-work-account", "deadline": time.Now().Add(time.Hour)})
	workRef, err := creds.Write("work", workToken)
	if err != nil {
		t.Fatal(err)
	}
	setAccount := func(active string) {
		t.Helper()
		data, _ := json.Marshal(map[string]any{"active": active, "accounts": []any{
			map[string]any{"id": "original", "ref": ref, "planEnabled": true},
			map[string]any{"id": "work", "ref": workRef, "planEnabled": true},
			map[string]string{"id": "other"},
		}})
		if err := os.WriteFile(filepath.Join(home, "config", "codex-accounts.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	setAccount("original")
	return home, codexaccount.New(home, cipher), setAccount
}

func newCodexFixtureEngine(t *testing.T) (*Engine, *storetest.Store, func(string)) {
	t.Helper()
	home, accounts, setAccount := newCodexFixtureAccounts(t)
	db := storetest.New(t)
	eng := New(db, event.NewHub(), mapResolver{}, db, WithAttachmentHome(home), WithCodexAccounts(accounts))
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	return eng, db, setAccount
}

func TestAssistantDispatchKeepsTargetExecutor(t *testing.T) {
	eng, db, _ := newCodexFixtureEngine(t)
	eng.SetLocalHostEndpoint("http://127.0.0.1")
	parent := &resolvedModel{providerName: acp.Provider, model: "flash", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), parentTurnModelKey{}, parent), 10*time.Second)
	defer cancel()
	assistant, err := db.OpenAssistant(ctx, "Puddy", parent.providerName, parent.model, store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := assistant.Assistant.SessionID
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "assign", ClientMessageID: "user", UserMessageID: "input", UserText: "assign work"}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := db.CreateProject(ctx, &store.Project{ID: "project", Name: "Project", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "api", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "planner"}}}); err != nil {
		t.Fatal(err)
	}
	target := &store.Session{ID: "worker", ProjectID: "project", Provider: "api", Model: "planner",
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
		ExecutionModel: &store.ExecutionModel{Provider: codexaccount.Provider, Model: "fixture-model", ReasoningEffort: "high"}}
	// An API planner cannot grant its executor desktop access from an HTTP header alone.
	untrusted := WithRequestSource(context.Background(), "desktop")
	if _, err := eng.sessionTaskModel(untrusted, sid, sessionTaskInput{Target: target}); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("local executor without an admitted parent turn: %v", err)
	}
	if acp.SupportsReadOnlyProjects() {
		configureTestAgy(t, db)
		target.Provider, target.Model = acp.Provider, "gemini-4-neon"
	}
	if err := db.CreateSession(ctx, target); err != nil {
		t.Fatal(err)
	}
	// Queue behind ongoing work so we can inspect both admitted roles without
	// starting a local agent or making a model request.
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: target.ID, TurnID: "busy", ClientMessageID: "existing", UserMessageID: "first", UserText: "ongoing work"}); err != nil {
		t.Fatal(err)
	}
	call := tool.Call{CallID: "dispatch", Name: tool.AssistantTaskDispatch, Args: mustJSON(map[string]string{"title": "Review", "prompt": "Review code", "session_id": target.ID})}
	var task store.AssistantTaskRun
	if result := eng.executeAssistantTask(ctx, sid, "assign", call); !result.Ok || json.Unmarshal([]byte(result.Content), &task) != nil {
		t.Fatalf("dispatch: %+v", result)
	}
	_, queued, err := db.LookupSubmission(ctx, target.ID, task.ClientMessageID)
	if err != nil || queued == nil || queued.Provider != target.Provider || queued.Model != target.Model || queued.Mode != store.ModeCode {
		t.Fatalf("unexpected target planner: %+v %v", queued, err)
	}
	var cfg turnModelConfig
	if err := json.Unmarshal(queued.ModelConfig, &cfg); err != nil {
		t.Fatal(err)
	}
	work := cfg.Execution
	if work == nil || work.Provider != target.ExecutionModel.Provider || work.Model != target.ExecutionModel.Model {
		t.Fatalf("missing target executor: %s", queued.ModelConfig)
	}
	if local := work.Config.LocalAgent; local == nil || local.Source != "desktop" || local.AccountID != "original" || local.CWD != root || local.ReasoningEffort != "high" {
		t.Fatalf("executor lost its source, project, account or effort: %+v", local)
	}
	if primary, executor, err := db.AssignedTaskAccounts(ctx, task.TaskID, codexaccount.Provider); err != nil || primary != "" || executor != "original" {
		t.Fatalf("follow-up lost the executor registration: %q %q %v", primary, executor, err)
	}
	saved, err := db.GetSession(ctx, target.ID)
	if err != nil || saved.Provider != target.Provider || saved.Model != target.Model || saved.ExecutionModel == nil || *saved.ExecutionModel != *target.ExecutionModel {
		t.Fatalf("dispatch modified the saved pair: %+v %v", saved, err)
	}

	// The same model can plan on one registration and execute on another.
	pair := &store.Session{ID: "pair", ProjectID: "project", Provider: codexaccount.Provider, Model: "fixture-model", CodexAccountID: "original",
		ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession,
		ExecutionModel: &store.ExecutionModel{Provider: codexaccount.Provider, Model: "fixture-model", CodexAccountID: "work", ReasoningEffort: "high"}}
	if err := db.CreateSession(ctx, pair); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: pair.ID, TurnID: "pair-busy", ClientMessageID: "existing", UserMessageID: "pair-first", UserText: "ongoing work"}); err != nil {
		t.Fatal(err)
	}
	call.CallID = "dispatch-pair"
	call.Args = mustJSON(map[string]string{"title": "Pair", "prompt": "Review code", "session_id": pair.ID})
	if result := eng.executeAssistantTask(ctx, sid, "assign", call); !result.Ok || json.Unmarshal([]byte(result.Content), &task) != nil {
		t.Fatalf("pair dispatch: %+v", result)
	}
	follow := sessionTaskInput{Target: pair, TaskID: task.TaskID}
	if _, err := eng.sessionTaskModel(ctx, sid, follow); err != nil {
		t.Fatalf("unchanged pair rejected: %v", err)
	}
	pair.ExecutionModel.CodexAccountID = "original"
	if _, err := eng.sessionTaskModel(ctx, sid, follow); !errors.Is(err, codexaccount.ErrAccountChanged) {
		t.Fatalf("executor change accepted: %v", err)
	}
	pair.CodexAccountID, pair.ExecutionModel.CodexAccountID = "work", "work"
	if _, err := eng.sessionTaskModel(ctx, sid, follow); !errors.Is(err, codexaccount.ErrAccountChanged) {
		t.Fatalf("planner change accepted: %v", err)
	}
}

func TestCodexPuddyDispatchFollowUpAndResult(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	eng, db, setAccount := newCodexFixtureEngine(t)
	assistant, err := db.OpenAssistant(ctx, "Puddy", codexaccount.Provider, "fixture-model", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := assistant.Assistant.SessionID
	parent := &resolvedModel{providerName: codexaccount.Provider, model: "fixture-model", config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{AccountID: "original", Source: "desktop", ReasoningEffort: "low"}}}
	if err := parent.refreshConfigJSON(); err != nil {
		t.Fatal(err)
	}
	ctx = context.WithValue(ctx, parentTurnModelKey{}, parent)
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "assign", ClientMessageID: "user", UserMessageID: "input", UserText: "assign work", Provider: parent.providerName, Model: parent.model, ModelConfig: parent.configJSON}); err != nil {
		t.Fatal(err)
	}
	call := func(id, name string, args map[string]string) tool.Result {
		raw, _ := json.Marshal(args)
		return eng.executeAssistantTask(ctx, sid, "assign", tool.Call{CallID: id, Name: name, Args: raw})
	}
	check := func(result tool.Result, want string) store.AssistantTaskRun {
		t.Helper()
		var run store.AssistantTaskRun
		if !result.Ok || json.Unmarshal([]byte(result.Content), &run) != nil {
			t.Fatalf("dispatch: %+v", result)
		}
		eng.Wait()
		turn, _, err := db.LookupSubmission(ctx, run.SessionID, run.ClientMessageID)
		if err != nil || turn == nil || turn.Status != store.TurnCompleted || turn.Provider != parent.providerName || turn.Model != parent.model {
			t.Fatalf("worker: %+v %v", turn, err)
		}
		var cfg provider.ModelConfig
		if err := json.Unmarshal(turn.ModelConfig, &cfg); err != nil || cfg.LocalAgent == nil || cfg.LocalAgent.AccountID != "original" || cfg.LocalAgent.ReasoningEffort != "low" {
			t.Fatalf("worker config: %+v %v", cfg, err)
		}
		last, err := db.GetConversationTurn(ctx, run.SessionID, turn.ID)
		if err != nil || !slices.ContainsFunc(last.Messages, func(m *store.Message) bool { return m.Role == store.RoleAssistant && m.Text == want }) {
			t.Fatalf("worker missing %q: %+v %v", want, last, err)
		}
		return run
	}
	first := check(call("new", tool.AssistantTaskDispatch, map[string]string{"title": "Review", "prompt": "subsession first question"}), "first answer from Codex")
	checkUsage := func(turn, cumulative, contextUsed int) {
		t.Helper()
		u, err := eng.localUsage(ctx, first.SessionID, codexaccount.Provider, "original")
		want := store.TurnTokenUsage{InputUncachedTokens: turn * 6 / 10, InputCachedTokens: turn / 5, CacheCreationTokens: turn / 10,
			OutputContentTokens: turn / 20, OutputReasoningTokens: turn / 20}
		if err != nil || u.LastTurnUsage == nil || *u.LastTurnUsage != want || u.CumulativeTotalTokens != cumulative || u.ContextEstimatedTokens != contextUsed {
			t.Fatalf("Codex turn usage %+v, session usage %+v, err %v", want, u, err)
		}
	}
	checkUsage(37000, 37000, 15000)
	follow := map[string]string{"task_id": first.TaskID, "prompt": "subsession follow-up"}
	second := check(call("send", tool.AssistantTaskSend, follow), "second answer from resumed Codex")
	if first.SessionID != second.SessionID {
		t.Fatal("follow-up switched sessions")
	}
	checkUsage(8000, 45000, 4000)
	setAccount("other")
	other := *parent
	other.config.LocalAgent = &provider.LocalAgentConfig{AccountID: "other", Source: "desktop"}
	ctx = context.WithValue(ctx, parentTurnModelKey{}, &other)
	if got := call("changed", tool.AssistantTaskSend, follow); got.Ok || got.Content != codexaccount.ErrAccountChanged.Error() {
		t.Fatalf("changed registration: %+v", got)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "assign", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	eng.wakeForAssistantTasks()
	eng.Wait()
	blocked, err := db.ListTurnsPage(ctx, sid, "", 5)
	if err != nil || len(blocked.Turns) != 1 {
		t.Fatalf("wake used a different account: %+v %v", blocked, err)
	}
	setAccount("original")
	eng.wakeForAssistantTasks()
	eng.Wait()
	page, err := db.ListTurnsPage(ctx, sid, "", 5)
	if err != nil || len(page.Turns) != 2 {
		t.Fatalf("wake: %+v %v", page, err)
	}
	wake := page.Turns[1]
	if wake.Provider != parent.providerName || wake.Status != store.TurnCompleted || !slices.ContainsFunc(wake.Messages, func(m *store.Message) bool {
		return m.Role == store.RoleAssistant && strings.Contains(m.Text, "second answer from resumed Codex")
	}) {
		t.Fatalf("Codex missed result: %+v", wake)
	}
	eng.wakeForAssistantTasks()
	eng.Wait()
	saved, _, err := db.LookupSubmission(ctx, sid, wake.ClientMessageID)
	if err != nil || saved == nil {
		t.Fatalf("missing wake: %v", err)
	}
	var config provider.ModelConfig
	if err := json.Unmarshal(saved.ModelConfig, &config); err != nil {
		t.Fatal(err)
	}
	wakeCtx := context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: wake.Provider, config: config})
	if config.LocalAgent == nil || config.LocalAgent.Source != assistantResultSource {
		t.Fatalf("unexpected result origin: %+v", config.LocalAgent)
	}
	if choices, err := eng.childModelChoices(wakeCtx, sid, "*"); err != nil || !slices.Contains(choices, codexaccount.Provider) {
		t.Fatalf("result turn cannot delegate to Codex: %v %v", choices, err)
	}
	again, err := db.ListTurnsPage(ctx, sid, "", 5)
	if err != nil || len(again.Turns) != 2 {
		t.Fatalf("duplicate result: %+v %v", again, err)
	}
}

func TestCodexSessionKeepAliveRemembersAcceptForSessionUntilRevoked(t *testing.T) {
	ctx := WithRequestSource(context.Background(), "desktop")
	eng, db, _ := newCodexFixtureEngine(t)
	const sid = "codex-session-keepalive"
	if err := db.CreateSession(ctx, &store.Session{ID: sid, Provider: codexaccount.Provider, Model: "fixture-model", ApprovalMode: store.ApprovalAsk}); err != nil {
		t.Fatal(err)
	}

	waitApproval := func() ApprovalRequest {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if pending := eng.PendingApprovals(sid); len(pending) == 1 {
				return pending[0]
			}
		}
		t.Fatal("missing Codex approval request")
		return ApprovalRequest{}
	}
	turnText := func(turnID string) string {
		t.Helper()
		view, err := db.GetConversationTurn(ctx, sid, turnID)
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		for _, m := range view.Messages {
			if m.Role == store.RoleAssistant {
				out.WriteString(m.Text)
			}
		}
		return out.String()
	}

	// Turn 1: acceptForSession is offered with the command target and approved.
	t1, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c1", Text: "permission-test"})
	if err != nil {
		t.Fatal(err)
	}
	req1 := waitApproval()
	var detail struct {
		Options []acp.PermissionOption `json:"options"`
	}
	if err := json.Unmarshal(req1.Payload, &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Options) != 3 ||
		detail.Options[0].ID != "accept" || detail.Options[0].Kind != "allow_once" ||
		detail.Options[1].ID != "acceptForSession" || detail.Options[1].Kind != "allow_session" || detail.Options[1].Name != "echo fixture" ||
		detail.Options[2].ID != "decline" || detail.Options[2].Kind != "reject_once" {
		t.Fatalf("unexpected Codex permission options: %+v", detail.Options)
	}
	if _, err := eng.ResolveLocalPermission(ctx, sid, req1.ID, "acceptForSession"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	if got := turnText(t1.TurnID); !strings.Contains(got, "approval decision acceptForSession") {
		t.Fatalf("turn 1 unexpected output: %q", got)
	}

	// Turn 2: reuses the live Codex process and skips the approval prompt.
	t2, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c2", Text: "permission-test"})
	if err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	if got := turnText(t2.TurnID); !strings.Contains(got, "approval reused in session") {
		t.Fatalf("turn 2 did not reuse session approval: %q", got)
	}

	// Revoking session approvals resets the idle Codex process so Turn 3 prompts again.
	eng.RevokeCommandApprovals(sid)
	t3, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "c3", Text: "permission-test"})
	if err != nil {
		t.Fatal(err)
	}
	req3 := waitApproval()
	if _, err := eng.ResolveLocalPermission(ctx, sid, req3.ID, "accept"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	if got := turnText(t3.TurnID); !strings.Contains(got, "approval decision accept") {
		t.Fatalf("turn 3 after revocation unexpected output: %q", got)
	}

	// Closing by account tears down the idle process cleanly.
	eng.CloseCodexAccount("original")
	rt := eng.codexRuntime(sid)
	rt.mu.Lock()
	alive := rt.client != nil && rt.client.Alive()
	rt.mu.Unlock()
	if alive {
		t.Fatal("CloseCodexAccount left an idle Codex process alive")
	}
}

func TestCodexSessionApprovalTargetFormatting(t *testing.T) {
	if got := codexSessionApprovalTarget("item/commandExecution/requestApproval", codexruntime.Approval{
		Command:        "/bin/sh -lc 'git status'",
		CommandActions: []codexruntime.CommandAction{{Type: "unknown", Command: "git status"}},
	}, nil); got != "git status" {
		t.Fatalf("command action target = %q", got)
	}
	if got := codexSessionApprovalTarget("item/commandExecution/requestApproval", codexruntime.Approval{
		Command:                "curl https://api.example.com",
		NetworkApprovalContext: json.RawMessage(`{"host":"api.example.com","protocol":"https"}`),
	}, nil); got != "https://api.example.com" {
		t.Fatalf("network target = %q", got)
	}
	if got := codexSessionApprovalTarget("item/fileChange/requestApproval", codexruntime.Approval{
		GrantRoot: "/repo/src",
	}, []string{"/repo/src/a.go"}); got != "/repo/src" {
		t.Fatalf("grantRoot target = %q", got)
	}
	if got := codexSessionApprovalTarget("item/fileChange/requestApproval", codexruntime.Approval{}, []string{"a.go", "b.go", "c.go"}); got != "a.go (+2)" {
		t.Fatalf("multi-file target = %q", got)
	}
}

func (c *assignmentClient) Name() string { return "assignment-test" }
func (c *assignmentClient) Stream(ctx context.Context, req provider.Request) (<-chan provider.Chunk, error) {
	c.mu.Lock()
	isAssistant := strings.Contains(req.System, "## Personal Assistant Profile")
	var chunks []provider.Chunk
	var release chan struct{}
	if isAssistant {
		i := len(c.assistantRequests)
		c.assistantRequests = append(c.assistantRequests, req)
		if i == 0 || i == 3 {
			name := tool.AssistantTaskDispatch
			args := map[string]string{"title": "Independent task", "prompt": "WORK_ONE"}
			if i == 3 {
				name = tool.AssistantTaskSend
				args = map[string]string{"task_id": c.taskID, "prompt": "WORK_TWO"}
			}
			raw, _ := json.Marshal(args)
			chunks = []provider.Chunk{{Tool: &provider.ToolCallChunk{Index: 0, CallID: store.NewID("call"), Name: name, ArgsDelta: string(raw)}}, {Done: true, Finish: provider.FinishToolCalls}}
		} else {
			chunks = []provider.Chunk{{Part: provider.PartText, Delta: "ASSISTANT_REPORT"}, {Done: true, Finish: provider.FinishStop}}
		}
	} else {
		i := len(c.workerRequests)
		c.workerRequests = append(c.workerRequests, req)
		if i < len(c.releases) {
			release = c.releases[i]
		}
		chunks = []provider.Chunk{{Part: provider.PartText, Delta: "EXACT_WORK_RESULT"}, {Done: true, Finish: provider.FinishStop}}
	}
	c.mu.Unlock()
	out := make(chan provider.Chunk, len(chunks))
	go func() {
		defer close(out)
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
		}
		for _, chunk := range chunks {
			select {
			case out <- chunk:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func TestAssistantTaskDispatchReportAndFollowUp(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	client := &assignmentClient{releases: [2]chan struct{}{make(chan struct{}), make(chan struct{})}}
	eng := New(db, event.NewHub(), mapResolver{"assign": client}, db)
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "assign", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "test", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
		t.Fatal(err)
	}
	p, err := db.OpenAssistant(ctx, "小布", "assign", "test", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := p.Assistant.SessionID
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "assign", Text: "Arrange work"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, db, sid)
	tasks, err := eng.ListAssistantTasks(ctx, sid)
	if err != nil || len(tasks) != 1 {
		t.Fatal("missing task", tasks, err)
	}
	task := tasks[0]
	client.mu.Lock()
	client.taskID = task.TaskID
	client.mu.Unlock()
	if parent, err := db.ParentSessionID(ctx, task.SessionID); err != nil || parent != "" {
		t.Fatal("work is not independent", parent, err)
	}
	if session, err := db.GetSession(ctx, task.SessionID); err != nil || session.ActiveMode != store.ModeWork || session.ModeLease != store.ModeLeaseSession {
		t.Fatal("new assigned conversation must retain Work capability", session, err)
	}
	waitReports := func(count int) {
		t.Helper()
		end := time.Now().Add(5 * time.Second)
		for time.Now().Before(end) {
			client.mu.Lock()
			n := len(client.assistantRequests)
			client.mu.Unlock()
			if n >= count {
				waitTurnDone(t, db, sid)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("assistant was not woken for completed work")
	}
	close(client.releases[0])
	waitReports(3)
	tasks, err = eng.ListAssistantTasks(ctx, sid)
	if err != nil || tasks[0].Status != "completed" || !tasks[0].ResultCollected {
		t.Fatal("completion not reported", tasks, err)
	}
	firstTurn := tasks[0].TurnID
	if _, err := eng.Submit(ctx, SubmitInput{SessionID: sid, ClientMessageID: "follow", Text: "Continue that work"}); err != nil {
		t.Fatal(err)
	}
	waitTurnDone(t, db, sid)
	close(client.releases[1])
	waitReports(6)
	tasks, err = eng.ListAssistantTasks(ctx, sid)
	if err != nil || len(tasks) != 1 || tasks[0].SessionID != task.SessionID || tasks[0].TurnID == firstTurn || !tasks[0].ResultCollected {
		t.Fatal("follow-up lost identity or result", tasks, err)
	}
	for _, turnID := range []string{firstTurn, tasks[0].TurnID} {
		turn, err := db.GetConversationTurn(ctx, task.SessionID, turnID)
		if err != nil || turn.Mode != store.ModeWork {
			t.Fatal("assigned execution and follow-up must start in Work", turn, err)
		}
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.workerRequests) != 2 {
		t.Fatal("duplicate work execution", len(client.workerRequests))
	}
	for _, req := range client.workerRequests {
		for _, def := range req.Tools {
			if tool.IsAssistantTool(def.Name) {
				t.Fatal("assistant tool leaked to worker", def.Name)
			}
		}
		if strings.Contains(req.System, "## Personal Assistant Profile") {
			t.Fatal("private profile leaked")
		}
	}
	for _, i := range []int{2, 5} {
		found := false
		for _, msg := range client.assistantRequests[i].Messages {
			if strings.Contains(msg.Text, "Assigned work result:") && strings.Contains(msg.Text, "EXACT_WORK_RESULT") {
				found = true
			}
		}
		if !found {
			t.Fatal("report lacks canonical result", i)
		}
	}
}

func TestAssistantTaskDispatchCapabilityScope(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing store.AgentMode
		project  bool
		approval store.ApprovalMode
		want     store.AgentMode
	}{
		{name: "new", want: store.ModeWork},
		{name: "new-project", project: true, want: store.ModeCode},
		{name: "new-project-ask", project: true, approval: store.ApprovalAsk, want: store.ModeCode},
		{name: "new-project-full", project: true, approval: store.ApprovalFull, want: store.ModeCode},
		{name: "existing-chat", existing: store.ModeChat, want: store.ModeChat},
		{name: "existing-work", existing: store.ModeWork, want: store.ModeWork},
		{name: "existing-code", existing: store.ModeCode, want: store.ModeCode},
		{name: "existing-project-chat", existing: store.ModeChat, project: true, want: store.ModeChat},
		{name: "existing-project-work", existing: store.ModeWork, project: true, approval: store.ApprovalAsk, want: store.ModeWork},
		{name: "existing-project-code", existing: store.ModeCode, project: true, approval: store.ApprovalFull, want: store.ModeCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := storetest.New(t)
			client := &nextPromptClient{}
			eng := New(db, event.NewHub(), mapResolver{"capture": client}, db)
			t.Cleanup(func() { eng.Stop(); eng.Wait() })
			if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "capture", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "test", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
				t.Fatal(err)
			}
			profile, err := db.OpenAssistant(ctx, "小布", "capture", "test", store.AssistantAppearance{"version": 1})
			if err != nil {
				t.Fatal(err)
			}
			sid := profile.Assistant.SessionID
			code, lease := store.ModeCode, store.ModeLeaseSession
			if _, err := db.UpdateSession(ctx, sid, store.SessionUpdate{ActiveMode: &code, ModeLease: &lease}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "source", UserMessageID: "source-message", ClientMessageID: "source-client", UserText: "Arrange work"}); err != nil {
				t.Fatal(err)
			}
			args := map[string]string{"title": "Assigned work", "prompt": "Complete this work"}
			projectID := ""
			if tc.project {
				projectID = "project"
				if err := db.CreateProject(ctx, &store.Project{ID: projectID, Name: "Project", RootDirs: []string{t.TempDir()}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.existing != "" {
				if err := db.CreateSession(ctx, &store.Session{ApprovalMode: tc.approval, ID: "existing", Provider: "capture", Model: "test", ProjectID: projectID, ActiveMode: tc.existing, ModeLease: lease}); err != nil {
					t.Fatal(err)
				}
				args["session_id"] = "existing"
			} else if tc.project {
				args["project_id"] = projectID
			}
			raw, _ := json.Marshal(args)
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			result := eng.executeAssistantTask(callCtx, sid, "source", tool.Call{CallID: "dispatch", Name: tool.AssistantTaskDispatch, Args: raw})
			if !result.Ok {
				t.Fatal(result.Content)
			}
			var task store.AssistantTaskRun
			if err := json.Unmarshal([]byte(result.Content), &task); err != nil {
				t.Fatal(err)
			}
			var executed *store.ConversationTurn
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
				if turn, ok := turnByClientID(t, db, task.SessionID, task.ClientMessageID); ok && turn.Status == store.TurnCompleted {
					executed = turn
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if executed == nil || executed.Mode != tc.want {
				t.Fatalf("worker execution must use %s: %+v", tc.want, executed)
			}
			session, err := db.GetSession(ctx, task.SessionID)
			if err != nil || session.ProjectID != projectID || session.ActiveMode != tc.want || session.ModeLease != lease {
				t.Fatal("assigned session project or capability changed", session, err)
			}
			expectedApproval := store.ApprovalAuto
			if tc.existing != "" && tc.approval != "" {
				expectedApproval = tc.approval
			}
			if session.ApprovalMode != expectedApproval {
				t.Fatalf("worker approval = %s, want %s", session.ApprovalMode, expectedApproval)
			}
			requests := client.snapshot()
			if len(requests) != 1 {
				t.Fatal("expected one worker request", len(requests))
			}
			req := requests[0]
			for _, def := range req.Tools {
				if tool.IsAssistantTool(def.Name) {
					t.Fatal("assistant tool leaked to worker", def.Name)
				}
			}
			if strings.Contains(req.System, "## Personal Assistant Profile") || len(eng.PendingApprovals(task.SessionID)) != 0 {
				t.Fatal("worker inherited personal profile or requested a capability upgrade")
			}
		})
	}
}

func TestAssistantTaskRecoveryReportsSettledExecutionOnce(t *testing.T) {
	for _, status := range []store.TurnStatus{store.TurnFailed, store.TurnCancelled} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			db := storetest.New(t)
			if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "capture", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "test", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
				t.Fatal(err)
			}
			p, err := db.OpenAssistant(ctx, "小布", "capture", "test", store.AssistantAppearance{"version": 1})
			if err != nil {
				t.Fatal(err)
			}
			sid := p.Assistant.SessionID
			if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: "source", UserMessageID: "source-msg", ClientMessageID: "source-client", UserText: "Assign work"}); err != nil {
				t.Fatal(err)
			}
			run, err := db.AssignAssistantTask(ctx, store.AssignAssistantTaskInput{AssistantSessionID: sid, SourceTurnID: "source", CallID: "assign", Title: "Recover work", CreateSession: true, Session: &store.Session{ID: "work", Provider: "capture", Model: "test"}, Input: store.QueueInputInput{SessionID: "work", ClientMessageID: "assigned", Text: "Do work", Provider: "capture", Model: "test", Mode: store.ModeChat}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "source", Status: store.TurnCompleted}); err != nil {
				t.Fatal(err)
			}
			if status == store.TurnFailed {
				if _, err := db.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: "work", TurnID: "worker-turn", UserMessageID: "worker-msg"}); err != nil {
					t.Fatal(err)
				}
				// Recover itself must settle the interrupted worker before reporting it.
			} else {
				cancelled := store.QueuedInputCancelled
				if _, err := db.UpdateQueuedInput(ctx, store.UpdateQueuedInputInput{SessionID: "work", ClientMessageID: run.ClientMessageID, Status: &cancelled}); err != nil {
					t.Fatal(err)
				}
			}
			client := &nextPromptClient{}
			eng := New(db, event.NewHub(), mapResolver{"capture": client}, db)
			t.Cleanup(func() { eng.Stop(); eng.Wait() })
			if err := eng.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			waitTurnDone(t, db, sid)
			if err := eng.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			waitTurnDone(t, db, sid)
			requests := client.snapshot()
			if len(requests) != 1 {
				t.Fatal("restart duplicated work or reporting", len(requests))
			}
			found := false
			for _, m := range requests[0].Messages {
				if strings.Contains(m.Text, "Assigned work result:") && strings.Contains(m.Text, "status "+string(status)) {
					found = true
				}
			}
			if !found {
				t.Fatal("recovery did not report canonical failed/cancelled status")
			}
		})
	}
}
