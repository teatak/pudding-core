package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/store"
)

func TestCreateSessionRequestReplay(t *testing.T) {
	srv, st := newTestServer(t)
	body := map[string]string{"clientRequestID": "creation-uuid", "provider": "mock", "model": "mock"}
	// Discard the response, as when a connection loses it after the commit.
	first := req(t, http.MethodPost, srv.URL+"/sessions", body)
	if first.StatusCode != http.StatusCreated {
		t.Fatal(first.Status)
	}
	first.Body.Close()
	replay := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions", body))
	sessions, err := st.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0].ID != replay.ID {
		t.Fatalf("creation duplicated: %v %v", sessions, err)
	}
	title := "new name"
	if _, err := st.UpdateSession(context.Background(), replay.ID, store.SessionUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	body["title"] = "old title"
	body["model"] = "other-model"
	again := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions", body))
	if again.Title != title || again.Model != "mock" || again.ID != replay.ID {
		t.Fatalf("replay overwrote state: %+v", again)
	}
	for _, key := range []string{"", "bad key", "../path", "中文", strings.Repeat("x", 201)} {
		body["clientRequestID"] = key
		r := req(t, http.MethodPost, srv.URL+"/sessions", body)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("key %q: %s", key, r.Status)
		}
	}
}

func TestSessionApprovalModel(t *testing.T) {
	srv, _ := newTestServer(t)
	request := func(source, method, path, body string, want int) store.Session {
		t.Helper()
		r, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+testToken)
		if source != "desktop" {
			r.Header.Set(engine.RequestSourceHeader, source)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			resp.Body.Close()
			t.Fatalf("%s %s: %s", method, path, resp.Status)
		}
		if want >= 400 {
			resp.Body.Close()
			return store.Session{}
		}
		return decodeJSON[store.Session](t, resp)
	}
	const full = `{"clientRequestID":"relay-draft","provider":"mock","model":"main","approvalMode":"full"}`
	request("remote", "POST", "/sessions", full, 403)
	paired := request("relay", "POST", "/sessions", full, 201)
	pairedPath := "/sessions/" + paired.ID
	if paired.ApprovalMode != store.ApprovalFull || request("desktop", "GET", pairedPath, "", 200).ApprovalMode != store.ApprovalFull {
		t.Fatal("the desktop did not see the Relay draft's full access choice")
	}
	request("remote", "PATCH", pairedPath, `{"approvalMode":"ask"}`, 403)
	request("relay", "PATCH", pairedPath, `{"approvalMode":"invalid"}`, 400)
	for _, mode := range []store.ApprovalMode{store.ApprovalAsk, store.ApprovalAuto, store.ApprovalFull} {
		updated := request("relay", "PATCH", pairedPath, `{"approvalMode":"`+string(mode)+`"}`, 200)
		if updated.ApprovalMode != mode || request("desktop", "GET", pairedPath, "", 200).ApprovalMode != mode {
			t.Fatalf("Relay did not persist %q on the same conversation", mode)
		}
	}

	const create = `{"provider":"mock","model":"main","approvalModel":{"provider":"other","model":"review"}}`
	request("relay", "POST", "/sessions", create, 403)
	request("remote", "POST", "/sessions", create, 403)
	s := request("desktop", "POST", "/sessions", create, 201)
	if s.ApprovalModel == nil || s.ApprovalModel.Enabled || s.ApprovalModel.Provider != "other" || s.ApprovalModel.Model != "review" || s.ApprovalMode != store.ApprovalAuto {
		t.Fatalf("create: %+v", s)
	}
	path := "/sessions/" + s.ID
	const change = `{"approvalModel":{"enabled":true,"provider":"local_agent:codex","model":"custom"}}`
	const follow = `{"approvalModel":{"enabled":true}}`
	request("remote", "PATCH", path, change, 403)
	request("relay", "PATCH", path, change, 403)
	request("relay", "PATCH", path, `{"approvalMode":"full","approvalModel":{"enabled":true}}`, 403)
	if updated := request("relay", "PATCH", path, `{"approvalMode":"ask"}`, 200); updated.ApprovalMode != store.ApprovalAsk || updated.ApprovalModel == nil || *updated.ApprovalModel != *s.ApprovalModel {
		t.Fatal("changing the mode must preserve the desktop's reviewer")
	}
	request("desktop", "PATCH", path, `{"approvalModel":{"provider":"mock"}}`, 400)
	request("desktop", "PATCH", path, change, 200)
	request("remote", "PATCH", path, follow, 403)
	s = request("desktop", "PATCH", path, `{"model":"new-main"}`, 200)
	if s.Model != "new-main" || s.ApprovalModel == nil || !s.ApprovalModel.Enabled || s.ApprovalModel.Provider != "local_agent:codex" || s.ApprovalModel.Model != "custom" {
		t.Fatalf("independent models: %+v", s)
	}
	s = request("desktop", "PATCH", path, `{"approvalModel":{"enabled":false,"provider":"local_agent:codex","model":"custom"}}`, 200)
	if s.ApprovalModel == nil || s.ApprovalModel.Enabled || s.ApprovalModel.Model != "custom" {
		t.Fatalf("remember disabled reviewer: %+v", s)
	}
	request("desktop", "PATCH", path, follow, 200)
	if s := request("desktop", "GET", path, "", 200); s.ApprovalModel == nil || *s.ApprovalModel != (store.ApprovalModel{Enabled: true}) || s.Model != "new-main" {
		t.Fatalf("follow session: %+v", s)
	}
}
