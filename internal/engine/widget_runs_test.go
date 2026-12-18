package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
)

func notificationEngine(t *testing.T) (*Engine, *storetest.Store, context.Context, *WidgetRun) {
	t.Helper()
	e, st, _, sid := newTestEngine(t)
	t.Cleanup(func() { e.Stop(); e.Wait() })
	ctx := plugin.WithRuntimeID(context.Background(), "desktop-test")
	if err := st.CreateSession(ctx, &store.Session{ID: "second", Title: "Second", Provider: "mock", Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}
	return e, st, ctx, openTestWidgetRun(t, e, st, ctx, []WidgetParticipant{{SessionID: sid}, {SessionID: "second"}, {}})
}

func openTestWidgetRun(t *testing.T, e *Engine, st *storetest.Store, ctx context.Context, members []WidgetParticipant) *WidgetRun {
	t.Helper()
	e.widgetRuns.once.Do(func() {}) // Drive the same scheduler deterministically.
	item, err := st.CreateStudioItem(ctx, &store.StudioItem{ID: "widget_test", Kind: "widget", Name: "Shared form", ActiveRevision: strings.Repeat("a", 64), BindingVersion: 1})
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	item, err = st.SaveStudioItemRevision(ctx, &store.StudioItemRevision{ItemID: item.ID, Hash: hash, ClientRequestID: "source", CreatedAt: time.Now()}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = st.PutWidgetBuildReceipt(ctx, item.ID, hash, []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	item.ActiveRevision = hash
	item, err = st.UpdateStudioItem(ctx, item, item.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SelectWidgetPage(ctx, item.ID, "library", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.OpenWidgetPage(ctx, item.ID, "library", hash, "target"); err != nil {
		t.Fatal(err)
	}
	run, err := e.CreateWidgetRun(ctx, item.ID, WidgetRunCreate{TargetID: "target", RevisionHash: item.ActiveRevision, BindingVersion: item.BindingVersion, Participants: members})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestWidgetActionWakesLocalAgents(t *testing.T) {
	e, db, _ := newCodexFixtureEngine(t)
	e.resolver = registry.New(db)
	e.SetLocalHostEndpoint("http://127.0.0.1:1234/local-agent-mcp")
	ctx := plugin.WithRuntimeID(WithRequestSource(t.Context(), "desktop"), "widget-test")
	cli := buildLocalAgentFixture(t)
	e.localAgentPaths = []string{cli}
	custom, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Custom ACP", Command: cli, Args: []string{"--acp"}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	unavailable, err := db.SaveAgent("", config.AgentProfile{DisplayName: "Missing CLI", Command: filepath.Join(t.TempDir(), "missing"), Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sessions := []*store.Session{
		{ID: "codex", Provider: codexaccount.Provider, Model: "fixture-model"},
		{ID: "agy", Provider: acp.Provider, Model: "flash"},
		{ID: "custom", Provider: custom.ID, Model: "flash"},
		{ID: "waiting", Provider: acp.Provider, Model: "flash"},
		{ID: "missing", Provider: unavailable.ID, Model: "flash"},
		{ID: "removed", Provider: "local_agent:removed", Model: "flash"},
	}
	var members []WidgetParticipant
	for _, s := range sessions {
		if err := db.CreateSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		members = append(members, WidgetParticipant{SessionID: s.ID})
	}
	run := openTestWidgetRun(t, e, db, ctx, members)
	// Antigravity consumes the next prompt as a literal answer to ask_question.
	if _, err := e.Submit(ctx, SubmitInput{SessionID: "waiting", ClientMessageID: "ask", Text: "ask-colour"}); err != nil {
		t.Fatal(err)
	}
	e.Wait()
	// Public game state can exceed the per-message history excerpt. The
	// requested action and targeting fields follow that state in the notice.
	data, err := json.Marshal(map[string]string{"board": "board-start" + strings.Repeat(".", 3000) + "board-end"})
	if err != nil {
		t.Fatal(err)
	}
	n := WidgetNotification{ID: "invite", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Topic: "invitation", Message: "Join the fixture", Data: data}
	if _, err := e.NotifyWidgetRun(WithRequestSource(ctx, "remote"), run.ID, n, 1, ""); !errors.Is(err, ErrWidgetRun) {
		t.Fatalf("another source used the desktop runtime: %v", err)
	}
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	e.Wait()
	e.widgetTick(time.Now())
	got, err := e.WidgetRun(ctx, run.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range sessions {
		d := got.Receipts[0].Deliveries[i]
		if s.ID == "removed" {
			if d.Status != "failed" || d.TurnID != "" || !strings.Contains(d.Error, "not configured") {
				t.Fatalf("missing profile: %+v", d)
			}
			continue
		}
		turn, err := db.GetConversationTurn(ctx, s.ID, d.TurnID)
		if err != nil {
			t.Fatalf("%s: %+v, %v", s.ID, d, err)
		}
		if s.ID == "missing" {
			if d.Status != "failed" || d.Error == "" || d.Error != turn.Error {
				t.Fatalf("CLI launch error was lost: %+v", d)
			}
			continue
		}
		if s.ID == "waiting" {
			if d.Status != "failed" || !strings.Contains(d.Error, "waiting for your answer") {
				t.Fatalf("widget request sent as a user answer: %+v", d)
			}
			continue
		}
		if d.Status != "completed" || turn.Provider != s.Provider || turn.Model != s.Model {
			t.Fatalf("%s: %+v, turn %s/%s", s.ID, d, turn.Provider, turn.Model)
		}
		var reply string
		for _, m := range turn.Messages {
			if m.Role == store.RoleAssistant {
				reply += m.Text
			}
		}
		if !strings.Contains(reply, d.MessageID) || !strings.Contains(reply, run.ID) || !strings.Contains(reply, n.ID) {
			t.Fatalf("%s did not receive the action and its notice reference: %q", s.ID, reply)
		}
		for _, field := range []string{"board-start", "board-end", n.Message, d.ParticipantID} {
			if count := strings.Count(reply, field); count != 1 {
				t.Errorf("%s got %q %d times, want exactly once", s.ID, field, count)
			}
		}
	}
	answer, err := e.Submit(ctx, SubmitInput{SessionID: "waiting", ClientMessageID: "answer", Text: "1"})
	if err != nil {
		t.Fatal(err)
	}
	e.Wait()
	turn, err := db.GetConversationTurn(ctx, "waiting", answer.TurnID)
	if err != nil || turn.Status != store.TurnCompleted || !strings.Contains(turn.Messages[len(turn.Messages)-1].Text, "Selected Red") {
		t.Fatalf("pending question did not receive the user's answer: %+v, %v", turn, err)
	}
}

func TestWidgetActionRequiresDesktopForLocalAgents(t *testing.T) {
	e, db, ctx, run := notificationEngine(t)
	e.localAgentPaths = []string{}
	if err := db.CreateSession(ctx, &store.Session{ID: "local", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SetWidgetParticipants(ctx, run.ID, []WidgetParticipant{{SessionID: "local"}}); err != nil {
		t.Fatal(err)
	}
	n := WidgetNotification{ID: "invite", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Message: "Join"}
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	got, err := e.WidgetRun(ctx, run.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	d := got.Receipts[0].Deliveries[0]
	if d.Status != "failed" || d.TurnID != "" || d.Error != ErrLocalAgentDesktop.Error() {
		t.Fatalf("runtime ID alone must not authorize local agents: %+v", d)
	}
}

func TestWidgetRunElapsedTimeAndManualPause(t *testing.T) {
	e, _, ctx, run := notificationEngine(t)
	later := time.Now().Add(2 * time.Hour)
	// Keep the page lease alive, as real desktop heartbeats do.
	e.widgetRuns.entries[run.ID].expires = later.Add(45 * time.Second)
	e.widgetTick(later)
	got, err := e.WidgetRun(ctx, run.ID, false)
	if err != nil || got.Status != "running" {
		t.Fatal("elapsed time paused an active page", got, err)
	}
	if _, err = e.ChangeWidgetRun(ctx, run.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(later)
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "sess_1", ""); !errors.Is(err, ErrWidgetRun) {
		t.Fatal("manual pause did not block participation", err)
	}
	if _, err = e.ChangeWidgetRun(ctx, run.ID, "resume"); err != nil {
		t.Fatal(err)
	}
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "sess_1", ""); err != nil {
		t.Fatal("manual resume failed", err)
	}
}

func TestWidgetRunInternalTurnLimit(t *testing.T) {
	e, _, ctx, run := notificationEngine(t)
	e.widgetRuns.entries[run.ID].calls = 200
	e.widgetTick(time.Now())
	got, err := e.WidgetRun(ctx, run.ID, false)
	if err != nil || got.Status != "paused" || got.Reason != "execution_limit" {
		t.Fatal("internal turn limit was lost", got, err)
	}
	if _, err = e.ChangeWidgetRun(ctx, run.ID, "resume"); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	got, err = e.WidgetRun(ctx, run.ID, false)
	if err != nil || got.Status != "running" || got.Reason != "" {
		t.Fatal("resume did not reset turn count", got, err)
	}
}

func TestWidgetInformScopesAndImmutableReceipts(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	n := WidgetNotification{ID: "started", Audience: WidgetAudience{Kind: "all"}, Delivery: "inform", Topic: "started", Message: "Read the form"}
	got, err := e.NotifyWidgetRun(ctx, run.ID, n, 0, run.Participants[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Receipts) != 1 || len(got.Receipts[0].Deliveries) != 3 || got.Receipts[0].Actor != run.Participants[0].ID {
		t.Fatal(got)
	}
	for _, d := range got.Receipts[0].Deliveries {
		if d.Status != "informed" || d.Active {
			t.Fatal(d)
		}
	}
	e.widgetTick(time.Now())
	e.Wait()
	for _, sid := range []string{"sess_1", "second"} {
		page, err := st.ListTurnsPage(ctx, sid, "", 100)
		if err != nil || len(page.Turns) != 1 || len(page.Turns[0].Messages) != 1 {
			t.Fatal(page, err)
		}
		msg := page.Turns[0].Messages[0]
		if msg.Role != store.RoleUser || !strings.Contains(string(msg.Metadata), "widgetNotification") {
			t.Fatal(msg)
		}
		events, _ := st.EventsAfter(ctx, sid, 0, 100)
		if len(events) != 1 || events[0].Kind != "widget.notice" {
			t.Fatal(events)
		}
	}
	again, err := e.NotifyWidgetRun(ctx, run.ID, n, 42, "")
	if err != nil || again.Receipts[0].StateVersion != 0 {
		t.Fatal("retry mutated receipt", again, err)
	}
	n.Message = "changed"
	if _, err = e.NotifyWidgetRun(ctx, run.ID, n, 0, ""); !errors.Is(err, ErrWidgetRun) {
		t.Fatal("mutable ID accepted", err)
	}
	n.ID = "private"
	n.Audience = WidgetAudience{Kind: "selected", ParticipantIDs: []string{run.Participants[1].ID}}
	if _, err = e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); err != nil {
		t.Fatal(err)
	}
	first, _ := st.ListTurnsPage(ctx, "sess_1", "", 100)
	second, _ := st.ListTurnsPage(ctx, "second", "", 100)
	if len(first.Turns) != 1 || len(second.Turns) != 2 {
		t.Fatal("directed scope leaked")
	}
	n.ID = "bad"
	n.Audience.ParticipantIDs = []string{"unbound"}
	if _, err = e.NotifyWidgetRun(ctx, run.ID, n, 2, ""); err == nil {
		t.Fatal("unknown participant accepted")
	}
	if _, err = e.WidgetRun(plugin.WithRuntimeID(context.Background(), "other-runtime"), run.ID, true); err == nil {
		t.Fatal("other runtime read run")
	}
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "unrelated", ""); err == nil {
		t.Fatal("unrelated session authorized")
	}
	if p, err := e.AuthorizeWidgetRun(ctx, run.ID, "sess_1", ""); err != nil || p.SessionID != "sess_1" {
		t.Fatal(p, err)
	}
}
func TestWidgetActionWaitsForBusySessionAndDoesNotBlockInform(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	busy, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "sess_1", TurnID: "busy", ClientMessageID: "user", UserMessageID: "user", UserText: "Own work"})
	if err != nil {
		t.Fatal(err)
	}
	n := WidgetNotification{ID: "submit", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Topic: "review", Message: "Submit your review"}
	got, err := e.NotifyWidgetRun(ctx, run.ID, n, 3, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Receipts[0].Deliveries) != 3 {
		t.Fatal(got)
	}
	e.widgetTick(time.Now())
	e.Wait()
	e.widgetTick(time.Now())
	got, _ = e.WidgetRun(ctx, run.ID, false)
	ds := got.Receipts[0].Deliveries
	if ds[0].Status != "queued" || ds[1].Status != "completed" || ds[2].Status != "queued" {
		t.Fatalf("wrong per-participant outcomes: %+v %+v %+v", ds[0], ds[1], ds[2])
	}
	n.ID = "info"
	n.Delivery = "inform"
	n.Message = "Additional context"
	if _, err = e.NotifyWidgetRun(ctx, run.ID, n, 4, ""); err != nil {
		t.Fatal(err)
	}
	page, _ := st.ListTurnsPage(ctx, "sess_1", "", 100)
	if len(page.Turns) != 3 {
		t.Fatal("inform blocked behind action", len(page.Turns))
	}
	// Fulfil only the second participant. The first and human remain independently active.
	keep := []WidgetRequestKey{{NotificationID: "submit", ParticipantID: run.Participants[0].ID}, {NotificationID: "submit", ParticipantID: run.Participants[2].ID}}
	if _, err = e.SetWidgetRequests(ctx, run.ID, keep); err != nil {
		t.Fatal(err)
	}
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "second", "submit"); err != nil {
		t.Fatal("fulfilled request blocked participant tools", err)
	}
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "sess_1", "submit"); err != nil {
		t.Fatal(err)
	}
	// Cancel the waiting request before the unrelated turn finishes.
	if _, err = e.SetWidgetRequests(ctx, run.ID, keep[1:]); err != nil {
		t.Fatal(err)
	}
	if _, err = st.FinishTurn(ctx, store.FinishTurnInput{TurnID: busy.Turn.ID, Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	e.Wait()
	got, _ = e.WidgetRun(ctx, run.ID, false)
	if got.Receipts[0].Deliveries[0].TurnID != "" {
		t.Fatal("cancelled request woke model")
	}
	page, _ = st.ListTurnsPage(ctx, "second", "", 100)
	count := 0
	for _, turn := range page.Turns {
		for _, msg := range turn.Messages {
			if msg.Role == store.RoleUser && strings.Contains(msg.Text, "Submit your review") {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatal("wake duplicated canonical input", count)
	}
}
func TestWidgetRunPauseExpiryAndRestartDoNotReplay(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	n := WidgetNotification{ID: "review", Audience: WidgetAudience{Kind: "selected", ParticipantIDs: []string{run.Participants[0].ID}}, Delivery: "request-action", Topic: "review", Message: "Review"}
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ChangeWidgetRun(ctx, run.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	if len(e.running) != 0 {
		t.Fatal("paused run woke model")
	}
	if _, err := e.AuthorizeWidgetRun(ctx, run.ID, "sess_1", "review"); err == nil {
		t.Fatal("paused input accepted")
	}
	e.widgetTick(time.Now().Add(time.Minute))
	if _, err := e.WidgetRun(ctx, run.ID, false); err == nil {
		t.Fatal("expired run retained")
	}
	page, _ := st.ListTurnsPage(ctx, "sess_1", "", 10)
	if len(page.Turns) != 1 {
		t.Fatal("canonical notice lost")
	}
	restarted := New(st, e.hub, e.resolver, st)
	defer restarted.Stop()
	if _, err := restarted.WidgetRun(ctx, run.ID, false); err == nil {
		t.Fatal("run restored after restart")
	}
	if _, err := restarted.AuthorizeWidgetRun(ctx, run.ID, "sess_1", "review"); err == nil {
		t.Fatal("old request survived restart")
	}
}

func TestWidgetPauseCancelsOnlyItsTurnAndRetainsTheRequestForResume(t *testing.T) {
	e, _, ctx, run := notificationEngine(t)
	n := WidgetNotification{ID: "review", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Topic: "review", Message: "Review"}
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 0, ""); err != nil {
		t.Fatal(err)
	}
	// Simulate one admitted run turn and another user's unrelated turn.
	actionCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	unrelatedCtx, unrelatedCancel := context.WithCancel(context.Background())
	defer unrelatedCancel()
	e.running["sess_1"] = newActiveTurn("own-action", cancel)
	e.running["second"] = newActiveTurn("unrelated-turn", unrelatedCancel)
	e.widgetRuns.entries[run.ID].Receipts[0].Deliveries[0].Status = "running"
	e.widgetRuns.entries[run.ID].Receipts[0].Deliveries[0].TurnID = "own-action"
	if _, err := e.ChangeWidgetRun(ctx, run.ID, "pause"); err != nil {
		t.Fatal(err)
	}
	if actionCtx.Err() == nil || unrelatedCtx.Err() != nil {
		t.Fatal("pause cancellation scope incorrect")
	}
	got, _ := e.WidgetRun(ctx, run.ID, false)
	d := got.Receipts[0].Deliveries[0]
	if d.Status != "queued" || !d.Active || d.Attempt != 1 {
		t.Fatal("unfinished request lost", d)
	}
	delete(e.running, "sess_1")
	delete(e.running, "second")
	if _, err := e.ChangeWidgetRun(ctx, run.ID, "resume"); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	e.Wait()
	e.widgetTick(time.Now())
	got, _ = e.WidgetRun(ctx, run.ID, false)
	if got.Receipts[0].Deliveries[0].Status != "completed" {
		t.Fatal("resume failed", got.Receipts[0].Deliveries[0])
	}
}

func TestWidgetSourceRevocationPrecedesSchedulerTick(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	item, err := st.GetStudioItem(ctx, run.ItemID)
	if err != nil {
		t.Fatal(err)
	}
	item.BindingVersion++
	if _, err = st.UpdateStudioItem(ctx, item, item.Revision); err != nil {
		t.Fatal(err)
	}
	n := WidgetNotification{ID: "late", Audience: WidgetAudience{Kind: "all"}, Delivery: "inform", Topic: "late", Message: "No longer authorized"}
	if _, err = e.NotifyWidgetRun(ctx, run.ID, n, 0, ""); err == nil {
		t.Fatal("changed bindings still accepted a notice")
	}
	page, _ := st.ListTurnsPage(ctx, "sess_1", "", 100)
	if len(page.Turns) != 0 {
		t.Fatal("revoked notice entered history")
	}
}

type failingWidgetNoticeStore struct {
	store.Store
	remaining int
}

func (s *failingWidgetNoticeStore) RecordWidgetNotice(ctx context.Context, in store.WidgetNoticeInput) (*store.WidgetNoticeResult, error) {
	if in.SessionID == "sess_1" && s.remaining > 0 {
		s.remaining--
		return nil, errors.New("injected notice write failure")
	}
	return s.Store.RecordWidgetNotice(ctx, in)
}
func TestWidgetNoticePartialFailurePreservesRecipientOrderWithoutDuplicates(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	e.store = &failingWidgetNoticeStore{Store: e.store, remaining: 2}
	for _, id := range []string{"first", "second"} {
		n := WidgetNotification{ID: id, Audience: WidgetAudience{Kind: "all"}, Delivery: "inform", Topic: "update", Message: id}
		if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	first, _ := st.ListTurnsPage(ctx, "sess_1", "", 100)
	second, _ := st.ListTurnsPage(ctx, "second", "", 100)
	if len(first.Turns) != 0 || len(second.Turns) != 2 {
		t.Fatalf("recipient failure leaked or later notice overtook it: %d %d", len(first.Turns), len(second.Turns))
	}
	e.widgetTick(time.Now())
	got, _ := e.WidgetRun(ctx, run.ID, false)
	events, _ := st.EventsAfter(ctx, "sess_1", 0, 100)
	if len(events) != 2 || events[0].UserMessageID != got.Receipts[0].Deliveries[0].MessageID || events[1].UserMessageID != got.Receipts[1].Deliveries[0].MessageID {
		t.Fatal("canonical delivery order changed", events)
	}
	second, _ = st.ListTurnsPage(ctx, "second", "", 100)
	if len(second.Turns) != 2 {
		t.Fatal("retry duplicated successful recipient notice")
	}
}

func TestWidgetResultBroadcastWakesEverySessionOnce(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	busy, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "sess_1", TurnID: "finishing-action", ClientMessageID: "move", UserMessageID: "move", UserText: "Finish the current action"})
	if err != nil {
		t.Fatal(err)
	}
	n := WidgetNotification{ID: "result", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Topic: "result", Summary: "Review complete", Message: "Acknowledge the completed review"}
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, run.Participants[0].ID); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	e.Wait()
	e.widgetTick(time.Now())
	got, _ := e.WidgetRun(ctx, run.ID, false)
	if got.Receipts[0].Deliveries[0].Status != "queued" || got.Receipts[0].Deliveries[1].Status != "completed" {
		t.Fatal(got.Receipts[0].Deliveries)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: busy.Turn.ID, Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	e.Wait()
	e.widgetTick(time.Now())
	// A transport retry cannot start another response or change its summary.
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	e.Wait()
	for _, sid := range []string{"sess_1", "second"} {
		page, err := st.ListTurnsPage(ctx, sid, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		notices, actions := 0, 0
		for _, turn := range page.Turns {
			for _, msg := range turn.Messages {
				if strings.Contains(string(msg.Metadata), "widgetNotification") {
					notices++
					if !strings.Contains(string(msg.Metadata), `"summary":"Review complete"`) || !strings.Contains(msg.Text, "Acknowledge the completed review") {
						t.Fatal(msg)
					}
				}
				if strings.Contains(string(msg.Metadata), "widgetAction") {
					actions++
				}
			}
		}
		if notices != 1 || actions != 1 {
			t.Fatalf("%s: notices=%d actions=%d", sid, notices, actions)
		}
	}
	n.Summary = "changed"
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); !errors.Is(err, ErrWidgetRun) {
		t.Fatal("summary changed under same notification ID", err)
	}
	n.ID = "too-long"
	n.Summary = strings.Repeat("x", 1001)
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); !errors.Is(err, ErrWidgetRun) {
		t.Fatal("oversized summary accepted", err)
	}
	// Match Zod string limits in UTF-16 units, including localized summaries.
	n.Delivery = "inform"
	for i, summary := range []string{strings.Repeat("好", 1000), strings.Repeat("😀", 500)} {
		n.ID, n.Summary = fmt.Sprintf("localized-%d", i), summary
		if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); err != nil {
			t.Fatal("valid localized summary rejected", err)
		}
		n.ID, n.Summary = n.ID+"-long", summary+"a"
		if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 1, ""); !errors.Is(err, ErrWidgetRun) {
			t.Fatal("oversized localized summary accepted", err)
		}
	}
}

func TestWidgetConnectionsPreserveIdentityAndRevokeRemovedParticipants(t *testing.T) {
	e, st, ctx, run := notificationEngine(t)
	for _, id := range []string{"third", "fourth"} {
		if err := st.CreateSession(ctx, &store.Session{ID: id, Title: id, Provider: "mock", Model: "mock-model"}); err != nil {
			t.Fatal(err)
		}
	}
	n := WidgetNotification{ID: "invite", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Message: "Join when ready"}
	if _, err := e.NotifyWidgetRun(ctx, run.ID, n, 0, ""); err != nil {
		t.Fatal(err)
	}
	actionCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	unrelatedCtx, otherCancel := context.WithCancel(context.Background())
	defer otherCancel()
	e.running["second"] = newActiveTurn("removed-turn", cancel)
	e.running["sess_1"] = newActiveTurn("unrelated", otherCancel)
	e.widgetRuns.entries[run.ID].Receipts[0].Deliveries[1].TurnID = "removed-turn"
	e.widgetRuns.entries[run.ID].Receipts[0].Deliveries[1].Status = "running"
	next, err := e.SetWidgetParticipants(ctx, run.ID, []WidgetParticipant{{}, {SessionID: "sess_1"}, {SessionID: "third"}, {SessionID: "fourth"}})
	if err != nil || len(next.Participants) != 4 {
		t.Fatal(next, err)
	}
	if next.Participants[0].ID != run.Participants[2].ID || next.Participants[1].ID != run.Participants[0].ID {
		t.Fatal("retained identity changed", next)
	}
	if actionCtx.Err() == nil || unrelatedCtx.Err() != nil {
		t.Fatal("incorrect cancellation scope")
	}
	delete(e.running, "second")
	delete(e.running, "sess_1")
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "second", ""); err == nil {
		t.Fatal("removed session authorized")
	}
	if _, err = e.AuthorizeWidgetRun(ctx, run.ID, "third", ""); err != nil {
		t.Fatal(err)
	}
	if d := next.Receipts[0].Deliveries[1]; d.Active || d.Status != "cancelled" {
		t.Fatal(d)
	}
	if len(next.Receipts[0].Deliveries) != 3 {
		t.Fatal("old notice delivered to newly connected sessions")
	}
	if _, err = e.SetWidgetParticipants(ctx, run.ID, []WidgetParticipant{{SessionID: "third"}, {SessionID: "third"}}); err == nil {
		t.Fatal("duplicate sessions accepted")
	}
	if _, err = e.SetWidgetParticipants(ctx, run.ID, []WidgetParticipant{{SessionID: "missing"}}); err == nil {
		t.Fatal("nonexistent session accepted")
	}
	if _, err = e.SetWidgetParticipants(plugin.WithRuntimeID(context.Background(), "other"), run.ID, []WidgetParticipant{{}}); err == nil {
		t.Fatal("wrong runtime changed connections")
	}
	page, restored, err := e.OpenWidgetPage(ctx, run.ItemID, "library", run.RevisionHash, "restored")
	if err != nil || restored == nil || len(restored.Participants) != 4 || restored.Participants[2].ID != next.Participants[2].ID {
		t.Fatal(page, restored, err)
	}
	// A human can keep writing/queuing work while automatic session execution is paused.
	if _, err = e.NotifyWidgetRun(ctx, restored.ID, WidgetNotification{ID: "human-update", Audience: WidgetAudience{Kind: "all"}, Delivery: "request-action", Message: "Review change"}, 0, ""); err != nil {
		t.Fatal(err)
	}
	e.widgetTick(time.Now())
	if len(e.running) != 0 {
		t.Fatal("paused run started a model")
	}
}
