package sqlitestore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/store"
)

func TestAssistantTaskLifecycleAndExactResults(t *testing.T) {
	s, path := openTestStore(t)
	ctx := context.Background()
	p, err := s.OpenAssistant(ctx, "小布", "mock", "mock", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := p.Assistant.SessionID
	beginTestTurn(t, s, sid, "source", "source-msg", "source-client")
	work := &store.Session{ID: "work", Title: "Assigned work", Provider: "mock", Model: "mock"}
	in := store.AssignAssistantTaskInput{AssistantSessionID: sid, SourceTurnID: "source", CallID: "dispatch", Title: work.Title, Session: work, CreateSession: true, Input: store.QueueInputInput{SessionID: work.ID, ClientMessageID: "assigned-input", Text: "Original task", Provider: "mock", Model: "mock", Mode: store.ModeChat}}
	assigned, err := s.AssignAssistantTask(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, err := s.AssignAssistantTask(ctx, in); err != nil || duplicate.TaskID != assigned.TaskID {
		t.Fatal("dispatch not idempotent", duplicate, err)
	}
	if parent, err := s.ParentSessionID(ctx, work.ID); err != nil || parent != "" {
		t.Fatal("work must remain a root", parent, err)
	}
	if created, err := s.GetSession(ctx, work.ID); err != nil || created.ActiveMode != store.ModeChat || created.ModeLease != store.ModeLeaseNone {
		t.Fatal("work defaults must satisfy the session contract", created, err)
	}
	sessions, err := s.ListSessions(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].ID != work.ID {
		t.Fatal("work missing from ordinary list", sessions, err)
	}
	if err := s.CreateChildSession(ctx, work.ID, &store.Session{ID: "work-child", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal("work cannot use subsessions", err)
	}
	other := in
	other.CallID = "wrong-follow-up"
	other.TaskID = assigned.TaskID
	other.Session = &store.Session{ID: "other-work", Provider: "mock", Model: "mock"}
	other.Input.SessionID = "other-work"
	other.Input.ClientMessageID = "another-input"
	if _, err := s.AssignAssistantTask(ctx, other); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("follow-up accepted a different target", err)
	}
	if _, err := s.GetSession(ctx, "other-work"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("failed admission created a phantom session", err)
	}
	if _, err := s.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: work.ID, TurnID: "assigned-turn", UserMessageID: "assigned-msg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTurn(ctx, store.FinishTurnInput{TurnID: "assigned-turn", Status: store.TurnCompleted, AssistantParts: store.TextPart("EXACT_ASSIGNED_RESULT")}); err != nil {
		t.Fatal(err)
	}
	beginTestTurn(t, s, work.ID, "manual-turn", "manual-msg", "manual-client")
	if _, err := s.FinishTurn(ctx, store.FinishTurnInput{TurnID: "manual-turn", Status: store.TurnCompleted, AssistantParts: store.TextPart("UNRELATED_LATER_REPLY")}); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.CollectAssistantTaskResults(ctx, sid); err != nil || !changed {
		t.Fatal("result not collected", err)
	}
	msg, err := s.GetMessage(ctx, sid, "assistant_task_result_assigned-turn")
	if err != nil || !strings.Contains(msg.Text, "EXACT_ASSIGNED_RESULT") || strings.Contains(msg.Text, "UNRELATED_LATER_REPLY") {
		t.Fatal("wrong execution reported", msg, err)
	}
	if changed, err := s.CollectAssistantTaskResults(ctx, sid); err != nil || changed {
		t.Fatal("duplicate result collection", err)
	}
	follow := in
	follow.TaskID = assigned.TaskID
	follow.CreateSession = false
	follow.CallID = "follow-up"
	follow.Input.ClientMessageID = "follow-input"
	follow.Input.Text = "Continue this task"
	continued, err := s.AssignAssistantTask(ctx, follow)
	if err != nil || continued.TaskID != assigned.TaskID || continued.SessionID != work.ID {
		t.Fatal("follow-up lost identity", continued, err)
	}
	// Finish this queued follow-up as failed; its own status/result must survive restart.
	if _, err := s.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: work.ID, TurnID: "follow-turn", UserMessageID: "follow-msg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTurn(ctx, store.FinishTurnInput{TurnID: "follow-turn", Status: store.TurnFailed, Error: "validation failed"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if created, err := s.IsAssistantCreatedSession(ctx, sid, work.ID); err != nil || !created {
		t.Fatal("restart lost creation origin", created, err)
	}
	runs, err := s.ListAssistantTaskRuns(ctx, sid)
	if err != nil || len(runs) != 2 || runs[1].Status != "failed" || runs[1].Summary != "validation failed" {
		t.Fatal("restart lost exact task runs", runs, err)
	}
	if _, err := s.CollectAssistantTaskResults(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetMessage(ctx, sid, "assistant_task_result_follow-turn"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginSystemTurn(ctx, store.BeginSystemTurnInput{SessionID: work.ID, TurnID: "retry-turn", RetryOfTurnID: "follow-turn", ClientMessageID: "retry-client", SystemMessageID: "retry-message", Text: "retry assigned execution"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTurn(ctx, store.FinishTurnInput{TurnID: "retry-turn", Status: store.TurnCompleted, AssistantParts: store.TextPart("RETRIED_ASSIGNED_RESULT")}); err != nil {
		t.Fatal(err)
	}
	runs, err = s.ListAssistantTaskRuns(ctx, sid)
	if err != nil || runs[1].TurnID != "retry-turn" || runs[1].Status != "completed" || runs[1].ResultCollected {
		t.Fatal("explicit retry not tracked as the same assigned execution", runs, err)
	}
	if changed, err := s.CollectAssistantTaskResults(ctx, sid); err != nil || !changed {
		t.Fatal("retry result not collected", err)
	}
	if msg, err := s.GetMessage(ctx, sid, "assistant_task_result_retry-turn"); err != nil || !strings.Contains(msg.Text, "RETRIED_ASSIGNED_RESULT") {
		t.Fatal("retry result missing", msg, err)
	}
	if err := s.DeleteAssistant(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, work.ID); err != nil {
		t.Fatal("independent work was deleted with assistant", err)
	}
	if runs, err := s.ListAssistantTaskRuns(ctx, work.ID); err != nil || len(runs) != 0 {
		t.Fatal("assignment metadata survived assistant deletion", runs, err)
	}
}

func TestAssistantTaskParallelSessionsAndOrderedInputs(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	p, err := s.OpenAssistant(ctx, "小布", "mock", "mock", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	assistantID := p.Assistant.SessionID
	beginTestTurn(t, s, assistantID, "source", "source-msg", "source-client")
	dispatch := func(title, target string, create bool) *store.AssistantTaskRun {
		t.Helper()
		session := &store.Session{ID: target, Provider: "mock", Model: "mock"}
		if !create {
			var err error
			if session, err = s.GetSession(ctx, target); err != nil {
				t.Fatal(err)
			}
		}
		run, err := s.AssignAssistantTask(ctx, store.AssignAssistantTaskInput{
			AssistantSessionID: assistantID, SourceTurnID: "source", CallID: title, Title: title,
			Session: session, CreateSession: create,
			Input: store.QueueInputInput{SessionID: target, ClientMessageID: title, Text: title, Provider: "mock", Model: "mock", Mode: store.ModeChat},
		})
		if err != nil || run.Status != "queued" {
			t.Fatal("dispatch", title, run, err)
		}
		return run
	}
	start := func(run *store.AssistantTaskRun) {
		t.Helper()
		res, err := s.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: run.SessionID, TurnID: run.Title + "-turn", UserMessageID: run.Title + "-msg"})
		if err != nil || res.Turn.ClientMessageID != run.ClientMessageID {
			t.Fatal("wrong queue head", run.Title, res, err)
		}
	}
	finish := func(run *store.AssistantTaskRun) {
		t.Helper()
		_, err := s.FinishTurn(ctx, store.FinishTurnInput{TurnID: run.Title + "-turn", Status: store.TurnCompleted, AssistantParts: store.TextPart(run.Title + " result")})
		if err != nil {
			t.Fatal(err)
		}
	}
	a := dispatch("alpha", "work-a", true)
	start(a)
	b := dispatch("bravo", "work-b", true)
	start(b)
	next := dispatch("charlie", a.SessionID, false)
	last := dispatch("delta", a.SessionID, false)
	runs, err := s.ListAssistantTaskRuns(ctx, assistantID)
	if err != nil || len(runs) != 4 || runs[0].Status != "running" || runs[1].Status != "running" || runs[2].Status != "queued" || runs[3].Status != "queued" {
		t.Fatal("independent execution or queue lost", runs, err)
	}
	if _, err := s.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: a.SessionID, TurnID: "too-early", UserMessageID: "too-early"}); !errors.Is(err, store.ErrTurnRunning) {
		t.Fatal("second turn started in a busy conversation", err)
	}
	finish(b)
	finish(a)
	start(next)
	finish(next)
	start(last)
	steered := dispatch("echo", last.SessionID, false)
	if _, err := s.SteerQueuedInput(ctx, store.SteerQueuedInputInput{SessionID: last.SessionID, TurnID: "delta-turn", ClientMessageID: steered.ClientMessageID, UserMessageID: "steered-msg"}); err != nil {
		t.Fatal(err)
	}
	finish(last)
	if changed, err := s.CollectAssistantTaskResults(ctx, assistantID); err != nil || !changed {
		t.Fatal("collect", err)
	}
	for _, run := range []*store.AssistantTaskRun{a, b, next, last} {
		turn := run.Title + "-turn"
		msg, err := s.GetMessage(ctx, assistantID, "assistant_task_result_"+turn)
		if err != nil || !strings.Contains(msg.Text, "task "+run.TaskID+",") || !strings.Contains(msg.Text, "session "+run.SessionID+", dispatched input "+run.ClientMessageID+", turn "+turn+",") || !strings.HasSuffix(msg.Text, "\n"+run.Title+" result") {
			t.Fatal("receipt did not match its assignment", run.Title, msg, err)
		}
	}
	shared, err := s.GetMessage(ctx, assistantID, "assistant_task_result_delta-turn_echo")
	if err != nil || !strings.Contains(shared.Text, "task "+steered.TaskID+",") || !strings.Contains(shared.Text, "dispatched input echo, turn delta-turn,") || !strings.HasSuffix(shared.Text, "\ndelta result") {
		t.Fatal("steered assignment lost its own receipt for the shared turn", shared, err)
	}
	if changed, err := s.CollectAssistantTaskResults(ctx, assistantID); err != nil || changed {
		t.Fatal("duplicate receipt", err)
	}
}

func TestAssistantTasksRejectForeignCallsAndReportCancelledQueue(t *testing.T) {
	s, _ := openTestStore(t)
	ctx := context.Background()
	p, err := s.OpenAssistant(ctx, "小布", "mock", "mock", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	sid := p.Assistant.SessionID
	beginTestTurn(t, s, sid, "source", "source-msg", "source-client")
	createTestSession(t, s, "ordinary")
	beginTestTurn(t, s, "ordinary", "ordinary-turn", "ordinary-msg", "ordinary-client")
	in := store.AssignAssistantTaskInput{AssistantSessionID: "ordinary", SourceTurnID: "ordinary-turn", CallID: "fake", Title: "Fake", Session: &store.Session{ID: "work", Provider: "mock", Model: "mock"}, CreateSession: true, Input: store.QueueInputInput{SessionID: "work", ClientMessageID: "assigned-input", Text: "task", Provider: "mock", Model: "mock", Mode: store.ModeChat}}
	if _, err := s.AssignAssistantTask(ctx, in); !errors.Is(err, store.ErrAssistantToolUnavailable) {
		t.Fatal("foreign dispatch accepted", err)
	}
	in.AssistantSessionID = sid
	in.SourceTurnID = "source"
	run, err := s.AssignAssistantTask(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	status := store.QueuedInputCancelled
	if _, err := s.UpdateQueuedInput(ctx, store.UpdateQueuedInputInput{SessionID: "work", ClientMessageID: run.ClientMessageID, Status: &status}); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.CollectAssistantTaskResults(ctx, sid); err != nil || !changed {
		t.Fatal("cancelled queue not reportable", err)
	}
	msg, err := s.GetMessage(ctx, sid, run.ResultMessageID())
	if err != nil || !strings.Contains(msg.Text, "status cancelled") {
		t.Fatal("cancel status missing", msg, err)
	}
}
