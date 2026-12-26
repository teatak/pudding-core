package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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

func TestScheduledToolCronRunsAndSkipsOfflineHours(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	defs, err := eng.toolDefinitions(ctx, "root", store.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	def, ok := providerToolDefinition(defs, tool.ScheduledTask)
	if !ok {
		t.Fatal("missing chat schedule tool")
	}
	type schema struct {
		Type       string
		Properties map[string]schema
		Enum       []string
		Items      *schema
		Required   []string
	}
	var input schema
	if err := json.Unmarshal(def.InputSchema, &input); err != nil {
		t.Fatal(err)
	}
	items := input.Properties["tasks"].Items
	if !slices.Contains(input.Properties["action"].Enum, "delete_many") || input.Properties["compact"].Type != "boolean" ||
		items == nil || !slices.Contains(items.Required, "taskID") || !slices.Contains(items.Required, "revision") {
		t.Fatal("chat tool doesn't expose versioned batch deletion")
	}
	fields := input.Properties["schedule"].Properties
	if fields["startsAt"].Type != "string" || fields["endsAt"].Type != "string" {
		t.Fatal("chat tool doesn't expose optional schedule bounds")
	}
	if !slices.Contains(fields["kind"].Enum, "cron") || fields["cron"].Type != "string" {
		t.Fatal("chat tool doesn't expose Cron")
	}

	call := tool.Call{Name: tool.ScheduledTask, CallID: "hourly", Args: json.RawMessage(`{"action":"create","name":"Check","prompt":"Check the project","schedule":{"kind":"cron","timezone":"UTC","cron":"0 * * * *"}}`)}
	result := eng.executeScheduledTask(ctx, "root", "turn", call)
	if !result.Ok {
		t.Fatal(result.Content)
	}
	tasks, err := st.ListScheduledTasks(ctx, "root", false)
	if err != nil || len(tasks) != 1 || tasks[0].Schedule.Cron != "0 * * * *" || tasks[0].NextAt == nil {
		t.Fatalf("hourly task: %+v %v", tasks, err)
	}
	task := tasks[0]
	due := task.CreatedAt.Truncate(time.Hour).Add(time.Hour)
	if !task.NextAt.Equal(due) {
		t.Fatalf("next = %v, want %v", task.NextAt, due)
	}
	if err := eng.scheduledTick(ctx, due.Add(3*time.Hour+time.Minute), true); err != nil {
		t.Fatal(err)
	}
	runs, err := eng.ScheduledRuns(ctx, task.ID, 5, 0)
	if err != nil || len(runs) != 1 || runs[0].Reason != "missed" || runs[0].SkippedCount != 4 {
		t.Fatalf("skipped hours: %+v %v", runs, err)
	}
	next := due.Add(4 * time.Hour)
	if err := eng.scheduledTick(ctx, next.Add(time.Second), false); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	views, err := eng.ScheduledTasks(ctx, "root", false)
	if err != nil || len(views) != 1 || views[0].LatestRun == nil || views[0].NextAt == nil {
		t.Fatalf("task missing: %+v %v", views, err)
	}
	v := views[0]
	if v.LatestRun.Status != "completed" || !v.LatestRun.ScheduledFor.Equal(next) || !v.NextAt.Equal(next.Add(time.Hour)) || v.LatestRun.Schedule.Cron != task.Schedule.Cron {
		t.Fatalf("unexpected hourly run: %+v next %v", v.LatestRun, v.NextAt)
	}
}

func TestScheduledToolCronWindow(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	start := time.Now().UTC().Truncate(time.Hour).Add(48*time.Hour + 2*time.Minute)
	end := start.Add(2*time.Hour + 3*time.Minute)
	args := fmt.Sprintf(`{"action":"create","name":"Check","prompt":"Check progress","schedule":{"kind":"cron","timezone":"UTC","cron":"5 * * * *","startsAt":%q,"endsAt":%q}}`, start.Format(time.RFC3339), end.Format(time.RFC3339))
	result := eng.executeScheduledTask(ctx, "root", "turn", tool.Call{Name: tool.ScheduledTask, CallID: "bounded", Args: json.RawMessage(args)})
	if !result.Ok {
		t.Fatal(result.Content)
	}
	tasks, err := st.ListScheduledTasks(ctx, "root", false)
	if err != nil || len(tasks) != 1 || tasks[0].NextAt == nil || !tasks[0].NextAt.Equal(start.Add(3*time.Minute)) {
		t.Fatalf("window changed the expression: %+v %v", tasks, err)
	}
	task := tasks[0]
	if err := eng.scheduledTick(ctx, start, false); err != nil {
		t.Fatal(err)
	}
	if runs, err := eng.ScheduledRuns(ctx, task.ID, 5, 0); err != nil || len(runs) != 0 {
		t.Fatalf("window start caused an extra trigger: %v %v", runs, err)
	}
	if err := eng.scheduledTick(ctx, end.Add(24*time.Hour), true); err != nil {
		t.Fatal(err)
	}
	views, err := eng.ScheduledTasks(ctx, "root", false)
	if err != nil || len(views) != 1 || views[0].State != "ended" || views[0].NextAt != nil {
		t.Fatalf("schedule didn't end: %+v %v", views, err)
	}
	last := views[0].LatestRun
	if last == nil || last.SkippedCount != 3 || last.SkippedThrough == nil || !last.SkippedThrough.Equal(end) {
		t.Fatalf("missed count outside window: %+v", last)
	}
	if _, err := eng.RunScheduledTask(ctx, task.ID, "manual"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	views, err = eng.ScheduledTasks(ctx, "root", false)
	if err != nil || len(views) != 1 || views[0].State != "ended" || views[0].NextAt != nil {
		t.Fatalf("manual run rearmed the task: %+v %v", views, err)
	}

	// A paused task keeps a stale nextAt because it is not ticked. Simulate
	// saving it before its window closed, then opening the task list today.
	past := start.AddDate(0, 0, -7)
	pastEnd := past.Add(time.Hour)
	rule := store.TaskSchedule{Kind: "cron", Timezone: "UTC", Cron: "5 * * * *", StartsAt: &past, EndsAt: &pastEnd}
	enabled := false
	_, err = st.UpdateScheduledTask(ctx, task.ID, store.ScheduledTaskUpdate{Schedule: &rule, Revision: task.Revision, Enabled: &enabled}, past)
	if err != nil {
		t.Fatal(err)
	}
	views, err = eng.ScheduledTasks(ctx, "root", false)
	if err != nil || len(views) != 1 || views[0].State != "ended" {
		t.Fatalf("expired task still offered resume: %+v %v", views, err)
	}
}

func TestScheduledToolDeleteMany(t *testing.T) {
	ctx := context.Background()
	eng, st := newDirectToolEngine(t)
	session, err := eng.DebugSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for hour := range 24 {
		name := fmt.Sprintf("Tracker %02d", hour)
		_, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{
			SessionID: session.ID, RequestID: name, Name: name, Prompt: strings.Repeat("Private instructions. ", 30),
			Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: fmt.Sprintf("%02d:00", hour)},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	call := func(args any) []store.ScheduledTask {
		t.Helper()
		result, err := eng.CallTool(ctx, session.ID, store.ModeChat, tool.ScheduledTask, mustJSON(args))
		if err != nil || !result.Ok || strings.Contains(result.Content, "Private instructions") {
			t.Fatalf("schedule tool: %+v %v", result, err)
		}
		view := tool.ModelResultContent(result.Name, true, result.Content, "turn", result.CallID, true)
		var output struct {
			Result []store.ScheduledTask `json:"result"`
		}
		if err := json.Unmarshal([]byte(view), &output); err != nil || len(output.Result) != 24 {
			t.Fatalf("expected 24 items visible to the model: %v %s", err, view)
		}
		return output.Result
	}
	listed := call(map[string]any{"action": "list", "compact": true})
	var refs []store.ScheduledTaskRef
	for _, task := range listed {
		refs = append(refs, store.ScheduledTaskRef{TaskID: task.ID, Revision: task.Revision})
	}
	run, err := st.AcceptScheduledTask(ctx, refs[0].TaskID, store.ScheduledTaskAccept{Revision: refs[0].Revision, RequestID: "manual", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	deleted := call(map[string]any{"action": "delete_many", "tasks": refs})
	for i, task := range deleted {
		if task.ID != refs[i].TaskID || task.Name != listed[i].Name || task.Schedule.Time != listed[i].Schedule.Time || !task.Deleted || task.Enabled {
			t.Fatalf("wrong receipt at %d: %+v", i, task)
		}
	}
	if tasks, err := st.ListScheduledTasks(ctx, session.ID, false); err != nil || len(tasks) != 0 {
		t.Fatalf("tasks left after batch: %v %v", tasks, err)
	}
	if runs, err := st.ListScheduledTaskRuns(ctx, run.TaskID, 10, 0); err != nil || len(runs) != 1 || runs[0].ID != run.ID || runs[0].Handoff != "pending" {
		t.Fatalf("accepted work changed: %+v %v", runs, err)
	}
}

func TestScheduledToolDeleteManyIsAtomicAndScoped(t *testing.T) {
	ctx := context.Background()
	eng, st, _ := newCollaborationEngine(t, mock.New())
	if err := st.CreateSession(ctx, &store.Session{ID: "other", Provider: "mock", Model: "model"}); err != nil {
		t.Fatal(err)
	}
	create := func(sessionID, name string) store.ScheduledTaskRef {
		t.Helper()
		task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{SessionID: sessionID, RequestID: name, Name: name, Prompt: "Check", Schedule: store.TaskSchedule{Kind: "daily", Timezone: "UTC", Time: "09:00"}})
		if err != nil {
			t.Fatal(err)
		}
		return store.ScheduledTaskRef{TaskID: task.ID, Revision: task.Revision}
	}
	first, second, other := create("root", "First"), create("root", "Second"), create("other", "Private")
	paused := false
	if _, err := eng.UpdateScheduledTask(ctx, second.TaskID, store.ScheduledTaskUpdate{Revision: second.Revision, Enabled: &paused}); err != nil {
		t.Fatal(err)
	}
	remove := func(refs ...store.ScheduledTaskRef) tool.Result {
		t.Helper()
		args := mustJSON(map[string]any{"action": "delete_many", "tasks": refs})
		return eng.executeScheduledTask(ctx, "root", "turn", tool.Call{Name: tool.ScheduledTask, Args: args})
	}
	conflict := remove(first, second)
	if conflict.Ok || !strings.Contains(conflict.Content, "schedule_conflict") || !strings.Contains(conflict.Content, second.TaskID) {
		t.Fatalf("missing conflicting definition: %+v", conflict)
	}
	other.Revision++
	if result := remove(first, other); result.Ok || result.Content != store.ErrNotFound.Error() {
		t.Fatalf("foreign task exposed: %+v", result)
	}
	if result := remove(first, first); result.Ok || result.Content != store.ErrInvalidSchedule.Error() {
		t.Fatalf("duplicate accepted: %+v", result)
	}
	if result := remove(); result.Ok {
		t.Fatal("empty batch accepted")
	}
	for _, action := range []string{"delete", "delete_many"} {
		args := mustJSON(map[string]any{"action": action, "taskID": first.TaskID, "revision": first.Revision, "tasks": []store.ScheduledTaskRef{first}})
		result := eng.executeScheduledTask(ctx, "root", "turn", tool.Call{Name: tool.ScheduledTask, Args: args})
		if result.Ok || result.Content != store.ErrInvalidSchedule.Error() {
			t.Fatalf("%s accepted mixed deletion targets: %+v", action, result)
		}
	}
	if task, err := st.GetScheduledTask(ctx, first.TaskID); err != nil || task.Deleted || !task.Enabled || task.Revision != first.Revision {
		t.Fatalf("partial delete: %+v %v", task, err)
	}
	second.Revision++
	if result := remove(second); !result.Ok {
		t.Fatal(result.Content)
	}
	if tasks, err := st.ListScheduledTasks(ctx, "root", false); err != nil || len(tasks) != 1 || tasks[0].ID != first.TaskID {
		t.Fatalf("wrong tasks kept: %+v %v", tasks, err)
	}
	single := mustJSON(map[string]any{"action": "delete", "taskID": first.TaskID, "revision": first.Revision})
	result := eng.executeScheduledTask(ctx, "root", "turn", tool.Call{Name: tool.ScheduledTask, Args: single})
	var receipt struct {
		Result store.ScheduledTask `json:"result"`
	}
	if err := json.Unmarshal([]byte(result.Content), &receipt); err != nil || !result.Ok || !receipt.Result.Deleted || receipt.Result.ID != first.TaskID {
		t.Fatalf("single deletion receipt changed: %+v %v", result, err)
	}
}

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
	eng, st, _ := newCodexFixtureEngine(t)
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

	codex, model, account := codexaccount.Provider, "work-model", "work"
	if _, err := st.UpdateSession(ctx, run.SessionID, store.SessionUpdate{Provider: &codex, Model: &model, CodexAccountID: &account}); err != nil {
		t.Fatal(err)
	}
	if err := eng.scheduledTick(ctx, *tasks[0].NextAt, false); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	runs, err := eng.ScheduledRuns(ctx, task.ID, 2, 0)
	if err != nil || len(runs) != 2 || runs[1].ID != run.ID {
		t.Fatalf("scheduled Codex history: %+v %v", runs, err)
	}
	if runs[0].Source != "scheduled" || runs[0].Status != "completed" {
		t.Fatalf("scheduled Codex run: %+v %s", runs[0], runs[0].Reason)
	}
	turn, _, err = st.LookupSubmission(ctx, run.SessionID, runs[0].ClientMessageID)
	if err != nil || turn == nil || turn.Provider != codex || turn.Model != model {
		t.Fatalf("scheduled Codex model: %+v %v", turn, err)
	}
	var cfg provider.ModelConfig
	if err := json.Unmarshal(turn.ModelConfig, &cfg); err != nil || cfg.LocalAgent == nil || cfg.LocalAgent.Source != scheduledTaskSource || cfg.LocalAgent.AccountID != account {
		t.Fatalf("scheduled Codex account and source: %+v %v", cfg.LocalAgent, err)
	}
	parent := context.WithValue(ctx, parentTurnModelKey{}, &resolvedModel{providerName: codex, config: cfg})
	if choices, err := eng.childModelChoices(parent, run.SessionID, "*"); err != nil || !slices.Contains(choices, codex) {
		t.Fatalf("scheduled Codex delegation: %v %v", choices, err)
	}
	if _, err := eng.RunScheduledTask(WithRequestSource(ctx, "remote"), task.ID, "paired-puddy"); !errors.Is(err, ErrLocalAgentDesktop) {
		t.Fatalf("paired browser launched a Puddy task: %v", err)
	}
}

func TestScheduledCodexCronQueuesConfiguredHandoff(t *testing.T) {
	ctx := context.Background()
	// A hosted planner checks the account's catalog before starting the CLI.
	upstream := http.DefaultTransport
	http.DefaultTransport = contextBudgetTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture-work-account" {
			return nil, fmt.Errorf("unexpected scheduled catalog request: %s", r.URL.Path)
		}
		const models = `{"models":[{"slug":"work-model","visibility":"list"}]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(models))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = upstream })
	eng, st, setAccount := newCodexFixtureEngine(t)
	eng.SetLocalHostEndpoint("http://127.0.0.1")
	setAccount("work")
	task, err := eng.CreateScheduledTask(ctx, store.ScheduledTaskCreate{RequestID: "hourly", Name: "Check progress", Prompt: "account probe",
		NewSession: &store.ScheduledTaskNewSession{Provider: codexaccount.Provider, Model: "work-model"},
		Schedule:   store.TaskSchedule{Kind: "cron", Timezone: "Asia/Singapore", Cron: "5 * * * *"}})
	if err != nil {
		t.Fatal(err)
	}
	setAccount("original")
	mode, lease := store.ModeCode, store.ModeLeaseSession
	s, err := st.UpdateSession(ctx, task.SessionID, store.SessionUpdate{ActiveMode: &mode, ModeLease: &lease,
		ExecutionModel: &store.ExecutionModel{Provider: codexaccount.Provider, Model: "fixture-model", CodexAccountID: "original"}})
	if err != nil || s.CodexAccountID != "work" {
		t.Fatalf("new task lost the account selected at creation: %+v %v", s, err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: s.ID, TurnID: "busy", ClientMessageID: "existing", UserMessageID: "first", UserText: "ongoing work"}); err != nil {
		t.Fatal(err)
	}
	if err := eng.scheduledTick(ctx, *task.NextAt, false); err != nil {
		t.Fatal(err)
	}
	runs, err := eng.ScheduledRuns(ctx, task.ID, 1, 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("scheduled handoff: %+v %v", runs, err)
	}
	if runs[0].Status != "queued" {
		t.Fatalf("scheduled handoff did not queue: %+v %s", runs[0], runs[0].Reason)
	}
	_, queued, err := st.LookupSubmission(ctx, s.ID, runs[0].ClientMessageID)
	if err != nil || queued == nil {
		t.Fatalf("missing queued handoff: %v", err)
	}
	var cfg turnModelConfig
	if err := json.Unmarshal(queued.ModelConfig, &cfg); err != nil || cfg.LocalAgent == nil || cfg.Execution == nil || cfg.Execution.Config.LocalAgent == nil {
		t.Fatalf("missing scheduled model pair: %+v %v", cfg, err)
	}
	executor := cfg.Execution.Config.LocalAgent
	if cfg.LocalAgent.Source != scheduledTaskSource || executor.Source != scheduledTaskSource || cfg.LocalAgent.AccountID != "work" || executor.AccountID != "original" {
		t.Fatalf("scheduled planner %+v, executor %+v", cfg.LocalAgent, executor)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "busy", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	eng.TryDrainQueued(s.ID)
	eng.Wait()
	view, err := eng.ScheduledRun(ctx, runs[0].ScheduledTaskRun)
	if err != nil || view.Status != "completed" {
		t.Fatalf("queued Codex run: %+v %v", view, err)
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
