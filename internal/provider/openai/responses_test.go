package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/provider"
)

func TestResponsesStreamHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `event: response.output_text.delta`+"\n")
		fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"hel"}`+"\n\n")
		fmt.Fprint(w, `event: response.output_text.delta`+"\n")
		fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"lo"}`+"\n\n")
		fmt.Fprint(w, `event: response.completed`+"\n")
		fmt.Fprint(w, `data: {"type":"response.completed"}`+"\n\n")
	}))
	defer srv.Close()

	ch := responsesStreamForTest(t, srv.URL, provider.Request{Model: "m"})
	chunks := collect(t, ch)
	if got := chunksText(chunks); got != "hello" {
		t.Fatalf("unexpected deltas: %q", got)
	}
	if !chunks[len(chunks)-1].Done {
		t.Fatalf("last chunk should be Done: %+v", chunks)
	}
}

func TestResponsesContext400IsReturnedWithoutRetry(t *testing.T) {
	const body = `{"error":{"type":"invalid_request_error","message":"This model's maximum context length is 1048576 tokens. However, you requested 1056071 tokens (672071 in the messages, 384000 in the completion)."}}`
	limits := make(chan int, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Limit int `json:"max_output_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		limits <- request.Limit
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	chunks := collect(t, responsesStreamForTest(t, srv.URL, provider.Request{Model: "fixture", Config: provider.ModelConfig{
		ContextWindow: 1050000, Limits: &provider.ModelLimits{MaxOutputTokens: 384000},
	}}))
	if len(limits) != 1 {
		t.Fatalf("HTTP attempts = %d, want one without adjusting from error text", len(limits))
	}
	if limit := <-limits; limit != 384000 {
		t.Fatalf("request limit changed: %d", limit)
	}
	if len(chunks) != 1 || chunks[0].Err == nil || chunks[0].Err.Error() != "openai responses: status 400: "+body {
		t.Fatalf("original rejection was not returned: %+v", chunks)
	}
}

func TestResponsesReadSSEUsage(t *testing.T) {
	out := make(chan provider.Chunk, 3)
	err := readResponsesSSE(context.Background(), strings.NewReader(
		`data: {"type":"response.completed","response":{"usage":{"cost":0,"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":25},"output_tokens_details":{"reasoning_tokens":5}}}}`+"\n\n",
	), out)
	close(out)
	if err != nil {
		t.Fatal(err)
	}
	var usage *provider.UsageInfo
	done := false
	for chunk := range out {
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if chunk.Done {
			done = true
		}
	}
	if !done || usage == nil {
		t.Fatalf("missing usage or done: done=%v usage=%+v", done, usage)
	}
	if usage.InputUncachedTokens != 75 || usage.InputCachedTokens != 25 || usage.OutputContentTokens != 15 || usage.OutputReasoningTokens != 5 {
		t.Fatalf("usage wrong: %+v", usage)
	}
	if usage.Cost == nil || *usage.Cost != 0 || responsesUsageInfo(responsesUsage{}).Cost != nil {
		t.Fatal("a reported zero cost must be distinct from a missing cost")
	}
}

func TestResponsesRequestShape(t *testing.T) {
	var got responsesRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Fatalf("missing authorization header")
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(w, `data: {"type":"response.completed"}`+"\n\n")
	}))
	defer srv.Close()

	ch := responsesStreamForTest(t, srv.URL, provider.Request{
		Model:  "model-a",
		System: "system prompt",
		Config: provider.ModelConfig{
			Limits: &provider.ModelLimits{MaxOutputTokens: 456},
			ProviderOptions: &provider.ModelProviderOptions{
				OpenAI: map[string]any{
					"temperature":      0.3,
					"reasoning_effort": "medium",
				},
			},
		},
		Tools: []provider.ToolDef{{
			Name:        "web_fetch",
			Description: "Fetch a URL",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
		Messages: []provider.Message{
			{Role: provider.RoleUser, Text: "hi"},
			{Role: provider.RoleAssistant, Text: "hello"},
		},
	})
	_ = collect(t, ch)

	if got.Model != "model-a" || !got.Stream || got.Store == nil || *got.Store {
		t.Fatalf("unexpected request head: %+v", got)
	}
	if got.Temperature == nil || *got.Temperature != 0.3 || got.MaxOutputTokens == nil || *got.MaxOutputTokens != 456 || got.Reasoning == nil || got.Reasoning.Effort != "medium" {
		t.Fatalf("model config not applied: %+v", got)
	}
	if len(got.Tools) != 1 || got.Tools[0].Name != "web_fetch" || string(got.Tools[0].Parameters) != `{"type":"object"}` {
		t.Fatalf("tools not applied: %+v", got.Tools)
	}
	if len(got.Include) != 1 || got.Include[0] != "reasoning.encrypted_content" {
		t.Fatalf("encrypted reasoning was not requested: %+v", got.Include)
	}
	if got.Instructions != "system prompt" {
		t.Fatalf("unexpected instructions: %q", got.Instructions)
	}
	want := []responsesInputMessage{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "hello"},
	}
	if len(got.Input) != len(want) {
		t.Fatalf("unexpected input: %+v", got.Input)
	}
	for i := range want {
		if got.Input[i] != want[i] {
			t.Fatalf("input %d: got %+v want %+v", i, got.Input[i], want[i])
		}
	}
}

func TestResponsesRequestShapeWithToolHistory(t *testing.T) {
	var got responsesRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(w, `data: {"type":"response.completed"}`+"\n\n")
	}))
	defer srv.Close()

	ch := responsesStreamForTest(t, srv.URL, provider.Request{
		Model: "model-a",
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Parts: []provider.Part{
				{Type: provider.PartToolUse, CallID: "call_1", Name: "builtin_time_get_current", Args: json.RawMessage(`{"timezone":"Asia/Singapore"}`)},
				{Type: provider.PartToolResult, CallID: "call_1", Name: "builtin_time_get_current", Ok: true, Content: `{"iso":"now"}`},
			}},
		},
	})
	_ = collect(t, ch)

	if len(got.Input) != 2 {
		t.Fatalf("unexpected input: %+v", got.Input)
	}
	if got.Input[0].Type != "function_call" || got.Input[0].CallID != "call_1" || got.Input[0].Name != "builtin_time_get_current" || got.Input[0].Arguments != `{"timezone":"Asia/Singapore"}` {
		t.Fatalf("function_call item wrong: %+v", got.Input[0])
	}
	if got.Input[1].Type != "function_call_output" || got.Input[1].CallID != "call_1" || got.Input[1].Output != `{"iso":"now"}` {
		t.Fatalf("function_call_output item wrong: %+v", got.Input[1])
	}
}

func TestResponsesRequestDropsInterruptedToolHistory(t *testing.T) {
	client := NewResponses(Config{BaseURL: "http://example.test"})
	httpReq, err := client.newRequest(context.Background(), provider.Request{
		Model: "model-a",
		Messages: []provider.Message{
			{Role: provider.RoleAssistant, Parts: []provider.Part{
				{Type: provider.PartToolUse, CallID: "completed", Name: "lookup", Args: json.RawMessage(`{}`)},
				{Type: provider.PartToolResult, CallID: "completed", Name: "lookup", Ok: true, Content: `{"ok":true}`},
				{Type: provider.PartToolUse, CallID: "interrupted", Name: "builtin_file_patch", Args: json.RawMessage(`{}`)},
			}},
			{Role: provider.RoleUser, Text: "continue"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer httpReq.Body.Close()
	var body responsesRequest
	if err := json.NewDecoder(httpReq.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if len(body.Input) != 3 || body.Input[0].Type != "function_call" || body.Input[0].CallID != "completed" ||
		body.Input[1].Type != "function_call_output" || body.Input[1].CallID != "completed" ||
		body.Input[2].Role != "user" || body.Input[2].Content != "continue" {
		t.Fatalf("unpaired call should not be replayed: %+v", body.Input)
	}
}

func TestResponsesRequestDropsUnpairedNativeContinuation(t *testing.T) {
	inputs := []responsesInputMessage{
		{Raw: `{"type":"function_call","call_id":"interrupted","name":"lookup","arguments":"{}"}`},
		{Raw: `{"type":"function_call","call_id":"completed","name":"lookup","arguments":"{}"}`},
		{Type: "function_call_output", CallID: "completed", Output: `{"ok":true}`},
		{Type: "function_call_output", CallID: "orphan", Output: `{"ok":false}`},
		{Role: "user", Content: "continue"},
	}
	got := sanitizeResponsesToolInputs(inputs)
	if len(got) != 3 || got[0] != inputs[1] || got[1] != inputs[2] || got[2] != inputs[4] {
		t.Fatalf("unexpected sanitized inputs: %+v", got)
	}
}

func TestResponsesContinuationReplaysNativeOutputItems(t *testing.T) {
	out := make(chan provider.Chunk, 8)
	err := readResponsesSSE(context.Background(), strings.NewReader(
		`data: {"type":"response.output_item.added","item":{"id":"fc_1","call_id":"call_1","type":"function_call","name":"lookup","arguments":""}}`+"\n\n"+
			`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"q\":\"value\"}"}`+"\n\n"+
			`data: {"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[{"type":"summary_text","text":"summary"}]}}`+"\n\n"+
			`data: {"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"value\"}"}}`+"\n\n"+
			`data: {"type":"response.completed"}`+"\n\n",
	), out)
	close(out)
	if err != nil {
		t.Fatal(err)
	}
	var continuation *provider.Continuation
	for chunk := range out {
		if chunk.Done {
			continuation = chunk.Continuation
		}
	}
	if continuation == nil || continuation.Kind != provider.ContinuationOpenAIResponses {
		t.Fatalf("missing responses continuation: %+v", continuation)
	}

	inputs := responsesInputsFor(provider.Message{
		Role: provider.RoleAssistant,
		Parts: []provider.Part{
			{Type: provider.PartThought, Text: "display-only summary"},
			{Type: provider.PartToolUse, CallID: "call_1", Name: "lookup", Args: json.RawMessage(`{"q":"value"}`)},
			{Type: provider.PartToolResult, CallID: "call_1", Name: "lookup", Ok: true, Content: `{"answer":1}`},
		},
		Continuations: []provider.Continuation{*continuation},
	}, true)
	encoded, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	var items []map[string]any
	if err := json.Unmarshal(encoded, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d replay items, want 3: %s", len(items), encoded)
	}
	if items[0]["type"] != "reasoning" || items[0]["id"] != "rs_1" || items[0]["encrypted_content"] != "cipher" {
		t.Fatalf("reasoning item changed: %+v", items[0])
	}
	if items[1]["type"] != "function_call" || items[1]["id"] != "fc_1" || items[1]["call_id"] != "call_1" {
		t.Fatalf("function call item changed: %+v", items[1])
	}
	if items[2]["type"] != "function_call_output" || items[2]["call_id"] != "call_1" || items[2]["output"] != `{"answer":1}` {
		t.Fatalf("tool result item changed: %+v", items[2])
	}
}

func TestResponsesContinuationFallsBackToCompletedOutput(t *testing.T) {
	out := make(chan provider.Chunk, 2)
	err := readResponsesSSE(context.Background(), strings.NewReader(
		`data: {"type":"response.completed","response":{"output":[{"type":"reasoning","id":"rs_1","encrypted_content":"cipher"}]}}`+"\n\n",
	), out)
	close(out)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range out {
		if !chunk.Done {
			continue
		}
		if chunk.Continuation == nil || !strings.Contains(string(chunk.Continuation.Data), `"encrypted_content":"cipher"`) {
			t.Fatalf("completed output was not retained: %+v", chunk.Continuation)
		}
		return
	}
	t.Fatal("missing done chunk")
}

func TestResponsesToolCallChunks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.output_item.added","item":{"id":"call_1","type":"function_call","name":"web_fetch"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.function_call_arguments.delta","item_id":"call_1","delta":"{\"url\""}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.function_call_arguments.delta","item_id":"call_1","delta":":\"https://example.com\"}"}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.completed"}`+"\n\n")
	}))
	defer srv.Close()

	chunks := collect(t, responsesStreamForTest(t, srv.URL, provider.Request{Model: "m"}))
	if len(chunks) != 4 {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	if chunks[0].Tool == nil || chunks[0].Tool.CallID != "call_1" || chunks[0].Tool.Name != "web_fetch" {
		t.Fatalf("tool start wrong: %+v", chunks[0])
	}
	if chunks[1].Tool == nil || chunks[1].Tool.ArgsDelta != `{"url"` {
		t.Fatalf("first args chunk wrong: %+v", chunks[1])
	}
	if !chunks[3].Done || chunks[3].Finish != provider.FinishToolCalls {
		t.Fatalf("finish chunk wrong: %+v", chunks[3])
	}
}

func TestResponsesStreamFailed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"partial"}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.failed","response":{"error":{"message":"boom"}}}`+"\n\n")
	}))
	defer srv.Close()

	chunks := collect(t, responsesStreamForTest(t, srv.URL, provider.Request{Model: "m"}))
	if chunksText(chunks) != "partial" || chunks[len(chunks)-1].Err == nil {
		t.Fatalf("want partial text then error chunk, got %+v", chunks)
	}
}

func TestResponsesInputsForImagePart(t *testing.T) {
	inputs := responsesInputsFor(provider.Message{
		Role: provider.RoleUser,
		Parts: []provider.Part{
			{Type: provider.PartText, Text: "看图"},
			{Type: provider.PartImage, MIME: "image/png", Data: []byte("png")},
		},
	}, true)
	data, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, `"type":"input_image"`) || !strings.Contains(body, `data:image/png;base64,cG5n`) {
		t.Fatalf("image part not serialized for responses: %s", body)
	}
}

func TestResponsesInputsForAudioPart(t *testing.T) {
	msg := provider.Message{
		Role: provider.RoleUser,
		Parts: []provider.Part{
			{Type: provider.PartText, Text: "听一下"},
			{Type: provider.PartAudio, MIME: "audio/wav", Data: []byte("wav")},
		},
	}
	for _, tc := range []struct {
		baseURL string
		direct  bool
	}{
		{"https://api.openai.com/v1/", true},
		{"https://compatible.example/v1", false},
	} {
		client := NewResponses(Config{BaseURL: tc.baseURL})
		req, err := client.newRequest(t.Context(), provider.Request{Model: "gpt-6.3-astra", Messages: []provider.Message{msg}})
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Input []struct {
				Content []struct {
					Type       string                         `json:"type"`
					Text       string                         `json:"text"`
					AudioURL   string                         `json:"audio_url"`
					InputAudio *struct{ Data, Format string } `json:"input_audio"`
				}
			}
		}
		err = json.NewDecoder(req.Body).Decode(&body)
		req.Body.Close()
		if err != nil || len(body.Input) != 1 || len(body.Input[0].Content) != 2 {
			t.Fatalf("bad media request: %+v %v", body, err)
		}
		parts := body.Input[0].Content
		if parts[0].Type != "input_text" || parts[0].Text != "听一下" || parts[1].Type != "input_audio" {
			t.Fatalf("wrong parts: %+v", parts)
		}
		if tc.direct {
			if parts[1].AudioURL != "data:audio/wav;base64,d2F2" || parts[1].InputAudio != nil {
				t.Fatalf("wrong Responses audio: %+v", parts[1])
			}
		} else if a := parts[1].InputAudio; a == nil || a.Data != "d2F2" || a.Format != "wav" || parts[1].AudioURL != "" {
			t.Fatalf("changed compatible audio: %+v", parts[1])
		}
	}
}

func responsesStreamForTest(t *testing.T, baseURL string, req provider.Request) <-chan provider.Chunk {
	t.Helper()
	client := NewResponses(Config{BaseURL: baseURL, APIKey: "test-key"})
	ch, err := client.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}
