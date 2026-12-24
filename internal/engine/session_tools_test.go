package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func newSessionCollaborationTest(t *testing.T) (*Engine, *storetest.Store, *nextPromptClient) {
	t.Helper()
	ctx := context.Background()
	db := storetest.New(t)
	client := &nextPromptClient{}
	eng := New(db, event.NewHub(), mapResolver{"capture": client}, db)
	t.Cleanup(func() { eng.Stop(); eng.Wait() })
	if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "capture", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "test", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProject(ctx, &store.Project{ID: "project", Name: "Project", RootDirs: []string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"source", "target"} {
		if err := db.CreateSession(ctx, &store.Session{ID: id, Title: id, Provider: "capture", Model: "test", ProjectID: "project", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession}); err != nil {
			t.Fatal(err)
		}
	}
	return eng, db, client
}

func TestSessionCollaborationDiscoveryReadAndScope(t *testing.T) {
	ctx := context.Background()
	eng, db, _ := newSessionCollaborationTest(t)
	if err := db.CreateSession(ctx, &store.Session{ID: "other", Title: "Other project", Provider: "capture", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &store.Session{ID: "archived", Provider: "capture", Model: "test", ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ArchiveSession(ctx, "archived"); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateChildSession(ctx, "source", &store.Session{ID: "child", Provider: "capture", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	profile, err := db.OpenAssistant(ctx, "Puddy", "capture", "test", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	call := func(source, name, args string) tool.Result {
		return eng.executeAllowedTool(ctx, source, "", store.ModeWork, tool.Call{CallID: "call", Name: name, Args: json.RawMessage(args)})
	}
	for _, tc := range []struct {
		args string
		want int
	}{
		{`{}`, 1},
		{`{"all_projects":true}`, 2},
		{`{"all_projects":true,"query":"other"}`, 1},
		{`{"project_id":""}`, 1},
	} {
		result := call("source", tool.SessionList, tc.args)
		var payload struct{ Sessions []store.Session }
		if !result.Ok || json.Unmarshal([]byte(result.Content), &payload) != nil || len(payload.Sessions) != tc.want {
			t.Fatal("unexpected discovery", tc.args, result)
		}
		for _, session := range payload.Sessions {
			if session.ID == "source" || session.ID == "child" || session.ID == "archived" || session.ID == profile.Assistant.SessionID {
				t.Fatal("private or ineligible session discovered", session.ID)
			}
		}
	}
	for _, target := range []string{"source", "child", "archived", profile.Assistant.SessionID} {
		result := call("source", tool.SessionRead, string(mustJSON(map[string]string{"session_id": target})))
		if result.Ok {
			t.Fatal("ineligible target read", target)
		}
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "target", TurnID: "history", ClientMessageID: "history", UserMessageID: "history-user", UserText: "A question"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "history", Status: store.TurnCompleted, AssistantParts: []store.ContentPart{{Type: store.ContentPartText, Text: strings.Repeat("界", 2500)}}}); err != nil {
		t.Fatal(err)
	}
	read := call("source", tool.SessionRead, `{"session_id":"target","limit":1}`)
	var page struct {
		Source   store.Session
		Messages []struct {
			ID, Text  string
			Truncated bool
		}
		HasMore         bool
		BeforeMessageID string
	}
	if !read.Ok || json.Unmarshal([]byte(read.Content), &page) != nil || page.Source.ID != "target" || len(page.Messages) != 1 || len([]rune(page.Messages[0].Text)) != 2000 || !page.Messages[0].Truncated || !page.HasMore || page.BeforeMessageID != page.Messages[0].ID {
		t.Fatal("read must be bounded, attributed and pageable", read)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		sid  string
	}{
		{"child", ctx, "child"},
		{"remote-request", WithRequestSource(ctx, "remote"), "source"},
		{"unscoped-remote-turn", context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{config: provider.ModelConfig{ConversationSource: "remote"}}), "source"},
		{"unscoped-remote-local-turn", context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "remote"}}}), "source"},
		{"external-binding", WithRequestSource(ctx, "external-agent"), "source"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defs, err := eng.ToolDefinitions(tc.ctx, tc.sid, store.ModeCode)
			if err != nil {
				t.Fatal(err)
			}
			for _, def := range defs {
				if tool.IsSessionTool(def.Name) {
					t.Fatal("restricted tool advertised", def.Name)
				}
			}
			result := eng.executeAllowedTool(tc.ctx, tc.sid, "", store.ModeCode, tool.Call{CallID: "scope", Name: tool.SessionList, Args: json.RawMessage(`{}`)})
			if result.Ok || !strings.Contains(result.Content, "session-scoped") {
				t.Fatal("restricted direct call accepted", result)
			}
			send := eng.executeAllowedTool(tc.ctx, tc.sid, "", store.ModeCode, tool.Call{CallID: "send", Name: tool.SessionSend, Args: mustJSON(map[string]string{"session_id": "target", "prompt": "Check the work"})})
			if send.Ok || !strings.Contains(send.Content, "session-scoped") {
				t.Fatal("restricted session reached dispatch", send)
			}
		})
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"paired-request", AllowRemoteConversation(WithRequestSource(ctx, "remote"))},
		{"remote-turn", context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{config: provider.ModelConfig{ConversationSource: remoteConversationSource}})},
		{"remote-local-turn", context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: remoteConversationSource}}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defs, err := eng.ToolDefinitions(tc.ctx, "source", store.ModeCode)
			if err != nil || !tool.HasDefinition(defs, tool.SessionList) || !tool.HasDefinition(defs, tool.SessionRead) || !tool.HasDefinition(defs, tool.SessionSend) {
				t.Fatalf("paired conversation missing collaboration tools: %v, %v", defs, err)
			}
			read := eng.executeAllowedTool(tc.ctx, "source", "", store.ModeChat, tool.Call{CallID: "read", Name: tool.SessionRead, Args: json.RawMessage(`{"session_id":"target","limit":1}`)})
			if !read.Ok || !strings.Contains(read.Content, `"id":"target"`) {
				t.Fatal("paired conversation cannot read target", read)
			}
			send := eng.executeAllowedTool(tc.ctx, "source", "", store.ModeChat, tool.Call{CallID: "send", Name: tool.SessionSend, Args: json.RawMessage(`{"session_id":"target","prompt":"Review"}`)})
			if send.Ok || !strings.Contains(send.Content, "capability_required") {
				t.Fatal("chat mode must still require work capability", send)
			}
		})
	}
	for _, mode := range []store.AgentMode{store.ModeChat, store.ModeWork} {
		defs, err := eng.ToolDefinitions(ctx, "source", mode)
		if err != nil {
			t.Fatal(err)
		}
		if !tool.HasDefinition(defs, tool.SessionList) || !tool.HasDefinition(defs, tool.SessionRead) || tool.HasDefinition(defs, tool.SessionSend) != (mode == store.ModeWork) {
			t.Fatal("incorrect collaboration capabilities", mode, defs)
		}
		for _, def := range defs {
			if tool.IsAssistantTool(def.Name) {
				t.Fatal("assistant tool leaked to ordinary root", def.Name)
			}
		}
	}
}

func TestSessionTaskDoesNotReplaceMissingModels(t *testing.T) {
	ctx := context.Background()
	eng, db, _ := newSessionCollaborationTest(t)
	external := &store.Session{ID: "external", ProjectID: "project"}
	if err := db.CreateSession(ctx, external); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.sessionTaskModel(ctx, "source", sessionTaskInput{Target: external}); !errors.Is(err, ErrNoModel) {
		t.Fatalf("dispatch to an unconfigured session: %v", err)
	}
	if saved, err := db.GetSession(ctx, external.ID); err != nil || saved.Provider != "" || saved.Model != "" {
		t.Fatalf("dispatch saved a fallback model: %+v %v", saved, err)
	}
	code := store.ModeCode
	work := &store.ExecutionModel{Provider: "capture", Model: "removed"}
	target, err := db.UpdateSession(ctx, "target", store.SessionUpdate{ActiveMode: &code, ExecutionModel: work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.sessionTaskModel(ctx, "source", sessionTaskInput{Target: target}); !errors.Is(err, ErrProviderConfig) {
		t.Fatalf("unavailable executor must not silently fall back to the planner: %v", err)
	}
	if saved, err := db.GetSession(ctx, target.ID); err != nil || saved.ExecutionModel == nil || *saved.ExecutionModel != *work {
		t.Fatalf("dispatch changed the saved executor: %+v %v", saved, err)
	}
}

func TestSessionSendQueueSteerAndCollectionChoice(t *testing.T) {
	for _, delivery := range []string{"queue", "steer", "unsupported"} {
		t.Run(delivery, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			eng, db, _ := newSessionCollaborationTest(t)
			for _, sid := range []string{"source", "target"} {
				if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: sid + "-turn", ClientMessageID: sid + "-input", UserMessageID: sid + "-message", UserText: "Existing work"}); err != nil {
					t.Fatal(err)
				}
			}
			active := newActiveTurn("target-turn", func() {})
			if delivery == "unsupported" {
				active.checkLocalSteer = func() error { return errors.New("this provider cannot steer") }
			}
			eng.running["target"] = active
			t.Cleanup(func() { eng.clearRunning("target", "target-turn") })
			if delivery == "queue" {
				result := eng.executeAllowedTool(ctx, "source", "source-turn", store.ModeWork, tool.Call{CallID: "invalid", Name: tool.SessionSend, Args: mustJSON(map[string]string{"session_id": "target", "prompt": "Check the change", "delivery": "invalid"})})
				if result.Ok || !strings.Contains(result.Content, "delivery") {
					t.Fatal("invalid delivery accepted", result)
				}
			}
			args := map[string]any{"session_id": "target", "prompt": "Check the change", "collect_result": false}
			if delivery != "queue" {
				args["delivery"] = "steer"
			}
			send := func(id string, args map[string]any) tool.Result {
				t.Helper()
				result := eng.executeAllowedTool(ctx, "source", "source-turn", store.ModeWork, tool.Call{CallID: id, Name: tool.SessionSend, Args: mustJSON(args)})
				if !result.Ok || len(eng.PendingApprovals("source")) != 0 || len(eng.PendingApprovals("target")) != 0 {
					t.Fatalf("expected direct delivery: %+v", result)
				}
				return result
			}
			result := send("send", args)
			var receipt sessionTaskReceipt
			if !result.Ok || json.Unmarshal([]byte(result.Content), &receipt) != nil || receipt.CollectResult || receipt.SessionID != "target" || receipt.AssistantSessionID != "source" {
				t.Fatal("wrong dispatch receipt", result)
			}
			if delivery == "steer" {
				if receipt.Delivery != "steer" || receipt.TurnID != "target-turn" || len(active.pendingSteers) != 1 {
					t.Fatal("steer was not delivered", receipt)
				}
				if !strings.Contains(active.pendingSteers[0].event.Text, "Collaboration request from another conversation") || !strings.Contains(active.pendingSteers[0].event.Text, `"source_session_id":"source"`) {
					t.Fatal("steer lost source attribution")
				}
			} else {
				if receipt.Delivery != "queue" || receipt.Status != "queued" || len(active.pendingSteers) != 0 {
					t.Fatal("queued work mislabeled as steered", receipt)
				}
				if delivery == "unsupported" && !strings.Contains(receipt.DeliveryDetail, "cannot steer") {
					t.Fatal("missing fallback explanation", receipt)
				}
				inputs, err := db.ListQueuedInputs(ctx, "target")
				if err != nil || len(inputs) != 1 || !strings.Contains(inputs[0].Text, `"source_session_id":"source"`) || !strings.Contains(inputs[0].Text, "existing permissions") {
					t.Fatal("queued work lost source or permissions boundary", inputs, err)
				}
			}
			follow := send("follow", map[string]any{"session_id": "target", "task_id": receipt.TaskID, "prompt": "Also check the tests"})
			var followed sessionTaskReceipt
			if !follow.Ok || json.Unmarshal([]byte(follow.Content), &followed) != nil || followed.TaskID != receipt.TaskID || followed.CollectResult {
				t.Fatal("follow-up did not inherit no-collection", follow)
			}
			read := eng.executeAllowedTool(ctx, "source", "source-turn", store.ModeWork, tool.Call{CallID: "read", Name: tool.SessionRead, Args: mustJSON(map[string]string{"session_id": "target", "task_id": receipt.TaskID})})
			if !read.Ok || !strings.Contains(read.Content, `"collectResult":false`) {
				t.Fatal("uncollected task no longer queryable", read)
			}
			target, err := db.GetSession(ctx, "target")
			if err != nil || target.ProjectID != "project" || target.ActiveMode != store.ModeWork || target.ApprovalMode != store.ApprovalAuto {
				t.Fatal("dispatch changed destination permissions", target, err)
			}
		})
	}
}

func TestPairedCodexSessionDispatchesToAntigravityAndReceivesResult(t *testing.T) {
	eng, db, _ := newCodexFixtureEngine(t)
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	parent := &resolvedModel{providerName: codexaccount.Provider, model: "fixture-model", config: provider.ModelConfig{
		LocalAgent: &provider.LocalAgentConfig{Source: remoteConversationSource, AccountID: "original"},
	}}
	ctx := context.WithValue(context.Background(), parentTurnModelKey{}, parent)
	for _, session := range []*store.Session{
		{ID: "source", Provider: parent.providerName, Model: parent.model, ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession},
		{ID: "target", Provider: acp.Provider, Model: "flash"},
	} {
		if err := db.CreateSession(ctx, session); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: "source", TurnID: "assign", ClientMessageID: "user", UserMessageID: "input", UserText: "Review", Provider: parent.providerName, Model: parent.model, ModelConfig: mustJSON(parent.config)}); err != nil {
		t.Fatal(err)
	}
	host := &LocalHostTurn{
		SessionID: "source", TurnID: "assign", Context: ctx, mu: new(sync.Mutex),
		active: &activeTurn{turnID: "assign"}, parts: &turnPartAccumulator{},
	}
	reply, err := eng.CallLocalHost(t.Context(), host, tool.SessionSend, json.RawMessage(`{"session_id":"target","prompt":"PAIRED_REVIEW_RESULT","collect_result":true}`))
	var receipt sessionTaskReceipt
	if err != nil || !reply.Result.Ok || json.Unmarshal([]byte(reply.Result.Content), &receipt) != nil || receipt.SessionID != "target" || !receipt.CollectResult {
		t.Fatalf("paired host dispatch: %+v %v", reply.Result, err)
	}
	eng.Wait()
	worker, _, err := db.LookupSubmission(ctx, "target", receipt.ClientMessageID)
	if err != nil || worker == nil || worker.Status != store.TurnCompleted || worker.Provider != acp.Provider {
		t.Fatalf("target did not run its own agent: %+v %v", worker, err)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "assign", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	eng.AssignedWorkChanged()
	eng.Wait()
	page, err := db.ListTurnsPage(ctx, "source", "", 3)
	if err != nil || len(page.Turns) != 2 || page.Turns[1].Status != store.TurnCompleted || page.Turns[1].Provider != codexaccount.Provider {
		t.Fatalf("missing Codex result: %+v %v", page, err)
	}
	if !slices.ContainsFunc(page.Turns[1].Messages, func(m *store.Message) bool {
		return m.Role == store.RoleAssistant && strings.Contains(m.Text, "PAIRED_REVIEW_RESULT")
	}) {
		t.Fatal("the paired Codex conversation did not receive the worker's answer")
	}
	runs, err := db.ListAssistantTaskRuns(ctx, "source")
	if err != nil || len(runs) != 1 || !runs[0].ResultCollected || runs[0].SessionID != "target" {
		t.Fatal("assigned work not collected", runs, err)
	}
}

func TestOrdinarySessionTaskWakeRespectsCollection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		collect bool
		source  string
	}{
		{"no-return", false, "desktop"},
		{"return", true, "desktop"},
		{"acp-return", true, "desktop"},
		{"remote-return", true, remoteConversationSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collect := tc.collect
			ctx := context.Background()
			eng, db, client := newSessionCollaborationTest(t)
			input := store.BeginTurnInput{SessionID: "source", TurnID: "source-turn", ClientMessageID: "source-input", UserMessageID: "source-message", UserText: "Arrange work", ModelConfig: mustJSON(provider.ModelConfig{ConversationSource: tc.source})}
			if tc.name == "acp-return" {
				eng.attachmentHome = t.TempDir()
				input.Provider, input.Model = saveTestACP(t, db, buildLocalAgentFixture(t)), "flash"
				input.ModelConfig = mustJSON(provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: tc.source}})
				if _, err := db.UpdateSession(ctx, "source", store.SessionUpdate{Provider: &input.Provider, Model: &input.Model}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.BeginTurn(ctx, input); err != nil {
				t.Fatal(err)
			}
			target, err := db.GetSession(ctx, "target")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.AssignAssistantTask(ctx, store.AssignAssistantTaskInput{AssistantSessionID: "source", SourceTurnID: "source-turn", CallID: "send", Title: "Work", Session: target, CollectResult: &collect, Input: store.QueueInputInput{SessionID: "target", ClientMessageID: "work", Text: "Do work", Provider: "capture", Model: "test", Mode: store.ModeWork}}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: "target", TurnID: "work-turn", UserMessageID: "work-message"}); err != nil {
				t.Fatal(err)
			}
			for _, turnID := range []string{"source-turn", "work-turn"} {
				if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: turnID, Status: store.TurnCompleted, AssistantParts: []store.ContentPart{{Type: store.ContentPartText, Text: "Task finished"}}}); err != nil {
					t.Fatal(err)
				}
			}
			eng.AssignedWorkChanged()
			eng.Wait()
			requests := client.snapshot()
			if tc.name == "acp-return" {
				page, err := db.ListTurnsPage(ctx, "source", "", 3)
				if err != nil || len(page.Turns) != 2 || page.Turns[1].Provider != input.Provider || page.Turns[1].Status != store.TurnCompleted {
					t.Fatalf("ACP result wake: %+v %v", page, err)
				}
			} else if len(requests) != map[bool]int{false: 0, true: 1}[collect] {
				t.Fatal("unexpected source wake", collect, len(requests))
			}
			if tc.source == remoteConversationSource {
				if requests[0].Config.ConversationSource != remoteConversationSource {
					t.Fatal("result wake lost remote origin", requests[0].Config)
				}
				for _, def := range requests[0].Tools {
					if tool.IsSessionTool(def.Name) {
						t.Fatal("result wake expanded remote access", def.Name)
					}
				}
			}
			runs, err := db.ListAssistantTaskRuns(ctx, "source")
			if err != nil || len(runs) != 1 || runs[0].ResultCollected != collect || runs[0].Status != "completed" {
				t.Fatal("incorrect collection outcome", runs, err)
			}
			if _, err := db.ArchiveSession(ctx, "target"); err != nil {
				t.Fatal(err)
			}
			read := eng.executeAllowedTool(ctx, "source", "", store.ModeWork, tool.Call{CallID: "receipt", Name: tool.SessionRead, Args: mustJSON(map[string]string{"session_id": "target", "task_id": runs[0].TaskID})})
			if !read.Ok || !strings.Contains(read.Content, `"status":"completed"`) {
				t.Fatal("archiving the target hid the source's own receipt", read)
			}
			body := eng.executeAllowedTool(ctx, "source", "", store.ModeWork, tool.Call{CallID: "body", Name: tool.SessionRead, Args: json.RawMessage(`{"session_id":"target"}`)})
			if body.Ok {
				t.Fatal("receipt access exposed archived history", body)
			}
		})
	}
}
