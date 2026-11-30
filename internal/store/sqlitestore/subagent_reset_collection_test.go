package sqlitestore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/store"
)

func TestSubagentResetAndSendCollectsOnlyTheNewTask(t *testing.T) {
	for _, status := range []store.TurnStatus{store.TurnCompleted, store.TurnFailed, store.TurnCancelled} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			st, in := resetLifecycleFixture(t)
			before, err := st.ListMessages(ctx, "child", 0)
			if err != nil {
				t.Fatal(err)
			}
			in.Input = &store.QueueInputInput{SessionID: "child", ClientMessageID: "fresh", Text: "fresh objective"}
			reset, err := st.ResetSubagent(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			assertNoResult := func() {
				t.Helper()
				if pending, err := st.NextUncollectedChildTurnID(ctx, "parent"); err != nil || pending != "" {
					t.Fatalf("unexpected pending result: pending=%v err=%v", pending, err)
				}
				if events, err := st.CollectChildResults(ctx, "parent"); err != nil || len(events) != 0 {
					t.Fatalf("unexpected collection: events=%v err=%v", events, err)
				}
			}
			assertNoResult() // Neither the checkpoint nor the queued task is a result.
			if _, err := st.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: "child", TurnID: "fresh-turn", UserMessageID: "fresh-input"}); err != nil {
				t.Fatal(err)
			}
			assertNoResult() // A running replacement must still suppress collection.
			parts := []store.ContentPart{
				{Type: store.ContentPartThought, Text: "private reasoning"},
				{Type: store.ContentPartToolUse, Name: "internal_check", CallID: "check", Args: []byte(`{"detail":"private arguments"}`)},
				{Type: store.ContentPartToolResult, Name: "internal_check", CallID: "check", Ok: true, Content: "internal output"},
				{Type: store.ContentPartText, Text: "fresh result"},
			}
			var failure string
			if status == store.TurnFailed {
				failure = "fixture failure"
			}
			if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "fresh-turn", Status: status, Error: failure, AssistantParts: parts}); err != nil {
				t.Fatal(err)
			}
			if pending, err := st.NextUncollectedChildTurnID(ctx, "parent"); err != nil || pending != "fresh-turn" {
				t.Fatalf("real %s result suppressed: pending=%v err=%v", status, pending, err)
			}
			if events, err := st.CollectChildResults(ctx, "parent"); err != nil || len(events) != 1 {
				t.Fatalf("real result must be delivered once: events=%v err=%v", events, err)
			}
			receipt, err := st.GetMessage(ctx, "parent", "collaboration_result_fresh-turn")
			if err != nil || receipt.TurnID != "" || !strings.Contains(receipt.Text, "fresh result") || (failure != "" && !strings.Contains(receipt.Text, failure)) {
				t.Fatalf("missing public result or failure: %+v %v", receipt, err)
			}
			for _, private := range []string{"private reasoning", "internal_check", "private arguments", "internal output"} {
				if strings.Contains(receipt.Text, private) {
					t.Fatalf("receipt contains child internals: %q", receipt.Text)
				}
			}
			if _, err := st.GetMessage(ctx, "parent", "collaboration_result_"+reset.ResetTurnID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("maintenance checkpoint received a task receipt: %v", err)
			}
			assertNoResult()
			after, err := st.ListMessages(ctx, "child", 0)
			if err != nil || len(after) < len(before) || !reflect.DeepEqual(before, after[:len(before)]) {
				t.Fatalf("collecting replacement work changed earlier history: %v", err)
			}
		})
	}
}

func TestCollectedReceiptsFollowWaitResult(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)
	createTestSession(t, st, "parent")
	seedSettledSubagent(t, st, "parent", "one", store.TurnCompleted)
	seedSettledSubagent(t, st, "parent", "two", store.TurnCompleted)
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "parent", TurnID: "wait", ClientMessageID: "req", UserMessageID: "user", UserText: "wait"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendTurnOutput(ctx, store.AppendTurnOutputInput{TurnID: "wait", Parts: []store.ContentPart{
		{Type: store.ContentPartToolUse, CallID: "wait-call", Name: "builtin_subsession_wait", Args: []byte("{}")},
		{Type: store.ContentPartToolResult, CallID: "wait-call", Name: "builtin_subsession_wait", Ok: true, Content: "ready"},
	}}); err != nil {
		t.Fatal(err)
	}
	receipts, err := st.CollectChildResultsForTurn(ctx, "parent", "wait")
	if err != nil || len(receipts) != 2 || receipts[0].TurnIndex != 3 || receipts[1].TurnIndex != 4 {
		t.Fatalf("receipts must follow the wait call/result: %+v %v", receipts, err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "wait", Status: store.TurnCompleted, AssistantParts: store.TextPart("both received")}); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		turn, err := st.GetConversationTurn(ctx, "parent", "wait")
		if err != nil {
			t.Fatal(err)
		}
		page, err := st.ListTurnsPage(ctx, "parent", "", 1)
		if err != nil || len(page.Turns) != 1 {
			t.Fatalf("missing paged turn: %+v %v", page, err)
		}
		for _, messages := range [][]*store.Message{turn.Messages, page.Turns[0].Messages} {
			if len(messages) != 6 || messages[1].Kind != "tool_use" || messages[2].Kind != "tool_result" ||
				messages[3].ID != receipts[0].ID || messages[4].ID != receipts[1].ID || messages[5].Text != "both received" {
				t.Fatalf("unexpected message order: %+v", messages)
			}
		}
	}
	// Recreate a millisecond tie, then verify the same history saved by an
	// older daemon which left both turn-bound receipt indices at zero.
	if _, err := st.db.ExecContext(ctx, `UPDATE messages SET created_at=1000 WHERE turn_id='wait'`); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := st.db.ExecContext(ctx, `UPDATE messages SET turn_index=0 WHERE kind='collaboration_result' AND turn_id='wait'`); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestSubagentFreshContextBudgetSerializesDispatchAndReset(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, _ := openTestStore(t)
	createTestSession(t, st, "parent")
	const candidates = 8
	before := make(map[string][]*store.Message)
	for i := 0; i < candidates; i++ {
		id := fmt.Sprintf("existing-%d", i)
		seedSettledSubagent(t, st, "parent", id, store.TurnCompleted)
		messages, err := st.ListMessages(ctx, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		before[id] = messages
	}
	if _, err := st.CollectChildResults(ctx, "parent"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "parent", TurnID: "request", ClientMessageID: "request", UserMessageID: "request-input", UserText: "one original request"}); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		id    string
		reset bool
		err   error
	}
	outcomes := make(chan outcome, 2*candidates)
	start := make(chan struct{})
	var wg sync.WaitGroup
	resetInput := func(id string) store.SubagentResetInput {
		return store.SubagentResetInput{ParentSessionID: "parent", ParentTurnID: "request", CallID: "reset-" + id, SessionID: id, ExpectedTurnID: id + "-turn"}
	}
	for i := 0; i < candidates; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("existing-%d", i)
			_, err := st.ResetSubagent(ctx, resetInput(id))
			outcomes <- outcome{id: id, reset: true, err: err}
		}(i)
		go func(i int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("new-%d", i)
			_, err := st.DispatchChild(ctx, admissionDispatch("parent", "request", id))
			outcomes <- outcome{id: id, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(outcomes)
	accepted, created := 0, 0
	for result := range outcomes {
		if result.err == nil {
			accepted++
			if result.reset {
				replay, err := st.ResetSubagent(ctx, resetInput(result.id))
				if err != nil || replay == nil || !replay.Duplicate {
					t.Fatalf("reset replay at capacity: %+v %v", replay, err)
				}
			} else {
				created++
				replay, err := st.DispatchChild(ctx, admissionDispatch("parent", "request", result.id))
				if err != nil || replay == nil || !replay.Duplicate {
					t.Fatalf("dispatch replay at capacity: %+v %v", replay, err)
				}
			}
			continue
		}
		if !errors.Is(result.err, store.ErrSubtaskLimit) {
			t.Fatalf("unexpected admission failure: %+v", result)
		}
		if result.reset {
			messages, err := st.ListMessages(ctx, result.id, 0)
			if err != nil || !reflect.DeepEqual(messages, before[result.id]) {
				t.Fatalf("rejected reset changed history: %s %v", result.id, err)
			}
		} else if _, err := st.GetSession(ctx, result.id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("rejected dispatch created an identity: %s %v", result.id, err)
		}
	}
	if accepted != store.SubtaskDispatchLimit {
		t.Fatalf("concurrent admission accepted %d, want %d", accepted, store.SubtaskDispatchLimit)
	}
	if used, err := st.SubagentFreshContextCount(ctx, "parent", "request"); err != nil || used != accepted {
		t.Fatalf("durable budget=%d accepted=%d err=%v", used, accepted, err)
	}
	if children, err := st.ListChildSessions(ctx, "parent"); err != nil || len(children) != candidates+created {
		t.Fatalf("identity count=%d created=%d err=%v", len(children), created, err)
	}
}
