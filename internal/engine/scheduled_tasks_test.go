package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestScheduledToolConflictReturnsCurrentDefinition(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{SessionID: "root", RequestID: "conflict", Name: "Original", Prompt: "Private task instructions", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
	if err != nil {
		t.Fatal(err)
	}
	name := "Changed"
	current, err := eng.UpdateScheduledTask(ctx, task.ID, store.ScheduledTaskUpdate{Revision: task.Revision, Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"action": "delete", "taskID": task.ID, "revision": task.Revision})
	call := tool.Call{Name: tool.ScheduledTask, Args: args}
	result := eng.executeScheduledTask(ctx, "root", "turn", call)
	var detail struct {
		Error           string              `json:"error"`
		CurrentRevision int64               `json:"currentRevision"`
		Current         store.ScheduledTask `json:"current"`
		Executed        bool                `json:"executed"`
	}
	if err := json.Unmarshal([]byte(result.Content), &detail); err != nil || result.Ok || detail.Error != "schedule_conflict" || detail.CurrentRevision != current.Revision || detail.Current.Name != name || detail.Executed {
		t.Fatalf("missing tool conflict snapshot: %+v %v", result, err)
	}
	if err := st.CreateSession(ctx, &store.Session{ID: "other", Provider: "mock", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	result = eng.executeScheduledTask(ctx, "other", "turn", call)
	if result.Ok || strings.Contains(result.Content, "Private task instructions") || strings.Contains(result.Content, "currentRevision") {
		t.Fatalf("cross-session conflict leaked definition: %+v", result)
	}
}

func TestScheduledNewSessionRequiresApprovalAndReusesSession(t *testing.T) {
	ctx := context.Background()
	client := &capabilityClient{}
	eng, st, _ := newCollaborationEngine(t, client)
	in := store.ScheduledTaskCreate{RequestID: "new", Name: "Local report", Prompt: "Read local files", NewSession: &store.ScheduledTaskNewSession{Provider: client.Name(), Model: "model"}, Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}}
	task, err := eng.CreateScheduledTask(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.GrantComputerApp(ctx, "root", "com.example.Editor"); err != nil {
		t.Fatal(err)
	}
	if granted, err := st.HasComputerAppGrant(ctx, task.SessionID, "com.example.Editor"); err != nil || granted {
		t.Fatalf("new session inherited another session's grant: %v %v", granted, err)
	}
	if parent, err := st.ParentSessionID(ctx, task.SessionID); err != nil || parent != "" {
		t.Fatalf("task target must be a root session: %q %v", parent, err)
	}
	sub, unsubscribe := eng.hub.Subscribe(task.SessionID)
	defer unsubscribe()
	run, err := eng.RunScheduledTask(ctx, task.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	var approvalID string
	deadline := time.After(3 * time.Second)
	for approvalID == "" {
		select {
		case ev := <-sub:
			if ev.Kind == event.ApprovalRequested {
				approvalID = ev.ApprovalID
			}
		case <-deadline:
			t.Fatal("scheduled execution bypassed or failed to surface approval")
		}
	}
	view, err := eng.ScheduledRun(ctx, run.ScheduledTaskRun)
	if err != nil || view.Status != "awaiting_approval" || view.AttentionID != approvalID {
		t.Fatalf("approval not tracked: %+v %v", view, err)
	}
	if _, err := eng.RunScheduledTask(ctx, task.ID, "blocked"); !errors.Is(err, store.ErrScheduledTaskBusy) {
		t.Fatalf("overlap while awaiting approval: %v", err)
	}
	if err := eng.ApproveApproval(ctx, "root", approvalID, ApprovalScopeSession, nil); !errors.Is(err, ErrApprovalNotFound) {
		t.Fatalf("wrong session accepted approval: %v", err)
	}
	if err := eng.ApproveApproval(ctx, task.SessionID, approvalID, ApprovalScopeSession, []string{t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	view, err = eng.ScheduledRun(ctx, run.ScheduledTaskRun)
	if err != nil || view.Status != "completed" {
		t.Fatalf("approved task did not finish: %+v %v", view, err)
	}
	again, err := eng.RunScheduledTask(ctx, task.ID, "second")
	if err != nil || again.SessionID != task.SessionID {
		t.Fatalf("run changed session: %+v %v", again, err)
	}
	eng.Wait()
	sessions, _ := st.ListSessions(ctx, store.SessionListOptions{Scope: store.SessionListAll})
	if len(sessions) != 2 {
		t.Fatalf("runs created extra sessions: %d", len(sessions))
	}
}

func TestScheduledTaskQueueRecoveryAndSkip(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"waiting"}), mock.WithDelay(time.Second)))
	_, err := eng.Submit(ctx, SubmitInput{SessionID: "root", ClientMessageID: "foreground", Text: "Already working"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Cancel("root") })
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{SessionID: "root", RequestID: "create", Name: "Check", Prompt: "Check independently", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunScheduledTask(ctx, task.ID, "manual-1")
	if err != nil || run.Status != "queued" {
		t.Fatalf("busy session queue: %+v %v", run, err)
	}
	if _, err = eng.RunScheduledTask(ctx, task.ID, "manual-2"); !errors.Is(err, store.ErrScheduledTaskBusy) {
		t.Fatalf("overlap admitted: %v", err)
	}
	same, err := eng.RunScheduledTask(ctx, task.ID, "manual-1")
	if err != nil || same.ID != run.ID {
		t.Fatal("manual replay duplicated", err)
	}
	// Simulate the accepted input being persisted while its handoff acknowledgement was lost.
	copy := *run.ScheduledTaskRun
	copy.Handoff = "pending"
	if err = eng.submitScheduledRun(ctx, &copy); err != nil {
		t.Fatal(err)
	}
	queued, _ := st.ListQueuedInputs(ctx, "root")
	if len(queued) != 1 {
		t.Fatalf("recovery duplicated queue: %d", len(queued))
	}
	if err = eng.scheduledTick(ctx, *task.NextAt, false); err != nil {
		t.Fatal(err)
	}
	views, err := eng.ScheduledTasks(ctx, "root", false)
	if err != nil || views[0].LatestRun.Reason != "busy" || views[0].ActiveRun.ID != run.ID {
		t.Fatalf("skipped cycle hid active run: %+v %v", views, err)
	}
}

func TestScheduledTaskTracksQuestionsAnswersAndRetry(t *testing.T) {
	ctx := context.Background()
	eng, st, _, sid := newTestEngine(t)
	defer eng.Stop()
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{SessionID: sid, RequestID: "create", Name: "Question", Prompt: "Ask", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.AcceptScheduledTask(ctx, task.ID, store.ScheduledTaskAccept{Revision: task.Revision, RequestID: "manual", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	begin := func(id, client string) {
		t.Helper()
		if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: id, UserMessageID: "message_" + id, ClientMessageID: client, UserText: "input"}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(id string, status store.TurnStatus, parts []store.ContentPart) {
		t.Helper()
		if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: status, AssistantParts: parts}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(status, turn string) {
		t.Helper()
		v, err := eng.ScheduledRun(ctx, run)
		if err != nil || v.Status != status || v.TurnID != turn {
			t.Fatalf("run=%+v err=%v want=%s %s", v, err, status, turn)
		}
	}
	begin("original", run.ClientMessageID)
	deadline := time.Now().Add(time.Minute)
	eng.inputRequests = map[string]*pendingUserInput{sid + ":original:q": {UserInputRequest: UserInputRequest{ID: "original:q", SessionID: sid, TurnID: "original", Status: "waiting", Deadline: &deadline}, ctx: ctx, wake: make(chan struct{}, 1)}}
	check("awaiting_input", "original")
	finish("original", store.TurnCompleted, []store.ContentPart{{Type: store.ContentPartToolUse, Name: tool.RequestUserInput, CallID: "q", Args: json.RawMessage(`{"title":"question"}`)}, {Type: store.ContentPartToolResult, Name: tool.RequestUserInput, CallID: "q", Content: `{"requestID":"original:q","status":"timeout"}`}})
	eng.inputRequests = nil
	begin("unrelated", "unrelated")
	finish("unrelated", store.TurnCompleted, nil)
	check("awaiting_input", "original")
	begin("answer", "input-flow-original:q")
	finish("answer", store.TurnFailed, nil)
	check("failed", "answer")
	if _, err := st.BeginSystemTurn(ctx, store.BeginSystemTurnInput{SessionID: sid, TurnID: "retry", RetryOfTurnID: "answer", SystemMessageID: "retry_message", ClientMessageID: "retry_client", Text: "retry"}); err != nil {
		t.Fatal(err)
	}
	finish("retry", store.TurnCompleted, nil)
	check("completed", "retry")
	if _, err := st.ArchiveSession(ctx, sid); err != nil {
		t.Fatal(err)
	}
	check("completed", "retry")
}

func TestScheduledTaskMissedAndAcceptedBeforeRestart(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"done"})))
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, id := range []string{"missed", "accepted"} {
		task, err := store.PrepareScheduledTask(store.ScheduledTaskCreate{SessionID: "root", RequestID: id, Name: id, Prompt: id, Schedule: store.TaskSchedule{Kind: "once", Timezone: "UTC"}, DelaySeconds: 60}, now)
		if err != nil {
			t.Fatal(err)
		}
		task, err = st.CreateScheduledTask(ctx, task, nil)
		if err != nil {
			t.Fatal(err)
		}
		if id == "accepted" {
			if _, err = st.AcceptScheduledTask(ctx, task.ID, store.ScheduledTaskAccept{Revision: task.Revision, ExpectedNextAt: task.NextAt, Now: now.Add(time.Minute)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := eng.scheduledTick(ctx, now.Add(2*time.Minute), true); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	if err := eng.scheduledTick(ctx, now.Add(3*time.Minute), true); err != nil {
		t.Fatal(err)
	}
	views, err := eng.ScheduledTasks(ctx, "root", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range views {
		if v.NextAt != nil || v.State != "ended" {
			t.Fatalf("once not ended: %+v", v)
		}
		want := "completed"
		if v.Name == "missed" {
			want = "skipped"
		}
		if v.LatestRun == nil || v.LatestRun.Status != want {
			t.Fatalf("%s run=%+v", v.Name, v.LatestRun)
		}
		runs, _ := st.ListScheduledTaskRuns(ctx, v.ID, 50, 0)
		if len(runs) != 1 {
			t.Fatal("duplicate after restart")
		}
	}
}

func TestScheduledTaskUsesConfiguredACP(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	eng.attachmentHome = t.TempDir()
	id := saveTestACP(t, st, buildLocalAgentFixture(t))
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{RequestID: "custom", NewSession: &store.ScheduledTaskNewSession{Provider: id, Model: "pro"}, Name: "Check", Prompt: "scheduled check", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.scheduledTick(ctx, *task.NextAt, false); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	tasks, err := eng.ScheduledTasks(ctx, task.SessionID, false)
	if err != nil || len(tasks) != 1 || tasks[0].LatestRun == nil || tasks[0].LatestRun.Status != "completed" {
		t.Fatalf("scheduled ACP run: %+v %v", tasks, err)
	}
	run := tasks[0].LatestRun
	turn, _, err := st.LookupSubmission(ctx, run.SessionID, run.ClientMessageID)
	if err != nil || turn == nil || turn.Provider != id || turn.Model != "pro" {
		t.Fatalf("scheduled ACP model: %+v %v", turn, err)
	}
}

func TestScheduledTaskUsesCurrentPuddyModel(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	eng.attachmentHome = t.TempDir()
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	p, err := st.OpenAssistant(ctx, "Puddy", acp.Provider, "flash", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{RequestID: "agy", SessionID: p.Assistant.SessionID, Name: "Check", Prompt: "scheduled check", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.scheduledTick(ctx, *task.NextAt, false); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	tasks, err := eng.ScheduledTasks(ctx, p.Assistant.SessionID, false)
	if err != nil || len(tasks) != 1 || tasks[0].LatestRun == nil {
		t.Fatalf("schedule history: %+v %v", tasks, err)
	}
	run := tasks[0].LatestRun
	if run.Source != "scheduled" || run.Status != "completed" {
		t.Fatalf("timer did not execute: %+v", run)
	}
	turn, _, err := st.LookupSubmission(ctx, run.SessionID, run.ClientMessageID)
	if err != nil || turn == nil || turn.Provider != acp.Provider || turn.Model != "flash" {
		t.Fatalf("scheduled model: %+v %v", turn, err)
	}

	eng.codexAccounts = codexaccount.New(t.TempDir(), nil)
	codex, model := codexaccount.Provider, "fixture"
	if _, err := st.UpdateSession(ctx, run.SessionID, store.SessionUpdate{Provider: &codex, Model: &model}); err != nil {
		t.Fatal(err)
	}
	if err := eng.scheduledTick(ctx, *tasks[0].NextAt, false); err != nil {
		t.Fatal(err)
	}
	runs, err := st.ListScheduledTaskRuns(ctx, task.ID, 2, 0)
	if err != nil || len(runs) != 2 || runs[0].Handoff != "failed" || runs[0].Reason != "Codex requires a manual start for scheduled tasks" {
		t.Fatalf("scheduled Codex refusal: %+v %v", runs, err)
	}
}

func TestScheduledTaskRunToolQueuesAntigravityOnItsOwnConversation(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	eng.attachmentHome = t.TempDir()
	eng.localAgentPaths = []string{buildLocalAgentFixture(t)}
	agy, model := acp.Provider, "flash"
	if _, err := st.UpdateSession(ctx, "root", store.SessionUpdate{Provider: &agy, Model: &model}); err != nil {
		t.Fatal(err)
	}
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{RequestID: "review", SessionID: "root", Name: "Check", Prompt: "check now", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
	if err != nil {
		t.Fatal(err)
	}
	parent := &resolvedModel{providerName: agy, model: model, config: provider.ModelConfig{LocalAgent: &provider.LocalAgentConfig{Source: "desktop"}}}
	if err := parent.refreshConfigJSON(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "root", TurnID: "parent", ClientMessageID: "user", UserMessageID: "input", Provider: agy, Model: model, ModelConfig: parent.configJSON, UserText: "run the existing task now"}); err != nil {
		t.Fatal(err)
	}
	callCtx := context.WithValue(ctx, parentTurnModelKey{}, parent)
	args, _ := json.Marshal(map[string]string{"action": "run", "taskID": task.ID})
	reply := eng.executeScheduledTask(callCtx, "root", "parent", tool.Call{Name: tool.ScheduledTask, CallID: "run", Args: args})
	var body struct{ Result ScheduledRunView }
	if !reply.Ok || json.Unmarshal([]byte(reply.Content), &body) != nil || body.Result.Status != "queued" {
		t.Fatalf("run now should queue behind its caller: %+v", reply)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "parent", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	eng.TryDrainQueued("root")
	eng.Wait()
	executed, _, err := st.LookupSubmission(ctx, "root", body.Result.ClientMessageID)
	if err != nil || executed == nil || executed.Provider != agy || executed.Status != store.TurnCompleted {
		t.Fatalf("queued agy task: %+v %v", executed, err)
	}
}

func TestScheduledTaskManualConsumesOnce(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New(mock.WithScript([]string{"done"})))
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{SessionID: "root", RequestID: "once", Name: "Once", Prompt: "Check now", Schedule: store.TaskSchedule{Kind: "once", Timezone: "UTC"}, DelaySeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RunScheduledTask(ctx, task.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	if err := eng.scheduledTick(ctx, *task.NextAt, false); err != nil {
		t.Fatal(err)
	}
	runs, err := st.ListScheduledTaskRuns(ctx, task.ID, 50, 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("manual run fired again at original time: %d %v", len(runs), err)
	}
	updated, _ := st.GetScheduledTask(ctx, task.ID)
	if updated.NextAt != nil {
		t.Fatal("once cursor not consumed")
	}
}
