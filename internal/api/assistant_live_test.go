package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/audio/live"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/desktopcamera"
	"github.com/teatak/pudding-core/internal/desktopscreen"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestAssistantLiveRemoteCannotControlMicrophone(t *testing.T) {
	st := storetest.New(t)
	srv := New(nil, st, st, event.NewHub()).WithVoice(voice.NewService(voice.ServiceConfig{})).Handler(testToken, nil)
	for _, target := range []string{"GET /assistant/live", "POST /assistant/live", "POST /assistant/live/control", "POST /assistant/live/preview"} {
		method, path, _ := strings.Cut(target, " ")
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set(engine.RequestSourceHeader, "remote")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", target, rec.Code)
		}
	}
}

func openLiveAssistant(t *testing.T, st store.Store) *store.AssistantSnapshot {
	t.Helper()
	snapshot, err := st.OpenAssistant(context.Background(), "Puddy", "mock", "mock", store.AssistantAppearance{"version": 1, "palette": "original", "body": "classic", "eyes": "classic", "mouth": "classic", "headwear": "antenna", "arms": "classic", "eyewear": "classic", "faceSticker": "blush"})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestAssistantLiveCredentialStorage(t *testing.T) {
	_, st, cfg := newConfigTestServer(t)
	sid := openLiveAssistant(t, st).Assistant.SessionID
	const secret = "private-test-key"
	if err := cfg.PutProviderProfile(context.Background(), &store.ProviderProfile{ID: "google", DisplayName: "Google", Protocol: "google", APIKey: secret}); err != nil {
		t.Fatal(err)
	}
	srv := New(nil, st, cfg, event.NewHub()).WithVoice(voice.NewService(voice.ServiceConfig{})).Handler(testToken, nil)
	check := func(method, path string, want int, marker string) {
		t.Helper()
		body := `{"sessionID":"` + sid + `","profileID":"google","model":"gemini-4-live"}`
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want || !strings.Contains(rec.Body.String(), marker) || strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("unexpected or unsafe response to %s %s: %d", method, path, rec.Code)
		}
	}
	if runtime.GOOS != "darwin" {
		check("GET", "/assistant/live", http.StatusForbidden, "live_unavailable")
		return
	}
	check("GET", "/assistant/live", http.StatusOK, `"id":"google"`)
	cfg.WithCredentialCipher(unavailableCredentialCipher{})
	check("GET", "/assistant/live", http.StatusServiceUnavailable, "credential_storage_unavailable")
	check("POST", "/assistant/live/preview", http.StatusServiceUnavailable, "credential_storage_unavailable")
	check("POST", "/assistant/live", http.StatusServiceUnavailable, "credential_storage_unavailable")
}

func TestAssistantLiveHangupWaitsForSeparateAudioTurn(t *testing.T) {
	start := time.Now()
	h := liveHangup{requested: start}
	var complete, speech live.Event
	complete.ServerContent.TurnComplete = true
	if err := json.Unmarshal([]byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AQI="}}]}}}`), &speech); err != nil {
		t.Fatal(err)
	}
	h.observe(complete)
	if h.ready(start.Add(300*time.Millisecond), false) || !h.ready(start.Add(3*time.Second), false) {
		t.Fatal("tool completion must allow a delayed or silent farewell")
	}
	h.observe(speech)
	if h.ready(start.Add(3*time.Second), false) {
		t.Fatal("ended in a gap between audio packets")
	}
	complete.ServerContent.InteractionStatus = "IN_PROGRESS"
	h.observe(complete)
	if h.ready(start.Add(4*time.Second), false) {
		t.Fatal("ended after a spoken progress update")
	}
	complete.ServerContent.InteractionStatus = "IDLE"
	h.observe(complete)
	if h.ready(start.Add(3*time.Second), true) || !h.ready(start.Add(3*time.Second), false) {
		t.Fatal("did not wait for local playback")
	}
	if !(&liveHangup{requested: start}).ready(start.Add(9*time.Second), false) {
		t.Fatal("never released devices without a final event")
	}
}

func TestAssistantLiveThinkingKeepsToolsAndAcceptsNewSpeech(t *testing.T) {
	a := &assistantCall{}
	ctx := context.Background()
	var start, stop, progress, finished, interrupted, request live.Event
	start.VoiceActivity.Type = "ACTIVITY_START"
	stop.VoiceActivity.Type = "ACTIVITY_END"
	stop.ServerContent.InputTranscription.Text = "continue"
	progress.ServerContent.TurnComplete = true
	progress.ServerContent.InteractionStatus = "IN_PROGRESS"
	finished.ServerContent.TurnComplete = true
	finished.ServerContent.InteractionStatus = "IDLE"
	interrupted.ServerContent.Interrupted = true
	request.ToolCall.FunctionCalls = []live.FunctionCall{{Name: "read_result", ID: "read", Args: json.RawMessage(`{"cursor":"page"}`)}}
	a.dialogue.pages = map[string]string{"page": "next paragraph"}
	a.update(ctx, start)
	a.update(ctx, stop)
	a.update(ctx, progress)
	result := a.update(ctx, request)
	if !a.state.Thinking || len(result) != 1 || result[0].Response["answer"] != "next paragraph" {
		t.Fatalf("lost tool after intermediate speech: %v", result)
	}
	a.update(ctx, finished)
	if a.state.Thinking {
		t.Fatal("still thinking after final reply")
	}
	for _, event := range []live.Event{interrupted, start} {
		a.update(ctx, progress)
		if !a.state.Thinking {
			t.Fatal("expected pending response")
		}
		a.update(ctx, event)
		if a.state.Thinking {
			t.Fatal("old response survived interruption")
		}
		if event.VoiceActivity.Type == "ACTIVITY_START" {
			a.update(ctx, progress)
			if a.state.Thinking {
				t.Fatal("late status hid active speaker")
			}
		}
	}
}

func TestAssistantLiveFinalSpeechAndCallReceipt(t *testing.T) {
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	st := storetest.New(t)
	if err := st.PutProviderProfile(ctx, &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible"}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := engine.New(st, hub, registry.Static(mock.New(mock.WithScript([]string{"done"}))), st, engine.WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	snapshot := openLiveAssistant(t, st)
	sid := snapshot.Assistant.SessionID
	a := &assistantCall{server: New(eng, st, st, hub), sessionID: sid, state: liveState{ID: store.NewID("live"), Seconds: 37}}
	feed := func(payload string) []live.FunctionResult {
		t.Helper()
		var ev live.Event
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			t.Fatal(err)
		}
		return a.update(ctx, ev)
	}
	const start = `{"voiceActivity":{"type":"ACTIVITY_START"}}`
	const end = `{"voiceActivity":{"type":"ACTIVITY_END"}}`
	const submit = `{"toolCall":{"functionCalls":[{"name":"handoff","id":"a","args":{"discussion":"No previous conversation exists."}}]}}`
	feed(start)
	feed(`{"serverContent":{"inputTranscription":{"text":"只查"}}}`)
	if len(feed(submit)) != 0 {
		t.Fatal("submitted while speaking")
	}
	feed(`{"serverContent":{"inputTranscription":{"text":"，不要修改。"}}}`)
	results := feed(end)
	if len(results) != 1 || results[0].Response["status"] != "submitted" || results[0].Response["completed"] != false || len(a.state.TurnIDs) != 1 {
		t.Fatalf("bad receipt %v", results)
	}
	eng.Wait()
	a.checkWork(ctx, time.Now())
	a.applyWork(<-a.dialogue.poll)
	if len(a.dialogue.work) != 0 || len(a.dialogue.notices) != 1 || a.dialogue.notices[0].Answer != "done" || a.dialogue.notices[0].Status != "completed" {
		t.Fatalf("missing handoff answer: %s", a.dialogue.workMessage())
	}
	a.state.Answer = "已转交处理"
	feed(start)
	feed(`{"serverContent":{"inputTranscription":{"text":"private casual chat"}}}`)
	if a.state.Receipt != "" || a.state.Answer != "" || len(a.state.TurnIDs) != 1 {
		t.Fatalf("new speech reused the previous reply or lost the task: %+v", a.state)
	}
	feed(end)
	a.dialogue.resetUtterance()
	if replay := feed(submit); len(replay) != 1 || replay[0].Response["status"] != "submitted" {
		t.Fatal("lost receipt on reconnect")
	}
	feed(start)
	feed(`{"toolCall":{"functionCalls":[{"name":"handoff","id":"cancelled"}]}}`)
	feed(`{"toolCallCancellation":{"ids":["cancelled"]}}`)
	feed(end)
	if len(feed(`{"serverContent":{"inputTranscription":{"text":"discard me"}}}`)) != 0 {
		t.Fatal("cancelled tool ran")
	}
	const hangupCall = `{"toolCall":{"functionCalls":[{"name":"end_call","id":"bye","args":{}}]}}`
	feed(start)
	feed(hangupCall)
	feed(`{"toolCallCancellation":{"ids":["bye"]}}`)
	feed(end)
	if a.dialogue.hangup != nil {
		t.Fatal("canceled hangup")
	}
	feed(start)
	feed(hangupCall)
	if got := feed(end); len(got) != 0 || a.dialogue.hangup != nil {
		t.Fatal("ended without a final spoken request")
	}
	got := feed(`{"serverContent":{"inputTranscription":{"text":"先挂了，再见"}}}`)
	if len(got) != 1 || got[0].Response["status"] != "ending" || a.dialogue.hangup == nil || a.state.Receipt != "" || len(a.state.TurnIDs) != 1 {
		t.Fatalf("hangup was not local: %+v", got)
	}
	feed(start)
	feed(`{"serverContent":{"inputTranscription":{"text":"late"}},"toolCall":{"functionCalls":[{"name":"handoff","id":"late"}]}}`)
	feed(end)
	if len(a.state.TurnIDs) != 1 {
		t.Fatal("accepted a task while hanging up")
	}
	if len(a.dialogue.transcript) != 0 {
		t.Fatal("captions retained without consent")
	}
	if err := a.record(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.record(ctx, ""); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessages(ctx, sid, 20)
	if err != nil {
		t.Fatal(err)
	}
	submitted, notes := 0, 0
	for _, m := range msgs {
		if strings.Contains(m.Text, "private casual") || strings.Contains(m.Text, "discard me") {
			t.Fatal("stored unsent speech")
		}
		if m.Role != store.RoleUser {
			continue
		}
		if m.ClientMessageID == a.state.ID {
			notes++
			if !strings.Contains(string(m.Metadata), a.state.TurnIDs[0]) || !strings.Contains(string(m.Metadata), `"seconds":37`) {
				t.Fatal("missing turn or duration")
			}
		} else {
			submitted++
			if m.Text != "只查，不要修改。" {
				t.Fatalf("wrong input: %q", m.Text)
			}
		}
	}
	if notes != 1 || submitted != 1 {
		t.Fatalf("notes=%d submissions=%d", notes, submitted)
	}
	bg, err := a.background(ctx, snapshot, "")
	if err != nil || !strings.Contains(bg["lastCall"].(string), "不要修改") {
		t.Fatalf("lost prior constraints: %v", err)
	}
}

func TestAssistantLiveNotesRestoreWithoutReplayingTranscript(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(st, hub, registry.Static(mock.New()), st, engine.WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	snapshot := openLiveAssistant(t, st)
	a := &assistantCall{server: New(eng, st, st, hub), sessionID: snapshot.Assistant.SessionID, state: liveState{ID: store.NewID("live")}, keepNotes: true}
	var ev live.Event
	ev.VoiceActivity.Type = "ACTIVITY_START"
	ev.ServerContent.InputTranscription.Text = "周末"
	a.update(ctx, ev)
	ev.VoiceActivity.Type = "ACTIVITY_END"
	ev.ServerContent.InputTranscription.Text = "去哪看花？"
	a.update(ctx, ev)
	a.caption("assistant", "可以去公园看樱花。")
	if a.dialogue.excerpt() != "周末去哪看花？\n可以去公园看樱花。" {
		t.Fatal("incomplete caption fallback")
	}
	a.dialogue.summary = "周末赏花，地点待定。"
	if err := a.record(ctx, "Momo"); err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessages(ctx, a.sessionID, 20)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("messages: %d %v", len(msgs), err)
	}
	var m struct {
		AssistantCall struct {
			AssistantName string
			Transcript    []callCaption
			Summary       string
		}
	}
	if json.Unmarshal(msgs[0].Metadata, &m) != nil || len(m.AssistantCall.Transcript) != 2 || m.AssistantCall.Transcript[0].Text != "周末去哪看花？" || m.AssistantCall.Transcript[1].Role != "assistant" || m.AssistantCall.Summary != a.dialogue.summary {
		t.Fatal("incomplete call record")
	}
	if m.AssistantCall.AssistantName != "Momo" {
		t.Fatal("lost the assistant's name at the time of the call")
	}
	bg, err := a.background(ctx, snapshot, "")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(bg)
	if !strings.Contains(string(data), a.dialogue.summary) || strings.Contains(string(data), "樱花") {
		t.Fatalf("must use only digest as conversation history: %s", data)
	}

	// A short call without speech still has a duration, but no new topic.
	silent := &assistantCall{server: a.server, sessionID: a.sessionID, state: liveState{ID: store.NewID("live"), Seconds: 2}, keepNotes: true}
	if err := silent.record(ctx, ""); err != nil {
		t.Fatal(err)
	}
	bg, err = a.background(ctx, snapshot, "")
	if err != nil {
		t.Fatal(err)
	}
	last, _ := bg["lastCall"].(string)
	if !strings.Contains(last, a.dialogue.summary) {
		t.Fatalf("lost the last useful summary after a silent call: %q", last)
	}
}

func TestAssistantLiveQueuedRequestTracksOnlyAssignedResult(t *testing.T) {
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	db := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(db, hub, registry.Static(mock.New()), db, engine.WithAttachmentHome(t.TempDir()))
	defer eng.Stop()
	sid := openLiveAssistant(t, db).Assistant.SessionID
	a := &assistantCall{server: New(eng, db, db, hub), sessionID: sid, state: liveState{ID: store.NewID("live")}}
	begin := func(sid, id string) {
		t.Helper()
		if _, err := db.BeginTurn(ctx, store.BeginTurnInput{SessionID: sid, TurnID: id, UserMessageID: "msg-" + id, ClientMessageID: "input-" + id, UserText: "other", Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(id, text string) {
		t.Helper()
		if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: id, Status: store.TurnCompleted, AssistantParts: store.TextPart(text)}); err != nil {
			t.Fatal(err)
		}
	}
	promote := func(sid, id string) {
		t.Helper()
		p, err := db.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: sid, TurnID: id, UserMessageID: "msg-" + id})
		if err != nil || p == nil || p.Turn == nil {
			t.Fatalf("promotion: %+v %v", p, err)
		}
	}
	poll := func() {
		t.Helper()
		p, err := a.server.liveProgress(ctx, sid, a.dialogue.work[0])
		if err != nil {
			t.Fatal(err)
		}
		a.applyWork([]liveProgress{p})
	}
	var state liveState
	a.writeState = func(next liveState) error { state = next; return nil }
	checkActivity := func(sessionID, status string) {
		t.Helper()
		if err := a.emit(); err != nil {
			t.Fatal(err)
		}
		if status == "" && len(state.Activities) == 0 {
			return
		}
		if len(state.Activities) != 1 || state.Activities[0].SessionID != sessionID || state.Activities[0].Status != status {
			t.Fatalf("want %s %s, got %+v", sessionID, status, state.Activities)
		}
	}
	begin(sid, "busy")
	checkActivity("", "")
	reply := a.tool(ctx, live.FunctionCall{Name: "handoff", ID: "action"}, "prepare the report")
	if reply.Response["status"] != "queued" || len(a.state.TurnIDs) != 0 {
		t.Fatal(reply)
	}
	checkActivity(sid, "queued")
	poll()
	checkActivity(sid, "queued")
	if len(a.dialogue.notices) != 0 {
		t.Fatal("queue receipt announced as a result")
	}
	finish("busy", "unrelated answer")
	promote(sid, "source")
	poll()
	checkActivity(sid, "running")
	if len(a.state.TurnIDs) != 1 || a.state.TurnIDs[0] != "source" {
		t.Fatal(a.state.TurnIDs)
	}
	target := &store.Session{ID: "worker", Title: "Report", Provider: "mock", Model: "mock"}
	_, err := db.AssignAssistantTask(ctx, store.AssignAssistantTaskInput{AssistantSessionID: sid, SourceTurnID: "source", CallID: "dispatch", Title: target.Title, Session: target, CreateSession: true, Input: store.QueueInputInput{SessionID: target.ID, ClientMessageID: "assigned", Text: "Prepare report", Provider: "mock", Model: "mock", Mode: store.ModeChat}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.FinishTurn(ctx, store.FinishTurnInput{TurnID: "source", Status: store.TurnCompleted, AssistantParts: []store.ContentPart{
		{Type: store.ContentPartToolResult, CallID: "old", Name: tool.MediaRead, Ok: true, Attachments: []store.Attachment{{ID: "old"}}},
		{Type: store.ContentPartToolResult, CallID: "capture", Name: tool.DesktopScreenshot, Ok: true, Attachments: []store.Attachment{{ID: "screen", Name: "screen.png", MIME: "image/png", URL: "/screen", AttachmentKey: "key"}}},
		{Type: store.ContentPartText, Text: "I sent it"},
	}}); err != nil {
		t.Fatal(err)
	}
	poll()
	checkActivity(target.ID, "queued")
	if len(state.NewCaptures) != 1 || state.NewCaptures[0].ID != "screen" {
		t.Fatalf("handoff captures: %+v", state.NewCaptures)
	}
	if len(a.dialogue.notices) != 0 || len(a.dialogue.work) != 1 {
		t.Fatal("assignment is not completion")
	}
	promote(target.ID, "worker-turn")
	poll()
	checkActivity(target.ID, "running")
	if len(state.NewCaptures) != 0 {
		t.Fatal("repeated capture while waiting for worker")
	}
	answer := "the exact result. " + strings.Repeat("第一节。第二节。", 190) + "最后一节。"
	finish("worker-turn", answer)
	begin(target.ID, "other")
	finish("other", "unrelated answer")
	poll()
	checkActivity("", "")
	if len(a.dialogue.work) != 0 || len(a.dialogue.notices) != 1 || !strings.HasPrefix(a.dialogue.notices[0].Answer, "the exact result") || len(a.state.TurnIDs) != 1 {
		t.Fatal(a.dialogue.workMessage(), a.state.TurnIDs)
	}
	first := a.dialogue.notices[0]
	if first.Next == "" || strings.Contains(a.dialogue.workMessage(), "最后一节") {
		t.Fatal("expected a bounded first part", a.dialogue.workMessage())
	}
	got := first.Answer
	for cursor := first.Next; cursor != ""; {
		args, _ := json.Marshal(map[string]string{"cursor": cursor})
		call := live.FunctionCall{ID: cursor, Name: "read_result", Args: args}
		var ev live.Event
		ev.VoiceActivity.Type = "ACTIVITY_START"
		ev.ServerContent.InputTranscription.Text = "继续"
		a.update(ctx, ev)
		ev = live.Event{}
		ev.VoiceActivity.Type = "ACTIVITY_END"
		ev.ToolCall.FunctionCalls = []live.FunctionCall{call}
		page := a.update(ctx, ev)
		if len(page) != 1 || page[0].Response["answer"] == nil {
			t.Fatal("missing continuation", page)
		}
		chunk := page[0].Response["answer"].(string)
		if chunk == "" || len([]rune(chunk)) > 600 || len(got) >= len(answer) {
			t.Fatal("invalid continuation")
		}
		got += chunk
		cursor, _ = page[0].Response["next"].(string)
	}
	if got != answer || len(a.dialogue.work) != 0 || len(a.state.TurnIDs) != 1 {
		t.Fatal("lost or mixed up the delegated answer", got)
	}
	a.dialogue.resetUtterance()
	unknown := a.tool(ctx, live.FunctionCall{ID: "other-result", Name: "read_result", Args: json.RawMessage(`{"cursor":"other"}`)}, "continue")
	if unknown.Response["error"] != "no_result_page" || unknown.Response["answer"] != nil {
		t.Fatal("allowed unrelated history", unknown)
	}
	if err := a.record(ctx, ""); err != nil {
		t.Fatal(err)
	}
	msgs, err := db.ListMessages(ctx, sid, 12)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ClientMessageID == a.state.ID && strings.Contains(string(m.Metadata), `"turnIDs":["source"]`) {
			return
		}
	}
	t.Fatal("promoted handoff did not reach the saved task cards")
}

func TestAssistantLiveHandoffShowsPendingApprovalUntilResolved(t *testing.T) {
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	db := storetest.New(t)
	if err := db.PutProviderProfile(ctx, &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "mock", Capabilities: &store.ModelCaps{Tools: true}}}}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	home := t.TempDir()
	runner, camera := liveCaptureRunner(t, home)
	defer runner.Close()
	plugins := plugin.NewService(home, nil).WithSessionConnections(db).WithBuiltinToolAvailability(runner.ToolAvailable)
	eng := engine.New(db, hub, registry.Static(&approvalProjectClient{}), db, engine.WithTools(runner), engine.WithAttachmentHome(home), engine.WithPlugins(plugins))
	defer eng.Stop()
	sid := openLiveAssistant(t, db).Assistant.SessionID
	var state liveState
	a := &assistantCall{server: New(eng, db, db, hub).WithHome(home).WithPlugins(plugins), sessionID: sid, writeState: func(next liveState) error { state = next; return nil }}
	if err := a.prepareTools(ctx, live.New("", "gemini-live-1", "", "")); err != nil {
		t.Fatal(err)
	}
	sub, unsubscribe := hub.Subscribe(sid)
	defer unsubscribe()
	a.tool(ctx, live.FunctionCall{Name: "handoff", ID: "confirm"}, "write a file")
	poll := func() {
		t.Helper()
		p, err := a.server.liveProgress(ctx, sid, a.dialogue.work[0])
		if err != nil {
			t.Fatal(err)
		}
		a.applyWork([]liveProgress{p})
		if err := a.emit(); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-sub:
			if ev.Kind != event.ApprovalRequested {
				continue
			}
			poll()
			if len(state.Activities) != 1 || state.Activities[0].SessionID != sid || state.Activities[0].Status != "approval_required" {
				t.Fatalf("waiting: %+v", state.Activities)
			}
			info := a.tool(ctx, live.FunctionCall{Name: "lookup", ID: "progress"}, "how is it going?")
			if pending, _ := info.Response["pendingInThisCall"].([]map[string]string); len(pending) != 1 || pending[0]["status"] != "approval_required" {
				t.Fatal("missing actual status", info.Response)
			}
			run := func(name, args string) live.FunctionResult {
				t.Helper()
				var input live.Event
				input.VoiceActivity.Type = "ACTIVITY_START"
				input.ServerContent.InputTranscription.Text = "please " + name
				a.update(ctx, input)
				input = live.Event{}
				input.VoiceActivity.Type = "ACTIVITY_END"
				input.ToolCall.FunctionCalls = []live.FunctionCall{{Name: name, ID: store.NewID("call"), Args: json.RawMessage(args)}}
				if replies := a.update(ctx, input); len(replies) != 0 || a.dialogue.done == nil {
					t.Fatal("media operation did not start", replies)
				}
				result := a.finishDirect(<-a.dialogue.done)
				poll()
				if len(state.Activities) != 1 || state.Activities[0].Status != "approval_required" || len(state.TurnIDs) != 1 || state.TurnIDs[0] != ev.TurnID {
					t.Fatal("media operation disturbed pending work", state)
				}
				return result
			}
			if missing := run(tool.MediaRead, "{}"); missing.Response["error"] != "image_not_found" {
				t.Fatal("missing image", missing.Response)
			}
			photo := run(tool.CameraCapture, `{"inspect":true}`)
			if len(photo.Parts) != 1 || len(state.NewCaptures) != 1 {
				t.Fatal("photo not delivered", photo.Response)
			}
			photoKey := state.NewCaptures[0].AttachmentKey
			screen := run(tool.DesktopScreenshot, "{}")
			if len(screen.Parts) != 0 || len(state.NewCaptures) != 1 || state.NewCaptures[0].AttachmentKey == photoKey {
				t.Fatal("screenshot not local", screen.Response)
			}
			screenKey := state.NewCaptures[0].AttachmentKey
			if read := run(tool.MediaRead, "{}"); len(read.Parts) != 1 || len(state.NewCaptures) != 0 {
				t.Fatal("read failed or recaptured", read.Response)
			}
			messages, err := db.ListMessages(ctx, sid, 40)
			if err != nil {
				t.Fatal(err)
			}
			images := map[string]string{}
			for _, msg := range messages {
				for _, part := range msg.Parts {
					if part.Type == store.ContentPartToolResult && part.Ok && len(part.Attachments) == 1 {
						if msg.TurnID == ev.TurnID {
							t.Fatal("image joined background turn")
						}
						images[part.Name] = part.Attachments[0].AttachmentKey
					}
				}
			}
			if images[tool.CameraCapture] != photoKey || images[tool.DesktopScreenshot] != screenKey || images[tool.MediaRead] != screenKey {
				t.Fatal("incorrect saved images", images)
			}
			camera.err = desktopcamera.NewError(desktopcamera.CodePermissionDenied, "private details")
			denied := run(tool.CameraCapture, `{"inspect":true}`)
			raw, _ := json.Marshal(denied)
			if denied.Response["error"] != desktopcamera.CodePermissionDenied || strings.Contains(string(raw), "private details") || len(denied.Parts) != 0 || len(state.NewCaptures) != 0 {
				t.Fatal("permission failure misreported", denied.Response)
			}
			if err := eng.DenyApproval(ctx, sid, ev.ApprovalID, "declined"); err != nil {
				t.Fatal(err)
			}
			eng.Wait()
			poll()
			if len(state.Activities) != 0 {
				t.Fatalf("stale approval: %+v", state.Activities)
			}
			return
		case <-deadline:
			t.Fatal("approval not requested")
		}
	}
}

func TestAssistantLiveToolOutputScope(t *testing.T) {
	for _, tc := range []struct{ name, content, want string }{
		{"builtin_assistant_task_list", `{"tasks":[{"status":"failed","summary":"private","collectResult":true},{"status":"completed","summary":"private","collectResult":false},{"status":"completed","summary":"delivered","collectResult":true}]}`, "delivered"},
		{"builtin_assistant_project", `{"projects":[{"id":"p","name":"Docs","rootDirs":["private"]}]}`, "Docs"},
		{"builtin_scheduled_task", `{"result":[{"name":"morning","prompt":"private","enabled":true}]}`, "morning"},
		{"builtin_history_get_message", `{"role":"assistant","kind":"text","text":"visible","parts":[{"args":"private"}]}`, "visible"},
		{"builtin_history_search", `{"messages":[{"role":"tool","text":"private"},{"role":"user","text":"visible"}]}`, "visible"},
	} {
		b, err := json.Marshal(liveToolContent(tc.name, tc.content))
		if err != nil || strings.Contains(string(b), "private") || !strings.Contains(string(b), tc.want) {
			t.Errorf("%s = %s %v", tc.name, b, err)
		}
	}
}

func TestAssistantLiveHangupWhileQueued(t *testing.T) {
	ctx := context.Background()
	db := storetest.New(t)
	sid := openLiveAssistant(t, db).Assistant.SessionID
	a := &assistantCall{server: New(nil, db, db, event.NewHub()), sessionID: sid, state: liveState{ID: store.NewID("live")}}
	if _, err := db.QueueInput(ctx, store.QueueInputInput{SessionID: sid, ClientMessageID: "spoken_wait", Text: "report", Provider: "mock", Model: "mock", Mode: store.ModeChat}); err != nil {
		t.Fatal(err)
	}
	a.dialogue.work = []*liveWork{{clientID: "spoken_wait"}}
	a.dialogue.requests = []string{"report"}
	if err := a.record(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PromoteNextQueuedInput(ctx, store.PromoteQueuedInputInput{SessionID: sid, TurnID: "after", UserMessageID: "aftermsg"}); err != nil {
		t.Fatal(err)
	}
	turn, _, err := db.LookupSubmission(ctx, sid, a.state.ID)
	if err != nil || turn == nil {
		t.Fatalf("missing receipt: %v", err)
	}
	record, err := db.GetConversationTurn(ctx, sid, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.server.linkQueuedCallTurns(ctx, record); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(record.Messages[0].Metadata), `"turnIDs":["after"]`) {
		t.Fatal(string(record.Messages[0].Metadata))
	}
}

type liveTestScreens []desktopscreen.Screenshot

func (screens liveTestScreens) CaptureScreenshots(context.Context, *int) ([]desktopscreen.Screenshot, error) {
	return screens, nil
}

func liveCaptureRunner(t *testing.T, home string) (*tool.BuiltinRunner, *fakeAPICamera) {
	t.Helper()
	var photo bytes.Buffer
	if err := jpeg.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	camera := &fakeAPICamera{photo: &desktopcamera.Photo{Data: photo.Bytes(), MIME: "image/jpeg", Name: "test.jpg"}}
	screens := liveTestScreens{{Data: photo.Bytes(), MIME: "image/jpeg", Name: "screen.jpg", DisplayCount: 1, Width: 64, Height: 64, CapturedAt: time.Now()}}
	runner := tool.NewBuiltinRunner(tool.WithHomeDir(home), tool.WithCamera(camera), tool.WithDesktopScreen(screens))
	return runner, camera
}

func TestAssistantLiveCaptureOnlySendsImageWhenRequested(t *testing.T) {
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	home := t.TempDir()
	db := storetest.New(t)
	sid := openLiveAssistant(t, db).Assistant.SessionID
	runner, _ := liveCaptureRunner(t, home)
	defer runner.Close()
	plugins := plugin.NewService(home, nil).WithSessionConnections(db).WithBuiltinToolAvailability(runner.ToolAvailable)
	hub := event.NewHub()
	eng := engine.New(db, hub, registry.Static(mock.New()), db, engine.WithAttachmentHome(home), engine.WithTools(runner), engine.WithPlugins(plugins))
	defer eng.Stop()
	s := New(eng, db, db, hub).WithHome(home).WithPlugins(plugins)
	a := &assistantCall{server: s, sessionID: sid}
	d := &a.dialogue
	d.direct = map[string]bool{tool.CameraCapture: true}
	var ev live.Event
	ev.VoiceActivity.Type = "ACTIVITY_START"
	ev.ServerContent.InputTranscription.Text = "take a photo for the chat"
	a.update(ctx, ev)
	ev = live.Event{}
	ev.VoiceActivity.Type = "ACTIVITY_END"
	capture := live.FunctionCall{Name: tool.CameraCapture, ID: "photo"}
	ev.ToolCall.FunctionCalls = []live.FunctionCall{capture, {Name: "handoff", ID: "retry"}}
	if replies := a.update(ctx, ev); len(replies) != 0 || d.done == nil {
		t.Fatalf("missing direct call: %v", replies)
	}
	result := <-d.done
	first := a.finishDirect(result)
	if extra := a.update(ctx, live.Event{}); len(extra) != 1 || extra[0].Response["error"] == nil || len(d.work) > 0 {
		t.Fatalf("resubmitted capture: %v", extra)
	}
	ev = live.Event{}
	ev.ToolCall.FunctionCalls = []live.FunctionCall{capture}
	if replay := a.update(ctx, ev); len(replay) != 1 || replay[0].Response["inChat"] != true || d.done != nil {
		t.Fatalf("repeated capture: %v", replay)
	}
	data, frame := first.Response, result.frame
	if data["inChat"] != true || data["imageSent"] != false || len(frame) != 0 {
		t.Fatalf("capture: %v (%d bytes)", data, len(frame))
	}
	shot := a.finishDirect(s.runLiveTool(ctx, sid, live.FunctionCall{Name: tool.DesktopScreenshot, ID: "screen"}, "take a screenshot"))
	for _, reply := range []live.FunctionResult{first, shot} {
		if reply.Response["imageSent"] != false || reply.Response["inChat"] != true || reply.Response["message"] == nil || len(reply.Parts) != 0 || len(reply.Response) != 3 {
			t.Fatal("missing confirmation or local previews included in provider response")
		}
	}
	var state liveState
	a.writeState = func(next liveState) error { state = next; return nil }
	if err := a.emit(); err != nil {
		t.Fatal(err)
	}
	if len(state.NewCaptures) != 2 || state.NewCaptures[0].URL == "" || state.NewCaptures[1].URL == "" || state.NewCaptures[0].ID == state.NewCaptures[1].ID {
		t.Fatalf("missing or repeated previews: %+v", state.NewCaptures)
	}
	read := s.runLiveTool(ctx, sid, live.FunctionCall{Name: tool.MediaRead, ID: "read"}, "look at the photo")
	a.finishDirect(read)
	if err := a.emit(); err != nil || len(state.NewCaptures) != 0 {
		t.Fatal("reading an existing photo created another preview", err)
	}
	data, frame = read.data, read.frame
	if data["imageSent"] != true {
		t.Fatal(data)
	}
	if _, err := jpeg.Decode(bytes.NewReader(frame)); err != nil {
		t.Fatal(err)
	}
}
