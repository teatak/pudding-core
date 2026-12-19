package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/audio/live"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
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
	h.observe(complete)
	if h.ready(start.Add(3*time.Second), true) || !h.ready(start.Add(3*time.Second), false) {
		t.Fatal("did not wait for local playback")
	}
	if !(&liveHangup{requested: start}).ready(start.Add(9*time.Second), false) {
		t.Fatal("never released devices without a final event")
	}
}

func TestAssistantLiveFinalSpeechAndCallReceipt(t *testing.T) {
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	st := storetest.New(t)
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
	if len(results) != 1 || results[0].Response["status"] != "submitted" || len(a.state.TurnIDs) != 1 {
		t.Fatalf("bad receipt %v", results)
	}
	eng.Wait()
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
