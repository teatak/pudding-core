package live

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/teatak/pudding-core/internal/store"
)

func TestLiveDiscoveredOpenAIModelOnEveryTransport(t *testing.T) {
	const id = "gpt-live-1.3"
	c := New("", id, "tanyang", "high", "zh-CN")
	if err := c.SetToolModel("gpt-6-sol"); err != nil {
		t.Fatal(err)
	}
	preview := c.openAISetup("", "", true)["session"].(map[string]any)
	if preview["model"] != id || !reflect.DeepEqual(preview["delegation"], map[string]string{"type": "client"}) {
		t.Fatal("preview should only use the voice model")
	}
	for _, req := range []map[string]any{c.openAISetup("", "", false), c.rtcRequest("", "", "v=0")} {
		session := req["session"].(map[string]any)
		backend := session["delegation"].(map[string]any)["responses"].(map[string]any)
		if session["model"] != id || backend["model"] != "gpt-6-sol" || backend["reasoning"].(map[string]string)["effort"] != "high" {
			t.Fatal("lost the selected voice model, tool model or effort")
		}
	}
	if !SupportsVideo(id) || SupportsVideo("gpt-live-1.1") || !Matches(&store.ProviderProfile{Protocol: "openai-responses", Brand: "openai", APIKey: "key"}, id) {
		t.Fatal("unexpected transport or provider")
	}
}

func TestLiveOpenAIRouterThinkingLevels(t *testing.T) {
	for _, invalid := range []string{"minimal", "max", "turbo"} {
		if ValidThinkingLevel(GPTLive, invalid) {
			t.Fatalf("accepted unsupported tool effort %q", invalid)
		}
	}
	for level, want := range map[string]string{"": "medium", "none": "none", "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh"} {
		if !ValidThinkingLevel(GPTLive, level) {
			t.Fatalf("rejected tool effort %q", level)
		}
		c := New("test", GPTLive, "", level, "zh-CN")
		session := c.openAISetup("", "", false)["session"].(map[string]any)
		responses := session["delegation"].(map[string]any)["responses"].(map[string]any)
		if got := responses["reasoning"].(map[string]string)["effort"]; got != want || session["reasoning"] != nil {
			t.Fatalf("expected %q only on delegated Responses, got %q (voice %v)", want, got, session["reasoning"])
		}
	}
}

func TestLiveOpenAIProfileAndResponsesDelegation(t *testing.T) {
	google := &store.ProviderProfile{Protocol: "google", APIKey: "gemini-test"}
	oa := &store.ProviderProfile{Protocol: "openai-responses", APIKey: "openai-test", BaseURL: "https://api.openai.com/v1/"}
	if !Matches(oa, GPTLive) || Matches(oa, "gemini-live-1") || Matches(google, GPTLive) || !Matches(google, "gemini-4-live") {
		t.Fatal("cross-provider routing")
	}
	for _, url := range []string{"https://proxy.example.org/v1", "https://api.openai.com.example.org", "http://api.openai.com", ""} {
		oa.BaseURL = url
		if Eligible(oa) {
			t.Fatal("unexpected destination", url)
		}
	}
	if ValidModelVoice(GPTLive, "Bodi") || ValidModelVoice("gemini-live-1", "tanyang") || !ValidModelVoice(GPTLive, "bailin") {
		t.Fatal("mixed voice catalogs")
	}
	c := New("private-key", GPTLive, "tanyang", "high", "zh-CN")
	if err := c.AddTool("device_time", "Read device time", json.RawMessage(`{"type":"object","properties":{"timezone":{"type":"string"}}}`)); err != nil {
		t.Fatal(err)
	}
	rtc := c.rtcRequest("test-user", "test-history", "v=0")
	setup := rtc["session"].(map[string]any)
	ordinary := c.openAISetup("test-user", "test-history", false)["session"].(map[string]any)
	if !reflect.DeepEqual(setup["delegation"], ordinary["delegation"]) || !reflect.DeepEqual(setup["input"], ordinary["input"]) {
		t.Fatal("RTC changed the available tools or call context")
	}
	audio := setup["audio"].(map[string]any)
	transport := rtc["transport"].(map[string]string)
	if audio["format"] != nil || audio["output"].(map[string]string)["voice"] != "tanyang" || transport["type"] != "webrtc" || transport["sdp"] != "v=0" {
		t.Fatal("wrong media negotiation", rtc)
	}
	for _, preview := range []bool{false, true} {
		raw, err := json.Marshal(c.openAISetup("test-user", "test-history", preview))
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Type    string
			Session struct {
				Model      string
				Delegation struct {
					Type      string
					Responses *struct {
						Model    string
						Parallel *bool `json:"parallel_tool_calls"`
						Tools    []struct {
							Name, Type string
							Parameters struct {
								Type       string
								Properties map[string]struct{ Type string }
							}
						}
					}
				}
				Audio struct {
					Format struct {
						Type string
						Rate int
					}
					Output struct{ Voice string }
				}
				Store *bool
			}
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		s := payload.Session
		if payload.Type != "session.start" || s.Model != GPTLive || s.Store == nil || *s.Store {
			t.Fatalf("unexpected session: %s", raw)
		}
		backend := s.Delegation.Responses
		if preview {
			if s.Delegation.Type != "client" || backend != nil || strings.Contains(string(raw), "device_time") {
				t.Fatal("preview requested tools or backend")
			}
		} else {
			if s.Delegation.Type != "responses" || backend == nil || backend.Model != "gpt-6-luna" || backend.Parallel == nil || *backend.Parallel {
				t.Fatal("wrong Responses routing")
			}
			names := map[string]bool{}
			for _, f := range backend.Tools {
				if f.Type != "function" || f.Parameters.Type != "object" {
					t.Fatalf("invalid tool %s", f.Name)
				}
				names[f.Name] = true
				if f.Name == "handoff" && (f.Parameters.Properties["title"].Type != "string" || f.Parameters.Properties["discussion"].Type != "string" || f.Parameters.Properties["view"].Type != "string") {
					t.Fatal("missing handoff details")
				}
				if f.Name == "device_time" && f.Parameters.Properties["timezone"].Type != "string" {
					t.Fatal("lost argument schema")
				}
			}
			if !names["device_time"] || !names["end_call"] || !names["handoff"] || !names["lookup"] || names["call_notes"] {
				t.Fatalf("unexpected tools: %v", names)
			}
		}
		if s.Audio.Format.Rate != 24000 || s.Audio.Format.Type != "audio/pcm" || s.Audio.Output.Voice != "tanyang" {
			t.Fatal(s.Audio)
		}
		if strings.Contains(string(raw), "private-key") || strings.Contains(string(raw), "test-history") == preview || strings.Contains(string(raw), "test-user") == preview || !strings.Contains(string(raw), "zh-Hans") {
			t.Fatal("wrong context for preview", preview)
		}
	}
}

func TestLiveOpenAIStreamAndLateTranscript(t *testing.T) {
	var d openAIDecoder
	audio := func(pcm []byte) openAIEvent {
		return openAIEvent{Type: "session.output_audio.delta", Delta: base64.StdEncoding.EncodeToString(pcm)}
	}
	silence := audio(make([]byte, 4800))
	delegation := openAIEvent{Type: "session.delegation.created"}
	delegation.Delegation.ID = "request"
	delegation.Delegation.Target = "responses"
	quiet := func(in openAIEvent) {
		t.Helper()
		if _, ok, err := d.decode(in); ok || err != nil {
			t.Fatalf("unexpected event %s: %v", in.Type, err)
		}
	}
	quiet(silence)
	quiet(delegation) // no user speech
	input := openAIEvent{Type: "session.input_transcript.delta", Delta: "只查", StartMS: 100, EndMS: 300}
	if ev, ok, _ := d.decode(input); !ok || ev.VoiceActivity.Type != "ACTIVITY_START" || ev.ServerContent.InputTranscription.Text != "只查" {
		t.Fatal(ev)
	}
	quiet(delegation)
	for range 4 {
		quiet(silence)
	}
	input.Delta = "不要修改"
	input.StartMS = 400
	input.EndMS = 600
	if ev, ok, _ := d.decode(input); !ok || ev.VoiceActivity.Type != "" || ev.ServerContent.InputTranscription.Text != input.Delta {
		t.Fatal(ev)
	}
	for range 4 {
		quiet(silence)
	}
	ev, ok, err := d.decode(silence)
	if err != nil || !ok || ev.VoiceActivity.Type != "ACTIVITY_END" || len(ev.ToolCall.FunctionCalls) != 0 {
		t.Fatalf("a delegation alone must not start a task: %+v", ev)
	}
	var call openAIEvent
	if err := json.Unmarshal([]byte(`{"type":"response.event","delegation_id":"request","event":{"type":"response.output_item.done","item":{"type":"function_call","name":"device_time","status":"completed","arguments":"{\"timezone\":\"UTC\"}","call_id":"clock"}}}`), &call); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"response.function_call_arguments.done", "response.output_item.added", "response.completed"} {
		pre := call
		pre.Event.Type = event
		quiet(pre)
	}
	ev, ok, err = d.decode(call)
	calls := ev.ToolCall.FunctionCalls
	if err != nil || !ok || len(calls) != 1 || calls[0].Name != "device_time" || calls[0].ID != "clock" || string(calls[0].Args) != `{"timezone":"UTC"}` {
		t.Fatalf("wrong tool: %+v", ev)
	}
	quiet(call)
	invalid := call
	invalid.Event.Item.CallID = "invalid"
	invalid.Event.Item.Arguments = "null"
	if ev, ok, _ := d.decode(invalid); !ok || len(ev.ToolCall.FunctionCalls) != 1 || ev.ToolCall.FunctionCalls[0].Name != "" {
		t.Fatal("accepted non-object arguments")
	}
	quiet(delegation)
	for range 6 {
		quiet(silence)
	}
	data := make([]byte, 4800)
	data[1] = 20
	if ev, ok, _ := d.decode(audio(data)); !ok || len(ev.ServerContent.ModelTurn.Parts) != 1 {
		t.Fatal("missing spoken audio")
	}
	for range 6 {
		if ev, _, _ := d.decode(silence); ev.InteractionDone() {
			t.Fatal("short pause ended reply")
		}
	}
	if ev, ok, _ := d.decode(silence); !ok || !ev.InteractionDone() {
		t.Fatal("speech never ended")
	}
	quiet(silence)
	input.Delta = "下一句"
	if ev, ok, _ := d.decode(input); !ok || ev.VoiceActivity.Type != "ACTIVITY_START" {
		t.Fatal("lost new turn")
	}
	call.Event.Item.CallID = "old-call"
	if ev, ok, _ := d.decode(call); !ok || len(ev.ToolCall.FunctionCalls) != 1 || ev.ToolCall.FunctionCalls[0].Name != "" {
		t.Fatal("old delegation used new speech")
	}
	// A plain spoken response can finish before the caller's next words
	// are separated by the 1.2 s transcript gap. End that turn too.
	if ev, ok, _ := d.decode(audio(data)); !ok || len(ev.ServerContent.ModelTurn.Parts) == 0 {
		t.Fatal("missing unassisted reply")
	}
	for range 6 {
		d.decode(silence)
	}
	if ev, ok, _ := d.decode(silence); !ok || !ev.InteractionDone() || ev.VoiceActivity.Type != "ACTIVITY_END" {
		t.Fatal("plain reply did not end")
	}
	followup := openAIEvent{Type: "session.input_transcript.delta", Delta: "几点了？", StartMS: 1650, EndMS: 2150}
	if ev, ok, _ := d.decode(followup); !ok || ev.VoiceActivity.Type != "ACTIVITY_START" || ev.ServerContent.InputTranscription.Text != followup.Delta {
		t.Fatal("quick follow-up reused the previous utterance")
	}
	// The user starts a new request 300 ms into the previous reply's
	// trailing silence. Its end must not split the request in two.
	for range 16 {
		d.decode(audio(data))
	}
	for range 3 {
		d.decode(silence)
	}
	request := openAIEvent{Type: "session.input_transcript.delta", Delta: "只查看", StartMS: 4050, EndMS: 4300}
	if ev, ok, _ := d.decode(request); !ok || ev.VoiceActivity.Type != "ACTIVITY_START" {
		t.Fatal("missing new request during reply tail")
	}
	for range 4 {
		if ev, _, err := d.decode(silence); err != nil || ev.VoiceActivity.Type == "ACTIVITY_END" || ev.InteractionDone() {
			t.Fatal("previous reply ended a new request")
		}
	}
	request.StartMS, request.EndMS, request.Delta = 4350, 4700, "不要修改"
	if ev, ok, _ := d.decode(request); !ok || ev.VoiceActivity.Type != "" || ev.ServerContent.InputTranscription.Text != request.Delta {
		t.Fatal("split the instruction at the previous reply's end")
	}
	delegation.Delegation.ID = "read-only"
	quiet(delegation)
	for range 4 {
		quiet(silence)
	}
	if ev, ok, _ := d.decode(silence); !ok || ev.VoiceActivity.Type != "ACTIVITY_END" {
		t.Fatal("new request did not settle after delegation")
	}
	if _, _, err := d.decode(audio([]byte{1})); err != ErrProtocol {
		t.Fatal("invalid PCM accepted")
	}
}

func TestLiveOpenAIResultsAndUpdates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wire := make(chan map[string]any, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(wire)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		for range 4 {
			var msg map[string]any
			if err := wsjson.Read(ctx, c, &msg); err != nil {
				t.Error(err)
				return
			}
			wire <- msg
		}
	}))
	defer srv.Close()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	session := openAISession{Socket: &Socket{conn}}
	results := []FunctionResult{
		{ID: "photo", Name: "capture", Response: map[string]any{"imageSent": false}},
		{ID: "look", Name: "read", Response: map[string]any{"imageSent": true}, Image: []byte{1, 2, 3}},
	}
	if err := session.Results(ctx, results); err != nil {
		t.Fatal(err)
	}
	if err := session.SendText(ctx, "result ready"); err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		msg := <-wire
		item, ok := msg["item"].(map[string]any)
		if msg["type"] != "response.item.create" || !ok || item["type"] != "function_call_output" || item["call_id"] != result.ID {
			t.Fatal(msg)
		}
		if result.ID == "photo" {
			if item["output"] != `{"imageSent":false}` {
				t.Fatal("unrequested image sent", item)
			}
		} else {
			parts, ok := item["output"].([]any)
			if !ok || len(parts) != 2 || parts[0].(map[string]any)["type"] != "input_text" || parts[1].(map[string]any)["image_url"] != "data:image/jpeg;base64,AQID" {
				t.Fatal("image not attached to request", item)
			}
		}
	}
	if msg := <-wire; msg["type"] != "response.create" {
		t.Fatal(msg)
	}
	msg := <-wire
	if id, ok := msg["delegation_id"]; !ok || id != nil || msg["type"] != "session.commentary.append" || msg["content"] != "result ready" {
		t.Fatal(msg)
	}
	google, err := json.Marshal(googleResults(results))
	if err != nil || !strings.Contains(string(google), `"inlineData"`) || !strings.Contains(string(google), `"$ref":"frame.jpg"`) || strings.Count(string(google), "AQID") != 1 {
		t.Fatalf("Gemini wire: %s %v", google, err)
	}
}
