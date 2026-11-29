package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/store"
)

func TestRemoteQueuedLocalAgentResponse(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "queue", Provider: codexaccount.Provider, Model: "model"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "queue", TurnID: "running", UserMessageID: "initial", ClientMessageID: "initial", UserText: "initial"}); err != nil {
		t.Fatal(err)
	}
	snapshot := json.RawMessage(`{"localAgent":{"accountID":"desktop-account","cwd":"desktop-workspace"}}`)
	if _, err := st.QueueInput(ctx, store.QueueInputInput{SessionID: "queue", ClientMessageID: "pending", Text: "Before edit", Provider: codexaccount.Provider, Model: "model", ModelConfig: snapshot}); err != nil {
		t.Fatal(err)
	}
	for _, action := range []struct{ method, path, body, text string }{
		{http.MethodGet, "", "", "Before edit"},
		{http.MethodPatch, "/pending", `{"text":"After edit"}`, "After edit"},
		{http.MethodPost, "/reorder", `{"clientMessageIDs":["pending"]}`, "After edit"},
	} {
		req, err := http.NewRequest(action.method, srv.URL+"/sessions/queue/queued-inputs"+action.path, strings.NewReader(action.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set(engine.RequestSourceHeader, "remote")
		response, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			store.QueuedInput
			QueuedInputs []store.QueuedInput `json:"queuedInputs"`
		}
		err = json.NewDecoder(response.Body).Decode(&payload)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", action.method, response.StatusCode, err)
		}
		input := payload.QueuedInput
		if action.method != http.MethodPatch {
			if len(payload.QueuedInputs) != 1 {
				t.Fatalf("%s returned %d queued inputs", action.method, len(payload.QueuedInputs))
			}
			input = payload.QueuedInputs[0]
		}
		if input.ClientMessageID != "pending" || input.Text != action.text || len(input.ModelConfig) != 0 {
			t.Fatalf("%s returned an invalid queued input: %+v", action.method, input)
		}
	}
	inputs, err := st.ListQueuedInputs(ctx, "queue")
	if err != nil || len(inputs) != 1 || string(inputs[0].ModelConfig) != string(snapshot) {
		t.Fatalf("runtime snapshot was not preserved: %v, %v", inputs, err)
	}
}

func TestReorderQueuedInputsHTTP(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "queue", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "queue", TurnID: "running", UserMessageID: "initial", ClientMessageID: "initial", UserText: "initial"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := st.QueueInput(ctx, store.QueueInputInput{SessionID: "queue", ClientMessageID: id, Text: id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"clientMessageIDs":["b","a"]}`, http.StatusOK},
		{`{"clientMessageIDs":["a","a"]}`, http.StatusConflict},
		{`{"clientMessageIDs":["b"]}`, http.StatusConflict},
		{`{}`, http.StatusBadRequest},
	} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/sessions/queue/queued-inputs/reorder", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != tc.status {
			t.Fatalf("status=%d expected=%d", res.StatusCode, tc.status)
		}
		if tc.status == http.StatusOK {
			var payload struct {
				QueuedInputs []*store.QueuedInput `json:"queuedInputs"`
			}
			if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			if len(payload.QueuedInputs) != 2 || payload.QueuedInputs[0].ClientMessageID != "b" {
				t.Fatal("wrong response order")
			}
		}
		res.Body.Close()
	}
	inputs, err := st.ListQueuedInputs(ctx, "queue")
	if err != nil || len(inputs) != 2 || inputs[0].ClientMessageID != "b" {
		t.Fatal("failed request changed order")
	}
}
