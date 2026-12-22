package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/attachment"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
	"github.com/teatak/pudding-core/internal/desktopcamera"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/githubapp"
	"github.com/teatak/pudding-core/internal/home"
	"github.com/teatak/pudding-core/internal/oauthbroker"
	appsvc "github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/provider"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	skillsvc "github.com/teatak/pudding-core/internal/skill"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/sqlitestore"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

const testToken = "test-token"

func TestTurnOutlineEndpoint(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "outline", Title: "Outline", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	resp := req(t, http.MethodGet, srv.URL+"/sessions/outline/turn-outline", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	var result struct {
		Turns []store.TurnOutline `json:"turns"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Turns == nil || len(result.Turns) != 0 {
		t.Fatalf("empty outline: %+v", result)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "outline", TurnID: "topic", UserMessageID: "topic-user", ClientMessageID: "topic-input", UserText: "新话题"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "topic", Status: store.TurnCompleted, AssistantParts: []store.ContentPart{
		{Type: store.ContentPartText, Text: "回答"},
		{Type: store.ContentPartToolUse, CallID: "marker", Name: "builtin_set_turn_topic", Args: json.RawMessage(`{"title":"主题标题"}`)},
		{Type: store.ContentPartToolResult, CallID: "marker", Name: "builtin_set_turn_topic", Ok: true, Content: `{"title":"主题标题"}`},
	}}); err != nil {
		t.Fatal(err)
	}
	populated := req(t, http.MethodGet, srv.URL+"/sessions/outline/turn-outline", nil)
	defer populated.Body.Close()
	if populated.StatusCode != http.StatusOK {
		t.Fatalf("populated status: %d", populated.StatusCode)
	}
	if err := json.NewDecoder(populated.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if len(result.Turns) != 1 || result.Turns[0].TopicTitle != "主题标题" || result.Turns[0].Answer != "回答" {
		t.Fatalf("topic projection: %+v", result)
	}
	missing := req(t, http.MethodGet, srv.URL+"/sessions/missing/turn-outline", nil)
	defer missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing status: %d", missing.StatusCode)
	}
}

func newTestServer(t *testing.T) (*httptest.Server, store.Store) {
	srv, st, _ := newTestServerWithHome(t)
	return srv, st
}

func newTestServerWithHome(t *testing.T) (*httptest.Server, store.Store, string) {
	t.Helper()
	ms := storetest.New(t)
	if err := ms.PutProviderProfile(context.Background(), &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible"}); err != nil {
		t.Fatal(err)
	}
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"你好", "世界"}), mock.WithDelay(5*time.Millisecond))), ms, engine.WithAttachmentHome(homeDir))
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(homeDir).Handler(testToken, nil))
	t.Cleanup(srv.Close)
	return srv, ms, homeDir
}

func TestListProjectsReturnsEmptyArrayForSQLiteStore(t *testing.T) {
	homeDir := t.TempDir()
	st, err := sqlitestore.Open(filepath.Join(homeDir, "pudding.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(st, hub, registry.Static(mock.New()), cfg, engine.WithAttachmentHome(homeDir))
	handler := New(eng, st, cfg, hub).WithHome(homeDir).Handler(testToken, nil)
	req := httptest.NewRequest(http.MethodGet, "/projects", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	payload := struct {
		Projects json.RawMessage `json:"projects"`
	}{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if string(payload.Projects) != "[]" {
		t.Fatalf("projects = %s, want []", payload.Projects)
	}
}

func TestCreateProjectAllowsEmptyDirectoryList(t *testing.T) {
	srv, _ := newTestServer(t)
	resp := req(t, http.MethodPost, srv.URL+"/projects", map[string]any{
		"name":     "Empty project",
		"rootDirs": []string{},
	})
	if resp.StatusCode != http.StatusCreated {
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	payload := decodeJSON[struct {
		Name     string          `json:"name"`
		RootDirs json.RawMessage `json:"rootDirs"`
	}](t, resp)
	if payload.Name != "Empty project" || string(payload.RootDirs) != "[]" {
		t.Fatalf("unexpected project response: name=%q rootDirs=%s", payload.Name, payload.RootDirs)
	}
}

type projectCleanupRecorder struct {
	*tool.BuiltinRunner
	revoked []string
}

func (r *projectCleanupRecorder) RevokeCommandProject(id string) error {
	r.revoked = append(r.revoked, id)
	return nil
}

func TestProjectChangesRevokeSandboxAccess(t *testing.T) {
	st := storetest.New(t)
	for _, id := range []string{"a", "b"} {
		if err := st.CreateProject(t.Context(), &store.Project{ID: id, Name: id, RootDirs: []string{"/" + id}}); err != nil {
			t.Fatal(err)
		}
	}
	r := &projectCleanupRecorder{BuiltinRunner: tool.NewBuiltinRunner()}
	hub := event.NewHub()
	eng := engine.New(st, hub, registry.Static(mock.New()), st, engine.WithTools(tool.NewMultiRunner(r)))
	t.Cleanup(eng.Stop)
	handler := New(eng, st, st, hub).Handler(testToken, nil)
	for _, tc := range []struct {
		method, path, body string
		status             int
		revoked            []string
	}{
		{http.MethodPatch, "a", `{"name":"renamed"}`, http.StatusOK, nil},
		{http.MethodPatch, "a", `{"rootDirs":["/new"]}`, http.StatusOK, []string{"a"}},
		{http.MethodPost, "a/merge", `{"sourceProjectID":"b","name":"merged","rootDirs":["/new","/b"]}`, http.StatusConflict, nil},
		{http.MethodPost, "a/merge", `{"sourceProjectID":"b","name":"merged","rootDirs":["/b"]}`, http.StatusOK, []string{"a", "b"}},
		{http.MethodDelete, "a", "", http.StatusNoContent, []string{"a"}},
	} {
		r.revoked = nil
		req := httptest.NewRequest(tc.method, "/projects/"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != tc.status || !reflect.DeepEqual(r.revoked, tc.revoked) {
			t.Fatalf("%s %s: response %d %s, revoked %v", tc.method, tc.path, res.Code, res.Body, r.revoked)
		}
	}
}

func TestMergeProjectMovesSessionsAndDeletesSource(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	target := &store.Project{ID: "merge_target", Name: "Target", RootDirs: []string{"/target"}}
	source := &store.Project{ID: "merge_source", Name: "Source", RootDirs: []string{"/shared"}}
	for _, project := range []*store.Project{target, source} {
		if err := st.CreateProject(ctx, project); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateSession(ctx, &store.Session{
		ID: "merge_session", Provider: "mock", Model: "mock", ProjectID: source.ID,
	}); err != nil {
		t.Fatal(err)
	}
	resp := req(t, http.MethodPost, srv.URL+"/projects/"+target.ID+"/merge", map[string]any{
		"sourceProjectID": source.ID,
		"name":            "Merged",
		"rootDirs":        []string{"/shared"},
	})
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}
	merged := decodeJSON[store.Project](t, resp)
	if merged.ID != target.ID || merged.Name != "Merged" || !store.SameProjectDirs(merged.RootDirs, []string{"/shared"}) {
		t.Fatalf("merged project = %+v", merged)
	}
	if _, err := st.GetProject(ctx, source.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("source project still exists: %v", err)
	}
	session, err := st.GetSession(ctx, "merge_session")
	if err != nil {
		t.Fatal(err)
	}
	if session.ProjectID != target.ID {
		t.Fatalf("session project = %q", session.ProjectID)
	}
}

func TestGetTurnFileChangeIsSessionScoped(t *testing.T) {
	ms := storetest.New(t)
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(homeDir))
	handler := New(eng, ms, ms, hub).WithHome(homeDir).Handler(testToken, nil)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{ID: "sess_changes", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID: "sess_changes", TurnID: "turn_changes", UserMessageID: "msg_changes",
		ClientMessageID: "client_changes", UserText: "change it",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: "turn_changes", Status: store.TurnCompleted,
		FileChanges: []store.TurnFileChangeInput{{
			RootPath: "/tmp/project", Path: "main.go", Kind: store.FileChangeModified,
			OldContent: "old\n", NewContent: "new\n", Additions: 1, Deletions: 1,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	turn, err := ms.GetConversationTurn(ctx, "sess_changes", "turn_changes")
	if err != nil || len(turn.FileChanges) != 1 {
		t.Fatalf("turn file changes = %+v, err=%v", turn.FileChanges, err)
	}

	path := fmt.Sprintf("/sessions/sess_changes/turns/turn_changes/file-changes/%s", turn.FileChanges[0].ID)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", recorder.Code, recorder.Body.String())
	}
	var change store.TurnFileChange
	if err := json.Unmarshal(recorder.Body.Bytes(), &change); err != nil {
		t.Fatal(err)
	}
	if change.OldContent != "old\n" || change.NewContent != "new\n" {
		t.Fatalf("change = %+v", change)
	}

	req = httptest.NewRequest(http.MethodGet, strings.Replace(path, "sess_changes", "sess_other", 1), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("cross-session status = %d", recorder.Code)
	}
}

func TestUndoRedoTurnFileChanges(t *testing.T) {
	ms := storetest.New(t)
	homeDir := t.TempDir()
	root := t.TempDir()
	path := filepath.Join(root, "main.txt")
	if err := os.WriteFile(path, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := ms.CreateProject(ctx, &store.Project{ID: "project", Name: "project", RootDirs: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{ID: "session", Provider: "mock", Model: "mock", ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{SessionID: "session", TurnID: "turn", UserMessageID: "message", ClientMessageID: "client", UserText: "change"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{TurnID: "turn", Status: store.TurnCompleted, FileChanges: []store.TurnFileChangeInput{{
		RootPath: root, Path: "main.txt", Kind: store.FileChangeModified,
		OldContent: "old\n", NewContent: "new\n", OldMode: uint32(info.Mode().Perm()), NewMode: uint32(info.Mode().Perm()),
		OldType: "file", NewType: "file", SnapshotVersion: 1,
		OldDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("old\n"))),
		NewDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("new\n"))),
	}}}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(homeDir))
	server := New(eng, ms, ms, hub).WithHome(homeDir)
	server.workspaceWriteWait = 50 * time.Millisecond
	handler := server.Handler(testToken, nil)

	initial, err := ms.GetConversationTurn(ctx, "session", "turn")
	if err != nil {
		t.Fatal(err)
	}
	send := func(action, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/sessions/session/turns/turn/file-changes/"+action, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != want {
			t.Fatalf("%s %s: status=%d body=%s", action, body, recorder.Code, recorder.Body.String())
		}
	}
	for _, body := range []string{"", "{}", `{"expectedRevision":0}`, `{"expectedRevision":-1}`, `{"expectedRevision":1.5}`, `{"expectedRevision":"bad"}`, `{"expectedRevision":9007199254740992}`} {
		send("undo", body, http.StatusBadRequest)
	}

	for _, action := range []struct{ name, want string }{{"undo", "old\n"}, {"redo", "new\n"}} {
		turn, err := ms.GetConversationTurn(ctx, "session", "turn")
		if err != nil {
			t.Fatal(err)
		}
		// Another session/command owns the files until its end snapshot is taken.
		release, err := eng.AcquireWorkspaceWrite(ctx, []string{root})
		if err != nil {
			t.Fatal(err)
		}
		blockedCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		blocked := httptest.NewRequest(http.MethodPost, "/sessions/session/turns/turn/file-changes/"+action.name, strings.NewReader(fmt.Sprintf(`{"expectedRevision":%d}`, turn.FileChangeRevision))).WithContext(blockedCtx)
		blocked.Header.Set("Authorization", "Bearer "+testToken)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, blocked)
		release()
		var rejected struct{ Error string }
		if err := json.Unmarshal(response.Body.Bytes(), &rejected); err != nil ||
			response.Code != http.StatusConflict || rejected.Error != "workspace_busy" || blockedCtx.Err() != nil {
			cancel()
			t.Fatalf("expected workspace_busy before the request deadline: %d %s", response.Code, response.Body.String())
		}
		cancel()
		unchanged, err := ms.GetConversationTurn(ctx, "session", "turn")
		if err != nil || unchanged.FileChangeRevision != turn.FileChangeRevision {
			t.Fatalf("canceled replay changed state: %+v %v", unchanged, err)
		}
		req := httptest.NewRequest(http.MethodPost, "/sessions/session/turns/turn/file-changes/"+action.name, strings.NewReader(fmt.Sprintf(`{"expectedRevision":%d}`, turn.FileChangeRevision)))
		req.Header.Set("Authorization", "Bearer "+testToken)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", action.name, recorder.Code, recorder.Body.String())
		}
		var result struct {
			State    string `json:"state"`
			Revision int64  `json:"revision"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || result.Revision <= turn.FileChangeRevision {
			t.Fatalf("response=%+v err=%v", result, err)
		}
		send(action.name, fmt.Sprintf(`{"expectedRevision":%d}`, turn.FileChangeRevision), http.StatusConflict)
		content, err := os.ReadFile(path)
		if err != nil || string(content) != action.want {
			t.Fatalf("%s content=%q err=%v", action.name, content, err)
		}
	}

	send("undo", fmt.Sprintf(`{"expectedRevision":%d}`, initial.FileChangeRevision), http.StatusConflict)
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "new\n" {
		t.Fatalf("stale cycle changed file: %q %v", content, err)
	}
}

func newConfigTestServer(t *testing.T) (*httptest.Server, store.Store, *config.Manager) {
	return newConfigTestServerWithGitHub(t, nil)
}

func newConfigTestServerWithGitHub(t *testing.T, github *githubapp.Client) (*httptest.Server, store.Store, *config.Manager) {
	t.Helper()
	ms := storetest.New(t)
	homeDir := t.TempDir()
	cfg := config.NewManager(homeDir).WithCredentialCipher(credentialtest.Cipher{})
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	writeOAuthTestPlugins(t, homeDir)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"你好", "世界"}), mock.WithDelay(5*time.Millisecond))), cfg, engine.WithAttachmentHome(homeDir))
	server := New(eng, ms, cfg, hub).WithHome(homeDir).WithPlugins(appsvc.NewService(homeDir, nil))
	if github != nil {
		server.WithGitHubClient(github)
	}
	srv := httptest.NewServer(server.Handler(testToken, nil))
	t.Cleanup(srv.Close)
	return srv, ms, cfg
}

func newGitHubAppTestServer(t *testing.T, broker, github *httptest.Server) (*httptest.Server, store.Store, *config.Manager) {
	t.Helper()
	ms := storetest.New(t)
	homeDir := t.TempDir()
	cfg := config.NewManager(homeDir).WithCredentialCipher(credentialtest.Cipher{})
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	writeOAuthTestPlugins(t, homeDir)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), cfg, engine.WithAttachmentHome(homeDir))
	brokerClient := oauthbroker.New(broker.URL, broker.Client())
	plugins := appsvc.NewService(homeDir, cfg).WithOAuthBroker(brokerClient)
	server := New(eng, ms, cfg, hub).
		WithHome(homeDir).
		WithPlugins(plugins).
		WithOAuthBroker(brokerClient).
		WithGitHubClient(githubapp.New(github.URL, github.Client()))
	srv := httptest.NewServer(server.Handler(testToken, nil))
	t.Cleanup(srv.Close)
	return srv, ms, cfg
}

func newAudioTestServer(t *testing.T) (*httptest.Server, store.Store, *voice.Manager) {
	t.Helper()
	ms := storetest.New(t)
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"你好"}))), ms, engine.WithAttachmentHome(homeDir))
	manager := voice.NewManager()
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(homeDir).WithVoice(manager).Handler(testToken, nil))
	t.Cleanup(srv.Close)
	return srv, ms, manager
}

func TestAudioBindingsAreSessionScoped(t *testing.T) {
	srv, st, _ := newAudioTestServer(t)
	ctx := context.Background()
	for _, id := range []string{"sess_a", "sess_b"} {
		if err := st.CreateSession(ctx, &store.Session{ID: id, Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
	}

	type bindingsPayload struct {
		Bindings voice.Bindings `json:"bindings"`
	}
	type bindPayload struct {
		OK       bool           `json:"ok"`
		Bindings voice.Bindings `json:"bindings"`
	}

	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_a/audio/bindings", nil)
	got := decodeJSON[bindingsPayload](t, resp)
	if got.Bindings.InputOwner != "" {
		t.Fatalf("initial bindings = %+v", got.Bindings)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_a/audio/output", map[string]bool{"enabled": true})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("removed audio output endpoint status = %d, want 404", resp.StatusCode)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_a/audio/input", map[string]bool{"enabled": true})
	bound := decodeJSON[bindPayload](t, resp)
	if resp.StatusCode != http.StatusOK || !bound.OK || bound.Bindings.InputOwner != "sess_a" {
		t.Fatalf("bind input response status=%d body=%+v", resp.StatusCode, bound)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_b/audio/input", map[string]any{"enabled": true, "mode": "raw"})
	bound = decodeJSON[bindPayload](t, resp)
	if resp.StatusCode != http.StatusOK || bound.Bindings.InputOwner != "sess_b" || bound.Bindings.InputMode != voice.InputModeRaw {
		t.Fatalf("replace input response status=%d body=%+v", resp.StatusCode, bound)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_a/audio/input", map[string]bool{"enabled": false})
	bound = decodeJSON[bindPayload](t, resp)
	if resp.StatusCode != http.StatusOK || bound.Bindings.InputOwner != "sess_b" {
		t.Fatalf("non-owner disable response status=%d body=%+v", resp.StatusCode, bound)
	}

	resp = req(t, http.MethodDelete, srv.URL+"/sessions/sess_a", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_b/audio/bindings", nil)
	got = decodeJSON[bindingsPayload](t, resp)
	if got.Bindings.InputOwner != "sess_b" {
		t.Fatalf("bindings after delete = %+v", got.Bindings)
	}
}

func TestAudioBindingRequiresExistingSession(t *testing.T) {
	srv, _, _ := newAudioTestServer(t)
	resp := req(t, http.MethodPost, srv.URL+"/sessions/missing/audio/input", map[string]bool{"enabled": true})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestAudioBindingErrorDoesNotExposeInternalDetail(t *testing.T) {
	ms := storetest.New(t)
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"你好"}))), ms, engine.WithAttachmentHome(homeDir))
	controller := &failingVoiceController{inputErr: fmt.Errorf("%w: /secret/runtime/model.int8.onnx missing", voice.ErrInputUnavailable)}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(homeDir).WithVoice(controller).Handler(testToken, nil))
	t.Cleanup(srv.Close)
	if err := ms.CreateSession(context.Background(), &store.Session{ID: "sess_audio_error", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_audio_error/audio/input", map[string]bool{"enabled": true})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[map[string]string](t, resp)
	if payload["error"] != "audio_input_unavailable" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload["detail"] != "" || strings.Contains(fmt.Sprint(payload), "/secret") {
		t.Fatalf("internal detail leaked: %+v", payload)
	}
}

func TestAudioBindingReportsUnavailableInputRoute(t *testing.T) {
	ms := storetest.New(t)
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"你好"}))), ms, engine.WithAttachmentHome(homeDir))
	controller := &failingVoiceController{inputErr: fmt.Errorf("%w: internal route detail", voice.ErrInputRouteUnavailable)}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(homeDir).WithVoice(controller).Handler(testToken, nil))
	t.Cleanup(srv.Close)
	if err := ms.CreateSession(context.Background(), &store.Session{ID: "sess_audio_route", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_audio_route/audio/input", map[string]bool{"enabled": true})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[map[string]string](t, resp)
	if payload["error"] != "audio_input_route_unavailable" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload["detail"] != "" || strings.Contains(fmt.Sprint(payload), "internal route detail") {
		t.Fatalf("internal detail leaked: %+v", payload)
	}
}

type failingVoiceController struct {
	inputErr error
}

func (c *failingVoiceController) Snapshot() voice.Bindings {
	return voice.Bindings{}
}

func (c *failingVoiceController) BindInput(string, bool, ...voice.InputMode) (voice.Bindings, error) {
	return voice.Bindings{}, c.inputErr
}

func (c *failingVoiceController) ReleaseSession(string) voice.Bindings {
	return voice.Bindings{}
}

func TestDesktopAboutIncludesAudioConfig(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodGet, srv.URL+"/desktop/about", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[struct {
		Sections []desktopAboutSection `json:"sections"`
	}](t, resp)
	rows := map[string]string{}
	for _, section := range payload.Sections {
		for _, row := range section.Rows {
			rows[section.ID+"."+row.Key] = row.Value
		}
	}
	if rows["driver.type"] != "portaudio" ||
		rows["asr.engine"] != "sherpa-sensevoice" ||
		rows["asr.language"] != "zh" ||
		rows["asr.use_itn"] != "off" ||
		rows["asr_vad.threshold"] != "0.6" ||
		rows["asr_vad.preroll_millis"] != "640" ||
		rows["asr_vad.min_energy"] != "0.01" ||
		rows["asr_vad.min_speech_millis"] != "96" ||
		rows["aec.enabled"] != "on" ||
		rows["aec.model"] != "webrtc" ||
		rows["ns.enabled"] != "on" ||
		rows["ns.level"] != "moderate" {
		t.Fatalf("unexpected about rows: %+v", rows)
	}
	if !strings.HasSuffix(rows["audio_config.path"], filepath.Join("config", "audio.yaml")) {
		t.Fatalf("audio config path = %q", rows["audio_config.path"])
	}
}

func TestDesktopHealthIdentifiesAuthenticatedDaemon(t *testing.T) {
	srv, _ := newTestServer(t)
	challenge := strings.Repeat("ab", 32)
	resp, err := http.Get(srv.URL + "/desktop/health?challenge=" + challenge)
	if err != nil {
		t.Fatal(err)
	}
	payload := decodeJSON[desktopHealthResponse](t, resp)
	mac := hmac.New(sha256.New, []byte(testToken))
	_, _ = mac.Write([]byte(challenge))
	if payload.Service != "puddingd" || payload.ProtocolVersion != daemonProtocolVersion || payload.Proof != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("unexpected desktop health: %+v", payload)
	}

	resp, err = http.Get(srv.URL + "/desktop/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("health without challenge status = %d, want 400", resp.StatusCode)
	}
}

func TestAudioConfigAPI(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	type audioPayload struct {
		Path   string             `json:"path"`
		Config config.AudioConfig `json:"config"`
	}

	resp := req(t, http.MethodGet, srv.URL+"/settings/audio", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[audioPayload](t, resp)
	if !strings.HasSuffix(payload.Path, filepath.Join("config", "audio.yaml")) {
		t.Fatalf("path = %q", payload.Path)
	}
	if payload.Config.ASR.Language != "zh" || !payload.Config.AECEnabled() || !payload.Config.NSEnabled() || payload.Config.NS.Level != "moderate" {
		t.Fatalf("unexpected initial audio config: %+v", payload.Config)
	}

	useITN := true
	next := payload.Config
	next.ASR.Language = "en"
	next.ASR.UseInverseTextNormalization = &useITN
	next.ASR.VAD.Threshold = 0.5
	next.ASR.VAD.PrerollMillis = 650
	next.ASR.VAD.MinEnergy = 0.018
	next.ASR.VAD.MinSpeechMillis = 160
	next.NS.Level = "high"
	resp = req(t, http.MethodPut, srv.URL+"/settings/audio", next)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	updated := decodeJSON[audioPayload](t, resp)
	if updated.Config.ASR.Language != "en" || !updated.Config.ASRUseITN() || updated.Config.ASR.VAD.Threshold != 0.5 || updated.Config.ASR.VAD.PrerollMillis != 650 || updated.Config.NS.Level != "high" {
		t.Fatalf("unexpected updated audio config: %+v", updated.Config)
	}

	resp = req(t, http.MethodGet, srv.URL+"/settings/audio", nil)
	defer resp.Body.Close()
	reloaded := decodeJSON[audioPayload](t, resp)
	if reloaded.Config.ASR.Language != "en" || reloaded.Config.NS.Level != "high" || reloaded.Config.ASR.VAD != next.ASR.VAD {
		t.Fatalf("audio config was not persisted: %+v", reloaded.Config)
	}
}

func TestSettingsPluginPreviewAPI(t *testing.T) {
	srv, _, cfg := newConfigTestServer(t)
	type settingsPayload struct {
		Settings map[string]string `json:"settings"`
	}

	initial := decodeJSON[settingsPayload](t, req(t, http.MethodGet, srv.URL+"/settings", nil))
	if initial.Settings[config.SettingShowPluginPreviewVersions] != "false" {
		t.Fatalf("initial preview setting = %q", initial.Settings[config.SettingShowPluginPreviewVersions])
	}

	resp := req(t, http.MethodPut, srv.URL+"/settings", map[string]string{
		config.SettingCompactTailInputTurns:     "3",
		config.SettingShowPluginPreviewVersions: "true",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT status = %d", resp.StatusCode)
	}

	updated := decodeJSON[settingsPayload](t, req(t, http.MethodGet, srv.URL+"/settings", nil))
	if updated.Settings[config.SettingShowPluginPreviewVersions] != "true" ||
		updated.Settings[config.SettingCompactTailInputTurns] != "3" ||
		updated.Settings[config.SettingShowReasoning] != "true" {
		t.Fatalf("unexpected updated settings: %+v", updated.Settings)
	}

	resp = req(t, http.MethodPut, srv.URL+"/settings", map[string]string{
		config.SettingShowPluginPreviewVersions: "not-a-bool",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid preview setting status = %d", resp.StatusCode)
	}
	persisted, err := cfg.Settings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if persisted[config.SettingShowPluginPreviewVersions] != "true" {
		t.Fatalf("invalid update changed preview setting: %+v", persisted)
	}
	resp = req(t, http.MethodPut, srv.URL+"/settings", map[string]string{"show_widget_preview_versions": "true"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("widget preview PUT status = %d", resp.StatusCode)
	}
	updated = decodeJSON[settingsPayload](t, req(t, http.MethodGet, srv.URL+"/settings", nil))
	if updated.Settings["show_widget_preview_versions"] != "true" || updated.Settings["show_plugin_preview_versions"] != "true" {
		t.Fatal(updated.Settings)
	}
	resp = req(t, http.MethodPut, srv.URL+"/settings", map[string]string{"show_app_preview_versions": "true"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("obsolete frontend key status = %d", resp.StatusCode)
	}
}

func TestSettingsResetAPIs(t *testing.T) {
	srv, _, cfg := newConfigTestServer(t)
	ctx := context.Background()
	if err := cfg.SetSettings(ctx, map[string]string{
		config.SettingCompactTailInputTurns:     "9",
		config.SettingShowReasoning:             "false",
		config.SettingShowPluginPreviewVersions: "true",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.SetUserPrompt(ctx, "keep this prompt"); err != nil {
		t.Fatal(err)
	}
	audio, err := cfg.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	audio.ASR.Language = "en"
	audio.ASR.VAD.Threshold = 0.42
	if _, err := cfg.SetAudio(ctx, audio); err != nil {
		t.Fatal(err)
	}

	type settingsPayload struct {
		Settings map[string]string `json:"settings"`
	}
	resp := req(t, http.MethodDelete, srv.URL+"/settings", nil)
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("DELETE /settings status = %d", resp.StatusCode)
	}
	resetSettings := decodeJSON[settingsPayload](t, resp).Settings
	if resetSettings[config.SettingCompactTailInputTurns] != "2" ||
		resetSettings[config.SettingCompactAutoThresholdPercent] != "80" ||
		resetSettings[config.SettingShowReasoning] != "true" ||
		resetSettings[config.SettingShowPluginPreviewVersions] != "false" {
		t.Fatalf("unexpected reset settings: %+v", resetSettings)
	}
	reloadedSettings := decodeJSON[settingsPayload](t, req(t, http.MethodGet, srv.URL+"/settings", nil)).Settings
	if !reflect.DeepEqual(reloadedSettings, resetSettings) {
		t.Fatalf("GET /settings differs after reset: reset=%+v reloaded=%+v", resetSettings, reloadedSettings)
	}
	prompt, err := cfg.UserPrompt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !prompt.Exists || prompt.Content != "keep this prompt" {
		t.Fatalf("DELETE /settings must preserve pudding.md: %+v", prompt)
	}
	persistedAudio, err := cfg.Audio(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if persistedAudio.ASR.Language != "en" || persistedAudio.ASR.VAD.Threshold != 0.42 {
		t.Fatalf("DELETE /settings must preserve audio.yaml: %+v", persistedAudio.ASR)
	}

	if err := cfg.SetSettings(ctx, map[string]string{config.SettingCompactTailInputTurns: "7"}); err != nil {
		t.Fatal(err)
	}
	type audioPayload struct {
		Path   string             `json:"path"`
		Config config.AudioConfig `json:"config"`
	}
	resp = req(t, http.MethodDelete, srv.URL+"/settings/audio", nil)
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("DELETE /settings/audio status = %d", resp.StatusCode)
	}
	resetAudio := decodeJSON[audioPayload](t, resp)
	if !strings.HasSuffix(resetAudio.Path, filepath.Join("config", "audio.yaml")) {
		t.Fatalf("audio config path = %q", resetAudio.Path)
	}
	wantAudio := config.DefaultAudioConfig()
	if !reflect.DeepEqual(resetAudio.Config, wantAudio) {
		t.Fatalf("unexpected reset audio:\n got: %+v\nwant: %+v", resetAudio.Config, wantAudio)
	}
	reloadedAudio := decodeJSON[audioPayload](t, req(t, http.MethodGet, srv.URL+"/settings/audio", nil))
	if !reflect.DeepEqual(reloadedAudio.Config, wantAudio) {
		t.Fatalf("GET /settings/audio differs after reset:\n got: %+v\nwant: %+v", reloadedAudio.Config, wantAudio)
	}
	persistedSettings, err := cfg.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if persistedSettings[config.SettingCompactTailInputTurns] != "7" {
		t.Fatalf("DELETE /settings/audio must preserve settings.yaml: %+v", persistedSettings)
	}
}

func TestSettingsResetRestoresDefaults(t *testing.T) {
	srv, _ := newTestServer(t)
	defaults := decodeJSON[map[string]map[string]string](t, req(t, http.MethodGet, srv.URL+"/settings", nil))["settings"]
	changed := map[string]string{config.SettingShowReasoning: "false"}
	if defaults[config.SettingShowReasoning] == "false" {
		changed[config.SettingShowReasoning] = "true"
	}
	resp := req(t, http.MethodPut, srv.URL+"/settings", changed)
	resp.Body.Close()
	current := decodeJSON[map[string]map[string]string](t, req(t, http.MethodGet, srv.URL+"/settings", nil))["settings"]
	if resp.StatusCode != http.StatusNoContent || current[config.SettingShowReasoning] != changed[config.SettingShowReasoning] {
		t.Fatalf("PUT /settings status = %d, settings = %+v", resp.StatusCode, current)
	}
	reset := decodeJSON[map[string]map[string]string](t, req(t, http.MethodDelete, srv.URL+"/settings", nil))["settings"]
	if !reflect.DeepEqual(reset, defaults) {
		t.Fatalf("reset settings = %+v, want defaults %+v", reset, defaults)
	}
	resp = req(t, http.MethodDelete, srv.URL+"/settings/audio", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /settings/audio status = %d, want 200", resp.StatusCode)
	}
}

func writeOAuthTestPlugins(t *testing.T, homeDir string) {
	t.Helper()
	plugins := map[string]string{
		"github": `
id: github
name: GitHub
auth:
  required: true
  methods:
    - id: github-app
      type: oauth2
      provider: github
      label: GitHub App
      default: true
    - id: github-pat
      type: bearer
      label: Personal access token
endpoints:
  github_rest:
    kind: rest
    url: https://api.github.com
  github_graphql:
    kind: graphql
    url: https://api.github.com/graphql
`,
		"gmail": `
id: gmail
name: Gmail
auth:
  required: true
  methods:
    - id: google-oauth
      type: oauth2
      provider: gmail
      label: Google OAuth
      default: true
endpoints:
  gmail_rest:
    kind: rest
    url: https://gmail.googleapis.com/gmail/v1
`,
		"gitlab": `
id: gitlab
name: GitLab
auth:
  required: true
  methods:
    - id: gitlab-token
      type: bearer
      label: Personal access token
endpoints:
  gitlab_rest:
    kind: rest
    url: https://gitlab.com/api/v4
    url_config:
      label: GitLab address
      placeholder: https://gitlab.example.com/api/v4
`,
		"unicorn": `
id: unicorn
name: Unicorn
auth:
  required: true
  methods:
    - id: unicorn-header
      type: header
      header: X-Token
      label: Custom header
connection:
  fields:
    - id: hotelCode
      label: 酒店代码
      required: true
      inject:
        - target: query
          methods: [GET, DELETE]
        - target: body
          methods: [POST, PUT, PATCH]
endpoints:
  unicorn_rest:
    kind: rest
    url: https://test-unicorn-uiserver-server.lumous.cn
`,
		"local-config": `
id: local-config
name: Local Config
connection:
  fields:
    - id: apiKey
      label: API Key
      required: true
      secret: true
      inject:
        - target: env
          name: LOCAL_CONFIG_API_KEY
endpoints:
  local_mcp:
    kind: mcp
    transport: stdio
    command: local-config-mcp
`,
	}
	for id, body := range plugins {
		dir := filepath.Join(homeDir, "plugins", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, appsvc.PluginFileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGitHubAppOAuthSupportsMultipleConnections(t *testing.T) {
	var clientState, challenge string
	redeemAccessToken := "github-user-token"
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		switch r.URL.Path {
		case "/oauth/start":
			if body["provider"] != "github" || body["client"] != "desktop" || body["flow"] != "install" {
				t.Fatalf("unexpected start body: %+v", body)
			}
			clientState, challenge = body["client_state"], body["challenge"]
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"authorization_url":"https://github.com/login/oauth/authorize?client_id=github-app"}`))
		case "/oauth/redeem":
			verifier := body["verifier"]
			sum := sha256.Sum256([]byte(verifier))
			if body["ticket"] != "transaction.secret" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
				t.Fatalf("unexpected redemption body: %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": redeemAccessToken, "refresh_token": "github-refresh-token", "token_type": "bearer",
				"expires_in": int64(28800), "refresh_token_expires_in": int64(15811200),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(broker.Close)

	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accessToken := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if accessToken != "github-user-token" && accessToken != "github-user-token-2" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			if accessToken == "github-user-token-2" {
				_, _ = w.Write([]byte(`{"id":43,"login":"hubot","name":"Hubot","avatar_url":"https://avatars.example/43"}`))
			} else {
				_, _ = w.Write([]byte(`{"id":42,"login":"octocat","name":"The Octocat","avatar_url":"https://avatars.example/42"}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(github.Close)

	srv, _, cfg := newGitHubAppTestServer(t, broker, github)
	resp := req(t, http.MethodPost, srv.URL+"/plugin-oauth/start", map[string]string{"pluginID": "github"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var payload struct {
		AuthorizationURL string `json:"authorizationURL"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(payload.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "github.com" || u.Path != "/login/oauth/authorize" {
		t.Fatalf("unexpected auth url: %s", payload.AuthorizationURL)
	}
	if u.Query().Get("client_id") != "github-app" || clientState == "" || challenge == "" {
		t.Fatalf("missing GitHub App OAuth values: url=%s state=%q challenge=%q", payload.AuthorizationURL, clientState, challenge)
	}

	resp = req(t, http.MethodPost, srv.URL+"/plugin-oauth/complete", map[string]string{
		"provider": "github",
		"ticket":   "transaction.secret",
		"state":    clientState,
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("complete status = %d body=%s", resp.StatusCode, body)
	}
	connectionView := decodeJSON[appsvc.ConnectionView](t, resp)
	if connectionView.ID != "github-main" || connectionView.Account == nil || connectionView.Account.ID != "42" || connectionView.Account.Login != "octocat" || connectionView.ReauthorizationRequired {
		t.Fatalf("unexpected connection view: %+v", connectionView)
	}
	connection, err := cfg.GetPluginConnection(context.Background(), connectionView.ID)
	if err != nil {
		t.Fatal(err)
	}
	if connection.Auth.MethodID != appsvc.GitHubAppAuthMethodID || connection.Auth.Variant != appsvc.GitHubAppAuthVariant || connection.Auth.AccessToken != "github-user-token" || connection.Auth.RefreshToken != "github-refresh-token" {
		t.Fatalf("unexpected stored connection: %+v", connection)
	}

	resp = req(t, http.MethodPost, srv.URL+"/plugin-oauth/start", map[string]string{"pluginID": "github"})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("second start status = %d", resp.StatusCode)
	}
	_ = decodeJSON[struct {
		AuthorizationURL string `json:"authorizationURL"`
	}](t, resp)
	resp = req(t, http.MethodPost, srv.URL+"/plugin-oauth/complete", map[string]string{
		"provider": "github", "ticket": "transaction.secret", "state": clientState,
	})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("second complete status = %d", resp.StatusCode)
	}
	secondView := decodeJSON[appsvc.ConnectionView](t, resp)
	connections, err := cfg.ListPluginConnections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if secondView.ID != "github-main" || len(connections) != 1 {
		t.Fatalf("same account should reuse connection: view=%+v connections=%+v", secondView, connections)
	}

	redeemAccessToken = "github-user-token-2"
	resp = req(t, http.MethodPost, srv.URL+"/plugin-oauth/start", map[string]string{"pluginID": "github"})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("different account start status = %d", resp.StatusCode)
	}
	_ = decodeJSON[struct {
		AuthorizationURL string `json:"authorizationURL"`
	}](t, resp)
	resp = req(t, http.MethodPost, srv.URL+"/plugin-oauth/complete", map[string]string{
		"provider": "github", "ticket": "transaction.secret", "state": clientState,
	})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("different account complete status = %d", resp.StatusCode)
	}
	thirdView := decodeJSON[appsvc.ConnectionView](t, resp)
	connections, err = cfg.ListPluginConnections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if thirdView.ID != "github-2" || thirdView.Account == nil || thirdView.Account.ID != "43" || len(connections) != 2 {
		t.Fatalf("different account should create another connection: view=%+v connections=%+v", thirdView, connections)
	}

	resp = req(t, http.MethodPut, srv.URL+"/plugin-connections/github-main", map[string]string{
		"pluginID":     "github",
		"name":         "Work GitHub",
		"authMethodID": "github-app",
		"authType":     "oauth2",
	})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("rename GitHub App status = %d", resp.StatusCode)
	}
	renamedView := decodeJSON[appsvc.ConnectionView](t, resp)
	if renamedView.Name != "Work GitHub" || renamedView.Account == nil || renamedView.Account.Login != "octocat" || renamedView.AuthVariant != appsvc.GitHubAppAuthVariant || renamedView.ReauthorizationRequired {
		t.Fatalf("renamed GitHub App lost identity: %+v", renamedView)
	}

}

func TestStartGitHubAppOAuthUsesDevelopmentClient(t *testing.T) {
	t.Setenv("PUDDING_OAUTH_RETURN_SCHEME", "pudding-dev")
	client := ""
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		client = body["client"]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"authorization_url":"https://github.com/login/oauth/authorize"}`))
	}))
	t.Cleanup(broker.Close)
	github := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(github.Close)
	srv, _, _ := newGitHubAppTestServer(t, broker, github)

	resp := req(t, http.MethodPost, srv.URL+"/plugin-oauth/start", map[string]string{"pluginID": "github"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || client != "desktop_dev" {
		t.Fatalf("status=%d client=%q", resp.StatusCode, client)
	}
}

func TestPutPluginConnectionSupportsGitHubPAT(t *testing.T) {
	accountRequests := 0
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accountRequests++
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer ghp_test" {
			t.Fatalf("unexpected GitHub request: path=%s authorization=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":42,"login":"octocat","name":"The Octocat","avatar_url":"https://avatars.example/42","type":"User"}`))
	}))
	t.Cleanup(github.Close)
	srv, _, _ := newConfigTestServerWithGitHub(t, githubapp.New(github.URL, github.Client()))
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/github-pat", map[string]string{
		"pluginID":     "github",
		"name":         "GitHub PAT",
		"authMethodID": "github-pat",
		"authType":     "bearer",
		"token":        "ghp_test",
	})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[appsvc.ConnectionView](t, resp)
	if payload.AuthMethodID != appsvc.GitHubPATAuthMethodID || payload.AuthType != "bearer" || !payload.TokenSet || payload.Account == nil || payload.Account.Login != "octocat" || payload.Account.Type != "User" {
		t.Fatalf("unexpected connection view: %+v", payload)
	}

	resp = req(t, http.MethodPut, srv.URL+"/plugin-connections/github-pat", map[string]string{
		"pluginID":     "github",
		"name":         "Renamed connection",
		"authMethodID": "github-pat",
		"authType":     "bearer",
		"token":        "ghp_test",
	})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("rename status = %d", resp.StatusCode)
	}
	payload = decodeJSON[appsvc.ConnectionView](t, resp)
	if payload.Name != "Renamed connection" || payload.Account == nil || payload.Account.Login != "octocat" || accountRequests != 1 {
		t.Fatalf("renamed connection lost identity: payload=%+v accountRequests=%d", payload, accountRequests)
	}
}

func TestPutPluginConnectionRejectsEmptyGitHubPAT(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/github-pat", map[string]string{
		"pluginID":     "github",
		"name":         "GitHub PAT",
		"authMethodID": "github-pat",
		"authType":     "bearer",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestPutPluginConnectionRejectsInvalidHeaderAuth(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/unicorn-main", map[string]any{
		"pluginID":     "unicorn",
		"name":         "Unicorn",
		"authMethodID": "unicorn-header",
		"authType":     "header",
		"header":       "Host",
		"token":        "secret",
		"fields":       map[string]string{"hotelCode": "H001"},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestPutPluginConnectionRejectsInvalidAuthValue(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/github-pat", map[string]string{
		"pluginID":     "github",
		"name":         "GitHub PAT",
		"authMethodID": "github-pat",
		"authType":     "bearer",
		"token":        "ghp_test\r\nX-Injected: true",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestNormalizePluginConnectionFieldsRejectsUnsafeInjectionValues(t *testing.T) {
	tests := []struct {
		name   string
		target string
		value  string
	}{
		{name: "header newline", target: "header", value: "value\r\nX-Injected: true"},
		{name: "env NUL", target: "env", value: "value\x00suffix"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := normalizePluginConnectionFields(&appsvc.ConnectionConfig{Fields: []appsvc.ConnectionField{{
				ID: "credential",
				Inject: []appsvc.ConnectionFieldInject{{
					Target: tt.target,
					Name:   "X-Credential",
				}},
			}}}, map[string]string{"credential": tt.value}, nil)
			if err == nil {
				t.Fatal("unsafe connection value should be rejected")
			}
		})
	}
}

func TestPutPluginConnectionStoresConnectionFields(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/unicorn-main", map[string]any{
		"pluginID":     "unicorn",
		"name":         "麒麟",
		"authMethodID": "unicorn-header",
		"authType":     "header",
		"token":        "secret",
		"fields": map[string]string{
			"hotelCode": "H001",
		},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[appsvc.ConnectionView](t, resp)
	if payload.ID != "unicorn-main" || !payload.TokenSet {
		t.Fatalf("unexpected connection view: %+v", payload)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-connections/unicorn-main", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d", resp.StatusCode)
	}
	detail := decodeJSON[appsvc.ConnectionDetailView](t, resp)
	if detail.Fields["hotelCode"] != "H001" {
		t.Fatalf("connection fields not stored: %+v", detail.Fields)
	}
}

func TestPutPluginConnectionStoresConfigurableEndpointURLs(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/gitlab-token", map[string]any{
		"pluginID":     "gitlab",
		"name":         "Self-managed GitLab",
		"authMethodID": "gitlab-token",
		"authType":     "bearer",
		"token":        "glpat_test",
		"endpointURLs": map[string]string{
			"gitlab_rest": "https://gitlab.example.com/api/v4/",
		},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-connections/gitlab-token", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d", resp.StatusCode)
	}
	detail := decodeJSON[appsvc.ConnectionDetailView](t, resp)
	if detail.EndpointURLs["gitlab_rest"] != "https://gitlab.example.com/api/v4" {
		t.Fatalf("connection endpoint URLs not stored: %+v", detail.EndpointURLs)
	}
}

func TestPutPluginConnectionRejectsInvalidEndpointURLs(t *testing.T) {
	tests := []struct {
		name         string
		pluginID     string
		authMethodID string
		endpointURLs map[string]string
	}{
		{name: "unknown endpoint", pluginID: "gitlab", authMethodID: "gitlab-token", endpointURLs: map[string]string{"missing": "https://example.com"}},
		{name: "mcp endpoint", pluginID: "local-config", endpointURLs: map[string]string{"local_mcp": "https://example.com/mcp"}},
		{name: "fixed endpoint", pluginID: "github", authMethodID: "github-pat", endpointURLs: map[string]string{"github_rest": "https://github.example.com/api/v3"}},
		{name: "invalid URL", pluginID: "gitlab", authMethodID: "gitlab-token", endpointURLs: map[string]string{"gitlab_rest": "file:///tmp/gitlab"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _, _ := newConfigTestServer(t)
			body := map[string]any{
				"pluginID":     tt.pluginID,
				"name":         "Test",
				"authMethodID": tt.authMethodID,
				"authType":     "bearer",
				"token":        "test-token",
				"endpointURLs": tt.endpointURLs,
			}
			if tt.name == "mcp endpoint" {
				body = map[string]any{
					"pluginID":     "local-config",
					"name":         "Test",
					"fields":       map[string]string{"apiKey": "secret"},
					"endpointURLs": tt.endpointURLs,
				}
			}
			resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/test", body)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

func TestPutPluginConnectionPreservesEndpointURLsWhenOmitted(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/gitlab-token", map[string]any{
		"pluginID":     "gitlab",
		"name":         "Self-managed GitLab",
		"authMethodID": "gitlab-token",
		"authType":     "bearer",
		"token":        "glpat_test",
		"endpointURLs": map[string]string{"gitlab_rest": "https://gitlab.example.com/api/v4"},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create status = %d", resp.StatusCode)
	}

	resp = req(t, http.MethodPut, srv.URL+"/plugin-connections/gitlab-token", map[string]any{
		"pluginID":     "gitlab",
		"name":         "Renamed",
		"authMethodID": "gitlab-token",
		"authType":     "bearer",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d", resp.StatusCode)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-connections/gitlab-token", nil)
	defer resp.Body.Close()
	detail := decodeJSON[appsvc.ConnectionDetailView](t, resp)
	if detail.EndpointURLs["gitlab_rest"] != "https://gitlab.example.com/api/v4" {
		t.Fatalf("endpoint URL was cleared: %+v", detail.EndpointURLs)
	}

	resp = req(t, http.MethodPut, srv.URL+"/plugin-connections/gitlab-token", map[string]any{
		"pluginID":     "gitlab",
		"name":         "GitLab",
		"authMethodID": "gitlab-token",
		"authType":     "bearer",
		"endpointURLs": map[string]string{},
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clear status = %d", resp.StatusCode)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-connections/gitlab-token", nil)
	defer resp.Body.Close()
	detail = decodeJSON[appsvc.ConnectionDetailView](t, resp)
	if len(detail.EndpointURLs) != 0 {
		t.Fatalf("endpoint URLs not cleared: %+v", detail.EndpointURLs)
	}
}

func TestPutPluginConnectionStoresFieldsWithoutAuth(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/local-config-main", map[string]any{
		"pluginID": "local-config",
		"name":     "Local Config",
		"fields": map[string]string{
			"apiKey": "secret",
		},
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[appsvc.ConnectionView](t, resp)
	if payload.ID != "local-config-main" || payload.AuthType != appsvc.AuthTypeNone || payload.TokenSet {
		t.Fatalf("unexpected connection view: %+v", payload)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-connections/local-config-main", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d", resp.StatusCode)
	}
	detail := decodeJSON[appsvc.ConnectionDetailView](t, resp)
	if detail.Fields["apiKey"] != "" || !detail.SecretFieldsSet["apiKey"] {
		t.Fatal("secret field must return only configured state")
	}
}

func TestPutPluginConnectionRequiresConnectionFields(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/unicorn-main", map[string]string{
		"pluginID":     "unicorn",
		"name":         "麒麟",
		"authMethodID": "unicorn-header",
		"authType":     "header",
		"token":        "secret",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestPutPluginConnectionPreservesLegacyBearerByType(t *testing.T) {
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer ghp_old" {
			t.Fatalf("unexpected GitHub request: path=%s authorization=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":44,"login":"legacy-user","type":"User"}`))
	}))
	t.Cleanup(github.Close)
	srv, _, cfg := newConfigTestServerWithGitHub(t, githubapp.New(github.URL, github.Client()))
	if err := cfg.PutPluginConnection(context.Background(), &appsvc.Connection{
		ID:       "github-legacy",
		Name:     "Legacy GitHub",
		PluginID: "github",
		Auth:     appsvc.Auth{Type: "bearer", Token: "ghp_old"},
	}); err != nil {
		t.Fatal(err)
	}
	resp := req(t, http.MethodPut, srv.URL+"/plugin-connections/github-legacy", map[string]string{
		"pluginID":     "github",
		"name":         "GitHub PAT",
		"authMethodID": "github-pat",
		"authType":     "bearer",
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[appsvc.ConnectionView](t, resp)
	if payload.AuthMethodID != "github-pat" || payload.AuthType != "bearer" || !payload.TokenSet || payload.Account == nil || payload.Account.Login != "legacy-user" {
		t.Fatalf("unexpected connection view: %+v", payload)
	}
}

func TestStudioMountsAPIIsSessionScopedAndItemsAreGlobal(t *testing.T) {
	srv, ms := newTestServer(t)
	for _, id := range []string{"sess_left", "sess_right"} {
		if err := ms.CreateSession(context.Background(), &store.Session{ID: id, Provider: "mock", Model: "m"}); err != nil {
			t.Fatal(err)
		}
	}

	item, err := seedStudioMount(ms, "sess_left", "canvas_api", "Left")
	if err != nil {
		t.Fatal(err)
	}
	var resp *http.Response

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_right/studio/mounts", nil)
	list := decodeJSON[struct {
		Items []store.StudioMount `json:"items"`
	}](t, resp)
	resp.Body.Close()
	if len(list.Items) != 0 {
		t.Fatalf("right session should not see left item: %+v", list.Items)
	}

	resp = req(t, http.MethodPatch, srv.URL+"/sessions/sess_right/studio/mounts/canvas_api", map[string]any{"window": map[string]any{"z": 2}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-session patch status = %d", resp.StatusCode)
	}

	resp = req(t, http.MethodGet, srv.URL+"/studio/items", nil)
	resources := decodeJSON[struct {
		Items []store.StudioItem `json:"items"`
	}](t, resp)
	resp.Body.Close()
	if len(resources.Items) != 1 || resources.Items[0].ID != item.ItemID {
		t.Fatalf("missing canonical widget: %+v", resources)
	}
	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_right/studio/items/"+item.ItemID+"/open", nil)
	right := decodeJSON[store.StudioMount](t, resp)
	resp.Body.Close()
	if right.ItemID != item.ItemID || right.Revision != item.Revision {
		t.Fatal("open copied content")
	}
	for _, method := range []string{"POST", "PUT", "PATCH"} {
		endpoint := "/sessions/sess_left/studio/mounts"
		if method != "POST" {
			endpoint += "/canvas_api"
		}
		response := req(t, method, srv.URL+endpoint, map[string]any{"kind": "markdown", "item": map[string]any{"content": "no"}})
		response.Body.Close()
		if response.StatusCode != 404 {
			t.Fatalf("legacy write remains: %s %d", method, response.StatusCode)
		}
	}

	for _, path := range []string{"/workbenches", "/sessions/sess_left/canvas/saved", "/sessions/sess_left/canvas/items/canvas_api/save"} {
		resp = req(t, http.MethodPost, srv.URL+path, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("old API remains: %s %d", path, resp.StatusCode)
		}
	}
}

func TestDesktopSaveFileWritesDownload(t *testing.T) {
	downloads := t.TempDir()
	t.Setenv("PUDDING_DESKTOP_DOWNLOADS_DIR", downloads)
	srv, _ := newTestServer(t)

	resp := req(t, http.MethodPost, srv.URL+"/desktop/save-file", map[string]string{
		"filename": `测试/bad:name.csv`,
		"mime":     "text/csv;charset=utf-8",
		"data":     base64.StdEncoding.EncodeToString([]byte("a,b\n1,2\n")),
	})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[struct {
		OK       bool   `json:"ok"`
		Path     string `json:"path"`
		Filename string `json:"filename"`
	}](t, resp)
	if !payload.OK || payload.Path == "" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if got := filepath.Dir(payload.Path); got != downloads {
		t.Fatalf("dir = %q, want %q", got, downloads)
	}
	if strings.ContainsAny(payload.Filename, `\/:*?"<>|`) {
		t.Fatalf("filename was not sanitized: %q", payload.Filename)
	}
	data, err := os.ReadFile(payload.Path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "a,b\n1,2\n"; got != want {
		t.Fatalf("file content = %q, want %q", got, want)
	}
}

func TestStartGmailPluginOAuth(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodPost, srv.URL+"/plugin-oauth/start", map[string]string{"pluginID": "gmail"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	payload := decodeJSON[struct {
		AuthorizationURL string `json:"authorizationURL"`
	}](t, resp)
	u, err := url.Parse(payload.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "accounts.google.com" || u.Path != "/o/oauth2/v2/auth" {
		t.Fatalf("unexpected auth url: %s", payload.AuthorizationURL)
	}
	q := u.Query()
	if got, want := q.Get("client_id"), "226317408426-s2jpl76do0qegl9vesjn1osrkbos1t9o.apps.googleusercontent.com"; got != want {
		t.Fatalf("client_id = %q, want %q", got, want)
	}
	if got, want := q.Get("access_type"), "offline"; got != want {
		t.Fatalf("access_type = %q, want %q", got, want)
	}
	if got, want := q.Get("prompt"), "consent"; got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
	wantScopes := []string{"openid", "email", "profile", "https://www.googleapis.com/auth/gmail.readonly", "https://www.googleapis.com/auth/gmail.send"}
	if got := strings.Fields(q.Get("scope")); !reflect.DeepEqual(got, wantScopes) {
		t.Fatalf("scopes = %q, want %q", got, wantScopes)
	}
}

func TestPluginOAuthCallbackReturnsHTML(t *testing.T) {
	srv, _, _ := newConfigTestServer(t)
	resp := req(t, http.MethodGet, srv.URL+"/oauth/callback/github", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); !strings.Contains(got, "text/html") {
		t.Fatalf("content type = %q", got)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !strings.Contains(got, "<h1>Authorization failed</h1>") || !strings.Contains(got, "Provider is not configured.") {
		t.Fatalf("unexpected body: %q", got)
	}
}

func req(t *testing.T, method, url string, body any) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	r, err := http.NewRequest(method, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestSkillsAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "skills", "test-skill"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", "test-skill", "SKILL.md"), []byte("---\nname: test-skill\ndescription: Test skill.\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "skills", "test-skill", "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", "test-skill", "assets", "icon.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithSkills(skillsvc.NewService(home)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodGet, srv.URL+"/skills", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got := decodeJSON[map[string][]map[string]any](t, resp)
	var foundUser bool
	for _, item := range got["skills"] {
		if item["id"] == "skill-creator" || item["id"] == "plugin-creator" {
			t.Fatalf("App-owned Skill leaked through global Skills API: %+v", item)
		}
		if item["id"] == "test-skill" {
			if item["scope"] != "global" || item["source"] != "user" || item["system"] != false || item["iconPath"] != "test-skill/assets/icon.svg" {
				t.Fatalf("unexpected test-skill view: %+v", item)
			}
			foundUser = true
		}
	}
	if !foundUser {
		t.Fatalf("expected user skill, got: %+v", got)
	}
}

func TestPluginAssetAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "plugins", "github", "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "plugins", "github", "assets", "icon.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodGet, srv.URL+"/plugin-assets/github/assets/icon.svg?token="+testToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/svg+xml" {
		t.Fatalf("unexpected content type: %s", got)
	}
}

func TestInstallPluginRejectsOversizedPackage(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	homeDir := t.TempDir()
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(homeDir, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodPost, srv.URL+"/plugins/install", map[string]string{
		"packageJSON": strings.Repeat("x", appsvc.MaxPackageJSONBytes+1),
	})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413, got %d", resp.StatusCode)
	}
}

func TestPluginSkillAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins", "github")
	skillDir := filepath.Join(pluginDir, "skills", "issues")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(`id: github
name: GitHub
skills:
  - skills/issues/SKILL.md
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: github-issues\ndescription: Read issues.\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodGet, srv.URL+"/plugin-skills/github/skills/issues/SKILL.md", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got := decodeJSON[map[string]any](t, resp)
	if got["name"] != "github-issues" || !strings.Contains(got["content"].(string), "Body") {
		t.Fatalf("unexpected app skill detail: %+v", got)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-skills/github/plugin.yaml", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
}

func TestPluginMCPStatusAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	writeMCPStatusTestPlugin(t, home)
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodGet, srv.URL+"/plugins/sequential-thinking/mcp", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got := decodeJSON[map[string]any](t, resp)
	if got["pluginID"] != "sequential-thinking" {
		t.Fatalf("unexpected app id: %+v", got)
	}
	endpoints, _ := got["endpoints"].([]any)
	if len(endpoints) != 1 {
		t.Fatalf("unexpected endpoints: %+v", got)
	}
	endpoint, _ := endpoints[0].(map[string]any)
	if endpoint["endpointName"] != "sequential_thinking_mcp" || endpoint["status"] != string(tool.PluginMCPProbeAvailable) {
		t.Fatalf("unexpected endpoint: %+v", endpoint)
	}
	tools, _ := endpoint["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("unexpected tools: %+v", endpoint)
	}
	firstTool, _ := tools[0].(map[string]any)
	if firstTool["name"] != "sequentialthinking" || firstTool["providerName"] == "" {
		t.Fatalf("unexpected tool: %+v", firstTool)
	}
}

func TestPluginMCPOverrideAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	writeMCPStatusTestPlugin(t, home)
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	path := srv.URL + "/plugins/sequential-thinking/mcp-overrides/sequential_thinking_mcp"
	resp := req(t, http.MethodGet, path, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	initial := decodeJSON[map[string]any](t, resp)
	if initial["configured"] != false {
		t.Fatalf("unexpected initial override: %+v", initial)
	}

	resp = req(t, http.MethodPut, path, map[string]any{
		"command": "docker",
		"args":    []string{"run", "--rm", "-i", "mcp/sequential-thinking"},
		"env":     map[string]string{"PUDDING_API_APP_MCP_STDIO_HELPER": "1"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	saved := decodeJSON[map[string]any](t, resp)
	override, _ := saved["override"].(map[string]any)
	if saved["configured"] != true || override["command"] != "docker" {
		t.Fatalf("unexpected saved override: %+v", saved)
	}
	resp = req(t, http.MethodGet, srv.URL+"/plugins/sequential-thinking/mcp", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	status := decodeJSON[map[string]any](t, resp)
	endpoints, _ := status["endpoints"].([]any)
	if len(endpoints) != 1 {
		t.Fatalf("unexpected endpoints: %+v", status)
	}
	endpointStatus, _ := endpoints[0].(map[string]any)
	if endpointStatus["configured"] != true {
		t.Fatalf("expected configured mcp endpoint, got %+v", endpointStatus)
	}

	resp = req(t, http.MethodGet, path, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got := decodeJSON[map[string]any](t, resp)
	override, _ = got["override"].(map[string]any)
	if got["configured"] != true || override["command"] != "docker" {
		t.Fatalf("unexpected stored override: %+v", got)
	}

	resp = req(t, http.MethodDelete, path, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	resp = req(t, http.MethodGet, path, nil)
	got = decodeJSON[map[string]any](t, resp)
	if got["configured"] != false {
		t.Fatalf("unexpected override after delete: %+v", got)
	}
}

func TestMCPPluginConfigAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	configJSON := fmt.Sprintf(`{"mcpServers":{"Local tools":{"command":%q,"args":["-test.run=TestAPIPluginMCPStdioHelper","--"],"env":{"PUDDING_API_APP_MCP_STDIO_HELPER":"1","TOKEN":"secret"}}}}`, os.Args[0])
	resp := req(t, http.MethodPost, srv.URL+"/plugins/mcp", map[string]string{"configJSON": configJSON, "name": "My local tools"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import status = %d", resp.StatusCode)
	}
	imported := decodeJSON[struct {
		Plugins []appsvc.Definition `json:"plugins"`
	}](t, resp)
	if len(imported.Plugins) != 1 || imported.Plugins[0].Name != "My local tools" || imported.Plugins[0].Kind != appsvc.KindMCP || imported.Plugins[0].RequiredMode != "code" {
		t.Fatalf("unexpected imported Apps: %+v", imported.Plugins)
	}
	id := imported.Plugins[0].ID
	resp = req(t, http.MethodGet, srv.URL+"/plugins/"+id+"/mcp", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("MCP status = %d", resp.StatusCode)
	}
	status := decodeJSON[pluginMCPStatusView](t, resp)
	if len(status.Endpoints) != 1 || status.Endpoints[0].Status != tool.PluginMCPProbeAvailable || len(status.Endpoints[0].Tools) != 1 {
		t.Fatalf("imported MCP App should be connectionless and available: %+v", status)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugins/"+id+"/mcp-config", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get config status = %d", resp.StatusCode)
	}
	config := decodeJSON[map[string]string](t, resp)
	if !strings.Contains(config["configJSON"], `"TOKEN": "secret"`) {
		t.Fatalf("unexpected config JSON: %s", config["configJSON"])
	}

	updatedJSON := `{"mcpServers":{"Remote tools":{"url":"https://example.test/mcp"}}}`
	resp = req(t, http.MethodPut, srv.URL+"/plugins/"+id+"/mcp-config", map[string]string{"configJSON": updatedJSON, "name": "Renamed MCP"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d", resp.StatusCode)
	}
	updated := decodeJSON[appsvc.Definition](t, resp)
	if updated.ID != id || updated.Name != "Renamed MCP" || updated.RequiredMode != "work" {
		t.Fatalf("unexpected updated App: %+v", updated)
	}
}

func writeMCPStatusTestPlugin(t *testing.T, home string) {
	t.Helper()
	pluginDir := filepath.Join(home, "plugins", "sequential-thinking")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`id: sequential-thinking
name: Sequential Thinking
auth:
  required: false
endpoints:
  sequential_thinking_mcp:
    kind: mcp
    transport: stdio
    command: %q
    args: ["-test.run=TestAPIPluginMCPStdioHelper", "--"]
    env:
      PUDDING_API_APP_MCP_STDIO_HELPER: "1"
`, os.Args[0])
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAPIPluginMCPStdioHelper(t *testing.T) {
	if os.Getenv("PUDDING_API_APP_MCP_STDIO_HELPER") != "1" {
		return
	}
	dec := json.NewDecoder(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     string `json:"id"`
			Method string `json:"method"`
		}
		if err := dec.Decode(&req); err != nil {
			return
		}
		if req.ID == "" {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-06-18",
				"serverInfo":      map[string]any{"name": "api-mcp-test", "version": "1.0"},
				"capabilities":    map[string]any{"tools": map[string]any{}},
			}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{
				"name":        "sequentialthinking",
				"title":       "Sequential Thinking",
				"description": "Break down a problem step by step.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"thought": map[string]any{"type": "string"}}},
			}}}
		default:
			result = map[string]any{}
		}
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			return
		}
	}
}

func TestDeletePluginAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	pluginDir := filepath.Join(home, "plugins", "github")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte("id: github\nname: GitHub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodDelete, srv.URL+"/plugins/github", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	if _, err := os.Stat(pluginDir); !os.IsNotExist(err) {
		t.Fatalf("app dir should be removed, stat err=%v", err)
	}

	resp = req(t, http.MethodDelete, srv.URL+"/plugins/github", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404, got %d", resp.StatusCode)
	}
}

func TestBuiltinPluginEnablementAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	home := t.TempDir()
	cfg := config.NewManager(home).WithCredentialCipher(credentialtest.Cipher{})
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(ms, hub, registry.Static(mock.New()), cfg)
	srv := httptest.NewServer(New(eng, ms, cfg, hub).WithPlugins(appsvc.NewService(home, cfg)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodPut, srv.URL+"/plugins/browser/enabled", map[string]bool{"enabled": false})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable builtin app: want 200, got %d", resp.StatusCode)
	}
	updated := decodeJSON[appsvc.Definition](t, resp)
	if updated.ID != appsvc.BuiltinBrowserID || updated.Enabled || updated.CanUninstall {
		t.Fatalf("unexpected updated app: %+v", updated)
	}

	enabled, err := cfg.ListPluginEnablement(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if enabled[appsvc.BuiltinBrowserID] {
		t.Fatalf("browser enablement was not persisted: %+v", enabled)
	}

	resp = req(t, http.MethodGet, srv.URL+"/plugin-skills/browser/skills/browser/SKILL.md", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disabled app management skill: want 200, got %d", resp.StatusCode)
	}
	detail := decodeJSON[appsvc.SkillDetail](t, resp)
	if detail.ID != appsvc.BuiltinBrowserID || detail.Content == "" {
		t.Fatalf("unexpected disabled app management skill: %+v", detail)
	}

	resp = req(t, http.MethodDelete, srv.URL+"/plugins/browser", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete builtin app: want 409, got %d", resp.StatusCode)
	}
}

func TestBuiltinPluginToolsHaveDescriptions(t *testing.T) {
	definitions := appsvc.BuiltinDefinitions()
	enrichBuiltinPluginTools(definitions)
	for _, definition := range definitions {
		for _, pluginTool := range definition.Tools {
			if pluginTool.Description == "" {
				t.Errorf("built-in app %q tool %q has no description", definition.ID, pluginTool.Name)
			}
		}
	}
}

func TestDeletePluginRemovesConnections(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	home := t.TempDir()
	cfg := config.NewManager(home).WithCredentialCipher(credentialtest.Cipher{})
	if err := cfg.Prepare(); err != nil {
		t.Fatal(err)
	}
	eng := engine.New(ms, hub, registry.Static(mock.New()), cfg)
	pluginDir := filepath.Join(home, "plugins", "github")
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.yaml"), []byte("id: github\nname: GitHub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.PutPluginConnection(context.Background(), &appsvc.Connection{
		ID:       "github-main",
		Name:     "GitHub Main",
		PluginID: "github",
		Auth:     appsvc.Auth{Type: "bearer", Token: "secret"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetPluginEnabled(context.Background(), "github", false); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(context.Background(), &store.Session{
		ID: "sess_github", Provider: "mock", Model: "mock", LoadedPluginIDs: []string{"github", "other"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(context.Background(), &store.Session{
		ID: "sess_other", Provider: "mock", Model: "mock", LoadedPluginIDs: []string{"other"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.PutPluginConnection(context.Background(), &appsvc.Connection{
		ID:       "other-main",
		Name:     "Other Main",
		PluginID: "other",
		Auth:     appsvc.Auth{Type: "bearer", Token: "secret"},
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, cfg, hub).WithPlugins(appsvc.NewService(home, nil)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodDelete, srv.URL+"/plugins/github", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	if _, err := cfg.GetPluginConnection(context.Background(), "github-main"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("github connection should be removed, err=%v", err)
	}
	if _, err := cfg.GetPluginConnection(context.Background(), "other-main"); err != nil {
		t.Fatalf("other connection should remain: %v", err)
	}
	enabled, err := cfg.ListPluginEnablement(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := enabled["github"]; ok {
		t.Fatalf("deleted app enablement should be removed: %+v", enabled)
	}
	githubSession, err := ms.GetSession(context.Background(), "sess_github")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(githubSession.LoadedPluginIDs, []string{"other"}) {
		t.Fatalf("deleted app should be unloaded from sessions: %+v", githubSession.LoadedPluginIDs)
	}
	otherSession, err := ms.GetSession(context.Background(), "sess_other")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(otherSession.LoadedPluginIDs, []string{"other"}) {
		t.Fatalf("unrelated session plugins changed: %+v", otherSession.LoadedPluginIDs)
	}

	if err := cfg.PutPluginConnection(context.Background(), &appsvc.Connection{
		ID: "github-stale", Name: "GitHub Stale", PluginID: "github",
	}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetPluginEnabled(context.Background(), "github", false); err != nil {
		t.Fatal(err)
	}
	loaded := []string{"github", "other"}
	if _, err := ms.UpdateSession(context.Background(), "sess_github", store.SessionUpdate{LoadedPluginIDs: &loaded}); err != nil {
		t.Fatal(err)
	}
	resp = req(t, http.MethodDelete, srv.URL+"/plugins/github", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("retry deleted app: want 404, got %d", resp.StatusCode)
	}
	if _, err := cfg.GetPluginConnection(context.Background(), "github-stale"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retry should remove stale connection, err=%v", err)
	}
	enabled, err = cfg.ListPluginEnablement(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := enabled["github"]; ok {
		t.Fatalf("retry should remove stale enablement: %+v", enabled)
	}
	githubSession, err = ms.GetSession(context.Background(), "sess_github")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(githubSession.LoadedPluginIDs, []string{"other"}) {
		t.Fatalf("retry should unload stale app: %+v", githubSession.LoadedPluginIDs)
	}
}

func TestDeleteSkillAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "skills", "test-skill"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", "test-skill", "SKILL.md"), []byte("---\nname: test-skill\ndescription: Test skill.\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithSkills(skillsvc.NewService(home)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodDelete, srv.URL+"/skills/test-skill", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(home, "skills", "test-skill")); !os.IsNotExist(err) {
		t.Fatalf("skill dir should be removed, stat err=%v", err)
	}
}

func TestSkillAssetsAPI(t *testing.T) {
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms)
	home := t.TempDir()
	dir := filepath.Join(home, "skills", "test-skill", "assets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "skills", "test-skill", "SKILL.md"), []byte("---\nname: test-skill\ndescription: Test skill.\n---\nBody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "icon.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithSkills(skillsvc.NewService(home)).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	resp := req(t, http.MethodGet, srv.URL+"/skill-assets/test-skill/assets/icon.svg", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("unexpected skill asset response: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "<svg/>" {
		t.Fatalf("unexpected asset body: %q", buf.String())
	}
}

func TestCommandShellAPI(t *testing.T) {
	srv, _ := newTestServer(t)

	resp := req(t, http.MethodGet, srv.URL+"/tools/command-shell", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	if got := decodeJSON[tool.CommandShellStatus](t, resp); got != tool.CurrentCommandShellStatus() {
		t.Fatalf("command shell status = %+v, want %+v", got, tool.CurrentCommandShellStatus())
	}
}

func TestBuiltinToolsAPI(t *testing.T) {
	srv, _ := newTestServer(t)

	resp := req(t, http.MethodGet, srv.URL+"/tools/builtin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got := decodeJSON[map[string][]map[string]any](t, resp)
	tools := got["tools"]
	if len(tools) < 12 {
		t.Fatalf("unexpected builtin tools: %+v", got)
	}
	if tools[0]["id"] != "builtin_request_capability" {
		t.Fatalf("unexpected builtin tool id: %+v", tools[0])
	}
	if tools[0]["description"] == "" || tools[0]["inputSchema"] == nil {
		t.Fatalf("builtin tool should include description and input schema: %+v", tools[0])
	}
	if tools[0]["capability"] != string(store.ModeChat) {
		t.Fatalf("request capability should be chat-scoped: %+v", tools[0])
	}
	var webSearch map[string]any
	for _, item := range tools {
		if item["id"] == tool.WebSearch {
			webSearch = item
			break
		}
	}
	if webSearch != nil {
		t.Fatalf("Web plugin tool must not appear in core tool settings: %+v", webSearch)
	}
	var commandRun map[string]any
	var commandSession map[string]any
	var pluginLoad map[string]any
	var skillRead map[string]any
	for _, item := range tools {
		id, _ := item["id"].(string)
		if _, pluginTool := tool.BuiltinPluginIDForTool(id); pluginTool || tool.IsPluginAPITool(id) {
			t.Fatalf("App-owned tool must not appear in settings: %+v", item)
		}
		switch id {
		case "request_capability":
			t.Fatalf("retired capability tool must not appear in settings: %+v", item)
		case tool.CommandRun:
			commandRun = item
		case tool.CommandSession:
			commandSession = item
		case tool.PluginLoad:
			pluginLoad = item
		case tool.SkillRead:
			skillRead = item
		}
	}
	if commandRun == nil || commandRun["capability"] != string(store.ModeCode) {
		t.Fatalf("command run should declare code capability: %+v", commandRun)
	}
	if commandSession == nil || commandSession["capability"] != string(store.ModeCode) {
		t.Fatalf("command session should be a Code Core tool: %+v", commandSession)
	}
	if pluginLoad == nil || pluginLoad["capability"] != string(store.ModeChat) {
		t.Fatalf("app load should declare chat capability: %+v", pluginLoad)
	}
	if skillRead == nil || skillRead["capability"] != string(store.ModeChat) {
		t.Fatalf("skill read should declare chat capability: %+v", skillRead)
	}
}

func TestWebToolsAPI(t *testing.T) {
	srv, _, cfg := newConfigTestServer(t)

	resp := req(t, http.MethodGet, srv.URL+"/tools/web", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got := decodeJSON[config.WebToolsView](t, resp)
	if got.SearchProvider != "" || got.FetchProvider != "" || len(got.Providers) != 2 {
		t.Fatalf("unexpected initial web tools: %+v", got)
	}
	if got.Providers[0].Name != "tavily" || got.Providers[0].APIKeySet {
		t.Fatalf("unexpected initial tavily provider: %+v", got.Providers[0])
	}

	resp = req(t, http.MethodPatch, srv.URL+"/tools/web", map[string]any{
		"providers": map[string]any{
			"tavily": map[string]string{"apiKey": "tvly-http-secret"},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got = decodeJSON[config.WebToolsView](t, resp)
	if got.SearchProvider != "" || got.FetchProvider != "" {
		t.Fatalf("saving a key must not select a provider: %+v", got)
	}
	resp = req(t, http.MethodPatch, srv.URL+"/tools/web", map[string]any{"searchProvider": "tavily", "fetchProvider": "tavily"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got = decodeJSON[config.WebToolsView](t, resp)
	if got.SearchProvider != "tavily" || got.FetchProvider != "tavily" {
		t.Fatalf("explicit selection should enable tavily: %+v", got)
	}
	if got.Providers[0].APIKey != "" || !got.Providers[0].APIKeySet {
		t.Fatalf("patch should return only configured status: %+v", got.Providers[0])
	}
	stored, ok, err := cfg.TavilyAPIKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !ok || stored != "tvly-http-secret" {
		t.Fatalf("unexpected stored tavily api key: %q %v", stored, ok)
	}
	resp = req(t, http.MethodPatch, srv.URL+"/tools/web", map[string]any{
		"providers": map[string]any{"deepseek": map[string]string{"apiKey": "ds-http-key"}},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got = decodeJSON[config.WebToolsView](t, resp)
	if got.SearchProvider != "tavily" || got.FetchProvider != "tavily" || got.Providers[1].Name != "deepseek" || !got.Providers[1].APIKeySet {
		t.Fatalf("saving DeepSeek must keep Tavily selected: %+v", got)
	}
	resp = req(t, http.MethodPatch, srv.URL+"/tools/web", map[string]any{"searchProvider": "deepseek", "fetchProvider": "deepseek"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	got = decodeJSON[config.WebToolsView](t, resp)
	if got.SearchProvider != "deepseek" || got.FetchProvider != "deepseek" || got.Providers[0].APIKey != "" {
		t.Fatalf("switching to DeepSeek must retain Tavily credentials: %+v", got)
	}

	resp = req(t, http.MethodPatch, srv.URL+"/tools/web", map[string]any{"searchProvider": "unsupported"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsupported web provider must 400, got %d", resp.StatusCode)
	}
}

func decodeJSON[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer resp.Body.Close()
	var v T
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAuthRequired(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, err := http.Get(srv.URL + "/sessions")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", resp.StatusCode)
	}
}

func TestCORSVariesByOriginForPreviewAndDownload(t *testing.T) {
	handler := withCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, origin := range []string{"", "http://127.0.0.1:5174"} {
		req := httptest.NewRequest(http.MethodGet, "/poster.png", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if got := resp.Header().Get("Vary"); got != "Origin" {
			t.Errorf("Origin %q: Vary = %q, want Origin", origin, got)
		}
		if got := resp.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("Origin %q: Access-Control-Allow-Origin = %q", origin, got)
		}
	}
}

func TestCORSPreflightRejectsNonHTTPOrigin(t *testing.T) {
	srv, _ := newTestServer(t)
	r, err := http.NewRequest(http.MethodOptions, srv.URL+"/sessions/s1", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Origin", "app://localhost:5174")
	r.Header.Set("Access-Control-Request-Method", "PATCH")
	r.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("want 403, got %d", resp.StatusCode)
	}
}

func TestCORSRejectsNonLoopbackOrigin(t *testing.T) {
	srv, _ := newTestServer(t)
	r, err := http.NewRequest(http.MethodOptions, srv.URL+"/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Origin", "https://example.com")
	r.Header.Set("Access-Control-Request-Method", "GET")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("want 403, got %d", resp.StatusCode)
	}
}

// Attachments are served from the daemon origin, so a document-capable type
// must be sandboxed while plain files only refuse sniffing.
func TestAttachmentDocumentsAreSandboxed(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_sandbox", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mimeType, content string
		sandboxed               bool
	}{
		{"drawing.svg", "image/svg+xml", `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`, true},
		{"page", "text/html", `<!doctype html><html><script>alert(1)</script></html>`, true},
		{"feed.xml", "application/xml", `<html xmlns="http://www.w3.org/1999/xhtml"><script>alert(1)</script></html>`, true},
		{"note.txt", "text/plain", "plain text", false},
	} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {fmt.Sprintf(`form-data; name="file"; filename=%q`, tc.name)},
			"Content-Type":        {tc.mimeType},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(tc.content)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		r, err := http.NewRequest(http.MethodPost, srv.URL+"/sessions/sess_sandbox/attachments", &body)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+testToken)
		r.Header.Set("Content-Type", writer.FormDataContentType())
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			t.Fatalf("%s upload status = %d body=%s", tc.name, resp.StatusCode, string(data))
		}
		uploaded := decodeJSON[store.Attachment](t, resp)
		resp = req(t, http.MethodGet, srv.URL+uploaded.URL, nil)
		resp.Body.Close()
		csp := resp.Header.Get("Content-Security-Policy")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Content-Type-Options") != "nosniff" || strings.Contains(csp, "sandbox") != tc.sandboxed {
			t.Fatalf("%s: status=%d type=%q nosniff=%q csp=%q", tc.name, resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("X-Content-Type-Options"), csp)
		}
	}
}

func TestAttachmentUploadSubmitAndRead(t *testing.T) {
	sourcePath := filepath.Join(t.TempDir(), "note.txt")
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_attach", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("hello attachment")); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("sourcePath", sourcePath); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest(http.MethodPost, srv.URL+"/sessions/sess_attach/attachments", &body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("upload status = %d body=%s", resp.StatusCode, string(data))
	}
	uploaded := decodeJSON[store.Attachment](t, resp)
	if uploaded.Name != "note.txt" || uploaded.MIME != "text/plain" || uploaded.AttachmentKey == "" || uploaded.URL == "" || uploaded.SourcePath != sourcePath {
		t.Fatalf("unexpected uploaded attachment: %+v", uploaded)
	}

	resp = req(t, http.MethodGet, srv.URL+uploaded.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read status = %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello attachment" {
		t.Fatalf("unexpected attachment body: %q", string(data))
	}

	r, err = http.NewRequest(http.MethodGet, srv.URL+uploaded.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Range", "bytes=0-4")
	resp, err = http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("range read status = %d body=%s", resp.StatusCode, string(data))
	}
	if contentRange := resp.Header.Get("Content-Range"); !strings.HasPrefix(contentRange, "bytes 0-4/") {
		t.Fatalf("unexpected Content-Range: %q", contentRange)
	}
	data, err = io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello" {
		t.Fatalf("unexpected range body: %q", string(data))
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_attach/submit", map[string]any{
		"clientMessageID": "client_attach",
		"parts":           []store.ContentPart{store.AttachmentPart(uploaded)},
	})
	if resp.StatusCode != http.StatusAccepted {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("submit status = %d body=%s", resp.StatusCode, string(data))
	}
	resp.Body.Close()

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_attach/messages?limit=10", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages status = %d", resp.StatusCode)
	}
	page := decodeJSON[messagePageResponse](t, resp)
	if len(page.Messages) == 0 {
		t.Fatal("missing canonical user message")
	}
	msg := page.Messages[0]
	if msg.ClientMessageID != "client_attach" {
		t.Fatalf("unexpected client message id: %+v", msg)
	}
	attachments := store.AttachmentsFromParts(msg.Parts)
	if len(attachments) != 1 || attachments[0].AttachmentKey != uploaded.AttachmentKey {
		t.Fatalf("attachment part not persisted: %+v", msg.Parts)
	}
}

func TestCleanAttachmentSourcePathAcceptsPlatformAndWindowsAbsolutePaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.txt")
	if got := cleanAttachmentSourcePath(path); got != path {
		t.Fatalf("native path = %q", got)
	}
	if got := cleanAttachmentSourcePath(`C:\Users\me\Desktop\note.txt`); got == "" {
		t.Fatal("windows absolute path should be accepted")
	}
	if got := cleanAttachmentSourcePath("relative/note.txt"); got != "" {
		t.Fatalf("relative path should be ignored, got %q", got)
	}
}

func TestSubmitSystemTextOnly(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_system", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_system/submit", map[string]string{
		"clientMessageID": "client_system",
		"kind":            "system",
		"text":            "summarize this",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("submit status = %d", resp.StatusCode)
	}
}

func TestDesktopScreenshotStoresAttachment(t *testing.T) {
	original := runDesktopScreenshots
	t.Cleanup(func() { runDesktopScreenshots = original })
	runDesktopScreenshots = func(ctx context.Context, dir, filenamePrefix string) ([]string, error) {
		path := filepath.Join(dir, filenamePrefix+".png")
		if err := os.WriteFile(path, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0600); err != nil {
			return nil, err
		}
		return []string{path}, nil
	}

	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_shot", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_shot/desktop/screenshot", nil)
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("screenshot status = %d body=%s", resp.StatusCode, string(data))
	}
	payload := decodeJSON[struct {
		Attachments []store.Attachment `json:"attachments"`
	}](t, resp)
	if len(payload.Attachments) != 1 {
		t.Fatalf("unexpected screenshot attachment count: %+v", payload)
	}
	uploaded := payload.Attachments[0]
	if uploaded.MIME != "image/png" || uploaded.AttachmentKey == "" || uploaded.URL == "" {
		t.Fatalf("unexpected screenshot attachment: %+v", uploaded)
	}

	resp = req(t, http.MethodGet, srv.URL+uploaded.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read screenshot status = %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		t.Fatalf("unexpected screenshot body: %v", data)
	}
}

func TestDesktopScreenshotStoresMultipleAttachments(t *testing.T) {
	original := runDesktopScreenshots
	t.Cleanup(func() { runDesktopScreenshots = original })
	runDesktopScreenshots = func(ctx context.Context, dir, filenamePrefix string) ([]string, error) {
		paths := []string{
			filepath.Join(dir, filenamePrefix+" Display 1.png"),
			filepath.Join(dir, filenamePrefix+" Display 2.png"),
		}
		for _, path := range paths {
			if err := os.WriteFile(path, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, 0600); err != nil {
				return nil, err
			}
		}
		return paths, nil
	}

	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_multi_shot", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_multi_shot/desktop/screenshot", nil)
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("screenshot status = %d body=%s", resp.StatusCode, string(data))
	}
	payload := decodeJSON[struct {
		Attachments []store.Attachment `json:"attachments"`
	}](t, resp)
	if len(payload.Attachments) != 2 {
		t.Fatalf("unexpected screenshot attachment count: %+v", payload)
	}
}

func TestDesktopPhotoStoresAttachment(t *testing.T) {
	ms := storetest.New(t)
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New(mock.WithScript([]string{"你好"}))), ms, engine.WithAttachmentHome(homeDir))
	photoBytes := []byte{0xff, 0xd8, 0xff, 0xd9}
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(homeDir).WithCamera(fakeAPICamera{
		photo: &desktopcamera.Photo{Data: photoBytes, MIME: "image/jpeg", Name: "camera.jpg"},
	}).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	if err := ms.CreateSession(context.Background(), &store.Session{ID: "sess_photo", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_photo/desktop/photo", nil)
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("photo status = %d body=%s", resp.StatusCode, string(data))
	}
	uploaded := decodeJSON[store.Attachment](t, resp)
	if uploaded.MIME != "image/jpeg" || uploaded.AttachmentKey == "" || uploaded.URL == "" {
		t.Fatalf("unexpected photo attachment: %+v", uploaded)
	}

	resp = req(t, http.MethodGet, srv.URL+uploaded.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read photo status = %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, photoBytes) {
		t.Fatalf("unexpected photo body: %v", data)
	}
}

type fakeAPICamera struct {
	photo *desktopcamera.Photo
	err   error
}

func (f fakeAPICamera) CapturePhoto(context.Context) (*desktopcamera.Photo, error) {
	return f.photo, f.err
}

func TestSubmitLocalFoldersPersistsPart(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_folder", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	folder := store.LocalFolder{
		ID:     "folder_1",
		Name:   "files",
		Path:   "/Users/me/files",
		Origin: "local_path",
	}
	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_folder/submit", map[string]any{
		"clientMessageID": "client_folder",
		"parts":           []store.ContentPart{store.LocalFolderPart(folder)},
	})
	if resp.StatusCode != http.StatusAccepted {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("submit status = %d body=%s", resp.StatusCode, string(data))
	}
	resp.Body.Close()

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_folder/messages?limit=10", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages status = %d", resp.StatusCode)
	}
	page := decodeJSON[messagePageResponse](t, resp)
	if len(page.Messages) == 0 {
		t.Fatal("missing canonical user message")
	}
	folders := store.LocalFoldersFromParts(page.Messages[0].Parts)
	if len(folders) != 1 || folders[0].Path != folder.Path {
		t.Fatalf("local folder part not persisted: %+v", page.Messages[0].Parts)
	}
}

func TestDraftAttachmentSubmitCopiesToSession(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_from_draft", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "demo.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("RIFFdemo wav data")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest(http.MethodPost, srv.URL+"/sessions/draft/attachments", &body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("draft upload status = %d body=%s", resp.StatusCode, string(data))
	}
	uploaded := decodeJSON[store.Attachment](t, resp)
	if !strings.HasPrefix(uploaded.AttachmentKey, "sessions/draft/blobs/") {
		t.Fatalf("unexpected draft key: %q", uploaded.AttachmentKey)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_from_draft/submit", map[string]any{
		"clientMessageID": "client_draft_attach",
		"parts":           []store.ContentPart{store.AttachmentPart(uploaded)},
	})
	if resp.StatusCode != http.StatusAccepted {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("submit status = %d body=%s", resp.StatusCode, string(data))
	}
	resp.Body.Close()

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_from_draft/messages?limit=10", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages status = %d", resp.StatusCode)
	}
	page := decodeJSON[messagePageResponse](t, resp)
	if len(page.Messages) == 0 {
		t.Fatal("missing canonical user message")
	}
	attachments := store.AttachmentsFromParts(page.Messages[0].Parts)
	if len(attachments) != 1 {
		t.Fatalf("attachment part not persisted: %+v", page.Messages[0].Parts)
	}
	if !strings.HasPrefix(attachments[0].AttachmentKey, "sessions/sess_from_draft/blobs/") {
		t.Fatalf("attachment was not copied to real session: %+v", attachments[0])
	}
	if attachments[0].URL == uploaded.URL {
		t.Fatalf("attachment URL still points at draft: %+v", attachments[0])
	}

	resp = req(t, http.MethodGet, srv.URL+attachments[0].URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("copied read status = %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "RIFFdemo wav data" {
		t.Fatalf("unexpected copied body: %q", string(data))
	}
	resp = req(t, http.MethodGet, srv.URL+uploaded.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("draft read status = %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestTempDraftAttachmentSubmitStaysInTemp(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_temp_attach", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("origin", "temp"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", "pasted-text.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("long pasted text")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest(http.MethodPost, srv.URL+"/sessions/draft/attachments", &body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("temp upload status = %d body=%s", resp.StatusCode, string(data))
	}
	uploaded := decodeJSON[store.Attachment](t, resp)
	if uploaded.Origin != "temp" {
		t.Fatalf("origin = %q, want temp", uploaded.Origin)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_temp_attach/submit", map[string]any{
		"clientMessageID": "client_temp_attach",
		"parts":           []store.ContentPart{store.AttachmentPart(uploaded)},
	})
	if resp.StatusCode != http.StatusAccepted {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("submit status = %d body=%s", resp.StatusCode, string(data))
	}
	resp.Body.Close()

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_temp_attach/messages?limit=10", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages status = %d", resp.StatusCode)
	}
	page := decodeJSON[messagePageResponse](t, resp)
	if len(page.Messages) == 0 {
		t.Fatal("missing canonical user message")
	}
	attachments := store.AttachmentsFromParts(page.Messages[0].Parts)
	if len(attachments) != 1 {
		t.Fatalf("attachment part not persisted: %+v", page.Messages[0].Parts)
	}
	if attachments[0].AttachmentKey != uploaded.AttachmentKey || attachments[0].URL != uploaded.URL || attachments[0].Origin != "temp" {
		t.Fatalf("temp attachment should keep draft temp identity: uploaded=%+v persisted=%+v", uploaded, attachments[0])
	}

	resp = req(t, http.MethodGet, srv.URL+attachments[0].URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("temp read status = %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "long pasted text" {
		t.Fatalf("unexpected temp body: %q", string(data))
	}
}

func TestListMessagesPagination(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		appendAPITestTurn(t, st, "sess_1", i)
	}

	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_1/messages?limit=4", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	first := decodeJSON[messagePageResponse](t, resp)
	if !first.HasMore {
		t.Fatal("recent page should report older messages")
	}
	if got, want := messageValueLabels(first.Messages), []string{"user:user 3", "assistant:assistant 3", "user:user 4", "assistant:assistant 4"}; !sameStringValues(got, want) {
		t.Fatalf("unexpected recent page: got %v want %v", got, want)
	}

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_1/messages?limit=4&before="+first.Messages[0].ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	older := decodeJSON[messagePageResponse](t, resp)
	if older.HasMore {
		t.Fatal("older page should be exhausted")
	}
	if got, want := messageValueLabels(older.Messages), []string{"user:user 1", "assistant:assistant 1", "user:user 2", "assistant:assistant 2"}; !sameStringValues(got, want) {
		t.Fatalf("unexpected older page: got %v want %v", got, want)
	}
}

func TestSearchSessionMessagesUsesExplicitScope(t *testing.T) {
	type searchResponse struct {
		Messages   []store.Message `json:"messages"`
		MatchTerms []string        `json:"matchTerms"`
	}
	srv, st := newTestServer(t)
	ctx := context.Background()
	for _, sessionID := range []string{"sess_search_a", "sess_search_b"} {
		if err := st.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		appendAPITestTurn(t, st, sessionID, 1)
	}
	if _, err := st.ArchiveSession(ctx, "sess_search_a"); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/search", map[string]any{
		"sessionIDs": []string{"sess_search_a"},
		"query":      "assistant",
		"limit":      10,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	result := decodeJSON[searchResponse](t, resp)
	if len(result.Messages) != 1 {
		t.Fatalf("unexpected search hits: %+v", result.Messages)
	}
	if result.Messages[0].SessionID != "sess_search_a" || result.Messages[0].Role != store.RoleAssistant {
		t.Fatalf("search escaped explicit scope: %+v", result.Messages[0])
	}
	if len(result.MatchTerms) != 1 || result.MatchTerms[0] != "assistant" {
		t.Fatalf("unexpected search highlight terms: %+v", result.MatchTerms)
	}

	if err := st.CreateSession(ctx, &store.Session{ID: "sess_search_cjk", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_search_cjk",
		TurnID:          "turn_search_cjk",
		UserMessageID:   "msg_search_cjk",
		ClientMessageID: "client_search_cjk",
		UserText:        "法国队与西班牙队将在今晚进行比赛。",
	}); err != nil {
		t.Fatal(err)
	}
	resp = req(t, http.MethodPost, srv.URL+"/sessions/search", map[string]any{
		"sessionIDs": []string{"sess_search_cjk"},
		"query":      "法国",
	})
	result = decodeJSON[searchResponse](t, resp)
	if len(result.Messages) != 1 || result.Messages[0].ID != "msg_search_cjk" {
		t.Fatalf("short CJK search failed: %+v", result.Messages)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/search", map[string]any{
		"sessionIDs": []string{},
		"query":      "assistant",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty session scope must return 400, got %d", resp.StatusCode)
	}
}

func TestSearchMessagesInSessionReturnsAllHitsInConversationOrder(t *testing.T) {
	type searchResponse struct {
		Messages   []store.Message `json:"messages"`
		MatchTerms []string        `json:"matchTerms"`
	}
	srv, st := newTestServer(t)
	ctx := context.Background()
	for _, sessionID := range []string{"sess_search_current", "sess_search_other"} {
		if err := st.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 3; i++ {
			appendAPITestTurn(t, st, sessionID, i)
		}
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_search_current",
		TurnID:          "turn_search_current_thought",
		UserMessageID:   "msg_search_current_thought_user",
		ClientMessageID: "client_search_current_thought",
		UserText:        "unrelated",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{
		TurnID: "turn_search_current_thought",
		Status: store.TurnCompleted,
		AssistantParts: []store.ContentPart{{
			Type: store.ContentPartThought,
			Text: "assistant hidden thought",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/sess_search_current/messages/search", map[string]any{
		"query": "assistant",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	result := decodeJSON[searchResponse](t, resp)
	if got, want := messageValueLabels(result.Messages), []string{"assistant:assistant 1", "assistant:assistant 2", "assistant:assistant 3"}; !sameStringValues(got, want) {
		t.Fatalf("unexpected scoped search hits: got %v want %v", got, want)
	}
	for _, message := range result.Messages {
		if message.SessionID != "sess_search_current" {
			t.Fatalf("search escaped path session scope: %+v", message)
		}
	}
	if len(result.MatchTerms) != 1 || result.MatchTerms[0] != "assistant" {
		t.Fatalf("unexpected search highlight terms: %+v", result.MatchTerms)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_search_current/messages/search", map[string]any{
		"query": "assistant 2",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	result = decodeJSON[searchResponse](t, resp)
	if got, want := messageValueLabels(result.Messages), []string{"assistant:assistant 2"}; !sameStringValues(got, want) {
		t.Fatalf("scoped search must use the complete literal query: got %v want %v", got, want)
	}
	if len(result.MatchTerms) != 1 || result.MatchTerms[0] != "assistant 2" {
		t.Fatalf("unexpected exact highlight terms: %+v", result.MatchTerms)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_search_current/messages/search", map[string]any{
		"query": "not present anywhere",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200 for no matches, got %d", resp.StatusCode)
	}
	result = decodeJSON[searchResponse](t, resp)
	if len(result.Messages) != 0 {
		t.Fatalf("no-match search returned %+v", result.Messages)
	}

	resp = req(t, http.MethodPost, srv.URL+"/sessions/sess_search_current/messages/search", map[string]any{
		"query": "",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty query must return 400, got %d", resp.StatusCode)
	}
}

func TestSearchMessagesInSessionDoesNotTruncateLongConversation(t *testing.T) {
	type searchResponse struct {
		Messages []store.Message `json:"messages"`
	}
	srv, st := newTestServer(t)
	ctx := context.Background()
	const sessionID = "sess_search_long"
	const matchCount = 125
	if err := st.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= matchCount; i++ {
		appendAPITestTurn(t, st, sessionID, i)
	}

	resp := req(t, http.MethodPost, srv.URL+"/sessions/"+sessionID+"/messages/search", map[string]any{
		"query": "assistant",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	result := decodeJSON[searchResponse](t, resp)
	if len(result.Messages) != matchCount {
		t.Fatalf("search returned %d matches, want %d", len(result.Messages), matchCount)
	}
	if got, want := result.Messages[0].Text, "assistant 1"; got != want {
		t.Fatalf("first match = %q, want %q", got, want)
	}
	if got, want := result.Messages[len(result.Messages)-1].Text, "assistant 125"; got != want {
		t.Fatalf("last match = %q, want %q", got, want)
	}
}

func TestListTurnsPagination(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		appendAPITestTurn(t, st, "sess_1", i)
	}

	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_1/turns?limit=2", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	first := decodeJSON[turnPageResponse](t, resp)
	if !first.HasMore {
		t.Fatal("recent page should report older turns")
	}
	if got, want := turnValueIDs(first.Turns), []string{"sess_1_turn_3", "sess_1_turn_4"}; !sameStringValues(got, want) {
		t.Fatalf("unexpected recent page: got %v want %v", got, want)
	}
	if got, want := messagePtrValueLabels(first.Turns[0].Messages), []string{"user:user 3", "assistant:assistant 3"}; !sameStringValues(got, want) {
		t.Fatalf("turn should include complete messages: got %v want %v", got, want)
	}

	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_1/turns?limit=2&before="+first.Turns[0].ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	older := decodeJSON[turnPageResponse](t, resp)
	if older.HasMore {
		t.Fatal("older page should be exhausted")
	}
	if got, want := turnValueIDs(older.Turns), []string{"sess_1_turn_1", "sess_1_turn_2"}; !sameStringValues(got, want) {
		t.Fatalf("unexpected older page: got %v want %v", got, want)
	}
	resp = req(t, http.MethodGet, srv.URL+"/sessions/sess_1/output-turns", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("output turns status = %d", resp.StatusCode)
	}
	if page := decodeJSON[turnPageResponse](t, resp); page.HasMore || len(page.Turns) != 0 {
		t.Fatalf("plain chat produced outputs: %+v", page)
	}

}

func TestCompactTurnResponses(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "compact", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: "compact", TurnID: "turn", UserMessageID: "user", ClientMessageID: "input", UserText: "read"}); err != nil {
		t.Fatal(err)
	}
	const output = "unique-tool-output"
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "turn", Status: store.TurnCompleted, AssistantParts: []store.ContentPart{
		{Type: store.ContentPartToolUse, Name: "read", CallID: "call", Args: json.RawMessage(`{}`)},
		{Type: store.ContentPartToolResult, Name: "read", CallID: "call", Ok: true, Content: output},
		{Type: store.ContentPartText, Text: "done"},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/turns?limit=5", "/turns/turn"} {
		for _, accept := range []string{"application/json; format=compact-turns", "application/json"} {
			r, err := http.NewRequest(http.MethodGet, srv.URL+"/sessions/compact"+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Authorization", "Bearer "+testToken)
			r.Header.Set("Accept", accept)
			resp, err := srv.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			body := decodeJSON[json.RawMessage](t, resp)
			want := 1
			if accept == "application/json" {
				want = 2
			}
			if resp.StatusCode != http.StatusOK || bytes.Count(body, []byte(output)) != want ||
				!bytes.Contains(body, []byte(`"content":"unique-tool-output"`)) || !bytes.Contains(body, []byte(`"text":"read"`)) {
				t.Fatalf("%s %s: %s", path, accept, body)
			}
		}
	}
}

func TestGetTurn(t *testing.T) {
	srv, st := newTestServer(t)
	if err := st.CreateSession(context.Background(), &store.Session{ID: "sess_1", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	appendAPITestTurn(t, st, "sess_1", 1)

	resp := req(t, http.MethodGet, srv.URL+"/sessions/sess_1/turns/sess_1_turn_1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	turn := decodeJSON[store.ConversationTurn](t, resp)
	if turn.ID != "sess_1_turn_1" {
		t.Fatalf("unexpected turn id %q", turn.ID)
	}
	if got, want := messagePtrValueLabels(turn.Messages), []string{"user:user 1", "assistant:assistant 1"}; !sameStringValues(got, want) {
		t.Fatalf("turn should include complete messages: got %v want %v", got, want)
	}
}

type messagePageResponse struct {
	Messages []store.Message `json:"messages"`
	HasMore  bool            `json:"hasMore"`
}

type turnPageResponse struct {
	Turns   []store.ConversationTurn `json:"turns"`
	HasMore bool                     `json:"hasMore"`
}

func appendAPITestTurn(t *testing.T, st store.Store, sessionID string, index int) {
	t.Helper()
	// IDs are unique across sessions, as the daemon generates them.
	turnID := fmt.Sprintf("%s_turn_%d", sessionID, index)
	_, err := st.BeginTurn(context.Background(), store.BeginTurnInput{
		SessionID:       sessionID,
		TurnID:          turnID,
		UserMessageID:   fmt.Sprintf("%s_msg_%d", sessionID, index),
		ClientMessageID: fmt.Sprintf("%s_client_%d", sessionID, index),
		UserText:        fmt.Sprintf("user %d", index),
	})
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("assistant %d", index)
	if _, err := st.FinishTurn(context.Background(), store.FinishTurnInput{
		TurnID:         turnID,
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart(text),
	}); err != nil {
		t.Fatal(err)
	}
}

func messageValueLabels(messages []store.Message) []string {
	out := make([]string, 0, len(messages))
	for _, msg := range messages {
		out = append(out, string(msg.Role)+":"+msg.Text)
	}
	return out
}

func messagePtrValueLabels(messages []*store.Message) []string {
	out := make([]string, 0, len(messages))
	for _, msg := range messages {
		out = append(out, string(msg.Role)+":"+msg.Text)
	}
	return out
}

func turnValueIDs(turns []store.ConversationTurn) []string {
	out := make([]string, 0, len(turns))
	for _, turn := range turns {
		out = append(out, turn.ID)
	}
	return out
}

func sameStringValues(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type sseFrame struct {
	id    string
	event string
}

// readSSE 读取 SSE 流直到看到 stopKind 事件或超时,返回收到的帧序列。
func readSSE(t *testing.T, url string, stopKind string, timeout time.Duration, resumeID ...string) []sseFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(resumeID) > 0 {
		r.Header.Set("Last-Event-ID", resumeID[0])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("want text/event-stream, got %q", ct)
	}

	var frames []sseFrame
	var cur sseFrame
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			cur.event = strings.TrimPrefix(line, "event: ")
		case line == "":
			if cur.event != "" {
				frames = append(frames, cur)
				if cur.event == stopKind {
					return frames
				}
			}
			cur = sseFrame{}
		}
	}
	t.Fatalf("stream ended before %s, frames: %+v", stopKind, frames)
	return nil
}

func TestProvidersCRUDKeepsAPIKeyWriteOnly(t *testing.T) {
	srv, _, cfg := newConfigTestServer(t)

	resp := req(t, http.MethodPost, srv.URL+"/providers", map[string]any{
		"id": "work", "displayName": "Work", "protocol": "openai-compatible",
		"baseURL": "https://example.com/v1/", "apiKey": "sk-secret", "models": []any{},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("want 201, got %d", resp.StatusCode)
	}
	created := decodeJSON[map[string]any](t, resp)
	if created["apiKeySet"] != true {
		t.Fatalf("want apiKeySet true, got %+v", created)
	}
	if created["apiKey"] != nil {
		t.Fatalf("must not return apiKey in response, got %+v", created)
	}
	if created["baseURL"] != "https://example.com/v1" {
		t.Fatalf("baseURL must be trimmed: %+v", created)
	}
	if models, ok := created["models"].([]any); !ok || len(models) != 0 {
		t.Fatalf("provider without models must return an empty model list: %+v", created)
	}

	// 重名 409
	resp = req(t, http.MethodPost, srv.URL+"/providers", map[string]string{
		"id": "work", "displayName": "Work 2", "protocol": "openai-compatible", "baseURL": "https://x.com",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate name must 409, got %d", resp.StatusCode)
	}

	// 非法 protocol 400
	resp = req(t, http.MethodPost, srv.URL+"/providers", map[string]string{
		"id": "bad", "displayName": "Bad", "protocol": "nope",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsupported protocol must 400, got %d", resp.StatusCode)
	}

	// PATCH:空 apiKey 不覆盖,非空覆盖
	resp = req(t, http.MethodPatch, srv.URL+"/providers/work", map[string]any{"apiKey": ""})
	patched := decodeJSON[map[string]any](t, resp)
	if patched["apiKeySet"] != true {
		t.Fatalf("empty apiKey must not clear stored key: %+v", patched)
	}
	if patched["apiKey"] != nil {
		t.Fatalf("empty apiKey must keep stored key: %+v", patched)
	}
	kept, err := cfg.GetProviderProfile(context.Background(), "work")
	if err != nil || kept.APIKey != "sk-secret" {
		t.Fatal("blank edit discarded key", err)
	}
	resp = req(t, http.MethodPatch, srv.URL+"/providers/work", map[string]any{"protocol": "google", "apiKey": "g-key"})
	patched = decodeJSON[map[string]any](t, resp)
	if patched["protocol"] != "google" {
		t.Fatalf("protocol patch failed: %+v", patched)
	}
	if patched["apiKey"] != nil {
		t.Fatalf("apiKey patch failed: %+v", patched)
	}

	stored, err := cfg.GetProviderProfile(context.Background(), "work")
	if err != nil || stored.APIKey != "g-key" {
		t.Fatal("replacement key not available to host", err)
	}

	// 空模型列表必须可显式保存,再次读取时不能恢复默认模型。
	resp = req(t, http.MethodPatch, srv.URL+"/providers/work", map[string]any{
		"models": []map[string]any{{"id": "temporary"}},
	})
	patched = decodeJSON[map[string]any](t, resp)
	if models, ok := patched["models"].([]any); !ok || len(models) != 1 {
		t.Fatalf("model patch failed: %+v", patched)
	}
	resp = req(t, http.MethodPatch, srv.URL+"/providers/work", map[string]any{"models": []any{}})
	patched = decodeJSON[map[string]any](t, resp)
	if models, ok := patched["models"].([]any); !ok || len(models) != 0 {
		t.Fatalf("clearing models must preserve an empty model list: %+v", patched)
	}
	got := decodeJSON[map[string]any](t, req(t, http.MethodGet, srv.URL+"/providers/work", nil))
	if models, ok := got["models"].([]any); !ok || len(models) != 0 {
		t.Fatalf("reloaded provider must stay model-free: %+v", got)
	}

	// 列表 + 删除
	resp = req(t, http.MethodGet, srv.URL+"/providers", nil)
	list := decodeJSON[map[string][]map[string]any](t, resp)
	if len(list["providers"]) != 1 {
		t.Fatalf("want 1 profile, got %+v", list)
	}
	if list["providers"][0]["apiKey"] != nil {
		t.Fatalf("list must not return apiKey: %+v", list)
	}
	resp = req(t, http.MethodDelete, srv.URL+"/providers/work", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	resp = req(t, http.MethodGet, srv.URL+"/providers/work", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("want 404 after delete, got %d", resp.StatusCode)
	}
}

func TestProviderModelsProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m-alpha","name":"Alpha","context_length":65536,"max_output_tokens":8192,"capabilities":{"vision":false,"tools":true}},{"id":"m-beta"}]}`))
	}))
	defer upstream.Close()

	srv, _ := newTestServer(t)
	resp := req(t, http.MethodPost, srv.URL+"/providers", map[string]string{
		"id": "up", "displayName": "Upstream", "protocol": "openai-compatible", "baseURL": upstream.URL,
	})
	resp.Body.Close()

	got := decodeJSON[map[string][]provider.ModelCandidate](t, req(t, http.MethodGet, srv.URL+"/providers/up/models", nil))
	if len(got["models"]) != 2 || got["models"][0].ID != "m-alpha" {
		t.Fatalf("unexpected models: %+v", got)
	}

	if first := got["models"][0]; first.ContextWindow != 65536 || first.Limits.MaxOutputTokens != 8192 || first.Capabilities["image"] || !first.Capabilities["tools"] {
		t.Fatalf("metadata lost: %+v", first)
	}
	cached := decodeJSON[map[string][]provider.ModelCandidate](t, req(t, http.MethodGet, srv.URL+"/providers/up/models", nil))
	if !reflect.DeepEqual(cached, got) {
		t.Fatal("cache lost model metadata")
	}

	got = decodeJSON[map[string][]provider.ModelCandidate](t, req(t, http.MethodPost, srv.URL+"/providers/models", map[string]string{
		"protocol": "openai-compatible", "baseURL": upstream.URL,
	}))
	if len(got["models"]) != 2 || got["models"][1].ID != "m-beta" {
		t.Fatalf("unexpected probed models: %+v", got)
	}

	buzzHiveUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"buzz-model"}]}`))
	}))
	defer buzzHiveUpstream.Close()
	got = decodeJSON[map[string][]provider.ModelCandidate](t, req(t, http.MethodPost, srv.URL+"/providers/models", map[string]string{
		"brand": "buzzhive", "protocol": "google", "baseURL": buzzHiveUpstream.URL,
	}))
	if len(got["models"]) != 1 || got["models"][0].ID != "buzz-model" {
		t.Fatalf("unexpected BuzzHive probed models: %+v", got)
	}

	resp = req(t, http.MethodGet, srv.URL+"/providers/nope/models", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing profile must 404, got %d", resp.StatusCode)
	}
}

func TestSyncProviderModelsEndpoint(t *testing.T) {
	buzzHiveUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m1","name":"Upstream M1","context_length":128000,"cost_multiplier":0.1},{"id":"m2","name":"M2 Free","cost_multiplier":0}]}`))
	}))
	defer buzzHiveUpstream.Close()

	srv, _ := newTestServer(t)

	// 1. Create a generic non-buzzhive provider -> sync should fail (400)
	resp := req(t, http.MethodPost, srv.URL+"/providers", map[string]any{
		"id": "openai-p", "displayName": "OpenAI", "protocol": "openai-compatible", "baseURL": "https://api.openai.com/v1",
	})
	resp.Body.Close()
	syncResp := req(t, http.MethodPost, srv.URL+"/providers/openai-p/sync", nil)
	syncResp.Body.Close()
	if syncResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-buzzhive sync should return 400, got %d", syncResp.StatusCode)
	}

	// 2. Create a buzzhive provider with an initial model list
	resp = req(t, http.MethodPost, srv.URL+"/providers", map[string]any{
		"id": "my-buzz", "displayName": "My BuzzHive", "brand": "buzzhive", "protocol": "openai-compatible", "baseURL": buzzHiveUpstream.URL,
		"models": []map[string]any{
			{"id": "m1", "displayName": "Custom Alias M1", "contextWindow": 64000},
			{"id": "old-m", "displayName": "Decommissioned"},
		},
	})
	resp.Body.Close()

	// 3. Call sync endpoint
	synced := decodeJSON[providerProfileView](t, req(t, http.MethodPost, srv.URL+"/providers/my-buzz/sync", nil))
	if len(synced.Models) != 3 {
		t.Fatalf("expected 3 synced models, got %d: %+v", len(synced.Models), synced.Models)
	}

	// m1 preserved custom alias, but updated context window and got costMultiplier, Unavailable=false
	if synced.Models[0].ID != "m1" || synced.Models[0].DisplayName != "Custom Alias M1" || synced.Models[0].ContextWindow != 128000 || synced.Models[0].Unavailable {
		t.Fatalf("unexpected m1: %+v", synced.Models[0])
	}
	if synced.Models[0].CostMultiplier == nil || *synced.Models[0].CostMultiplier != 0.1 {
		t.Fatalf("expected cost multiplier 0.1, got %v", synced.Models[0].CostMultiplier)
	}

	// old-m preserved with Unavailable=true
	if synced.Models[1].ID != "old-m" || !synced.Models[1].Unavailable {
		t.Fatalf("unexpected old-m: %+v", synced.Models[1])
	}

	// m2 added with Unavailable=false
	if synced.Models[2].ID != "m2" || synced.Models[2].DisplayName != "M2 Free" || synced.Models[2].Unavailable {
		t.Fatalf("unexpected m2: %+v", synced.Models[2])
	}
	if synced.Models[2].CostMultiplier == nil || *synced.Models[2].CostMultiplier != 0 {
		t.Fatalf("expected cost multiplier 0, got %v", synced.Models[2].CostMultiplier)
	}

	// 4. Create an openrouter provider and sync
	openRouterUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"openrouter/free","name":"Free Router","pricing":{"prompt":"0","completion":"0"}},
			{"id":"z-ai/glm-5.3-flash","name":"GLM 5.3 Flash","pricing":{"prompt":"0.00000009","completion":"0.0000003","input_cache_read":"0.000000018"}},
			{"id":"unwanted-extra","name":"Extra","pricing":{"prompt":"0.001","completion":"0.002"}}
		]}`))
	}))
	defer openRouterUpstream.Close()

	resp = req(t, http.MethodPost, srv.URL+"/providers", map[string]any{
		"id": "my-or", "displayName": "My OpenRouter", "brand": "openrouter", "protocol": "openai-compatible", "baseURL": openRouterUpstream.URL,
		"models": []map[string]any{
			{"id": "openrouter/free", "displayName": "Free"},
			{"id": "z-ai/glm-5.3-flash", "displayName": "GLM Flash"},
		},
	})
	resp.Body.Close()

	orSynced := decodeJSON[providerProfileView](t, req(t, http.MethodPost, srv.URL+"/providers/my-or/sync", nil))
	// OpenRouter sync must not append unwanted-extra
	if len(orSynced.Models) != 2 {
		t.Fatalf("expected exactly 2 models in openrouter sync, got %d: %+v", len(orSynced.Models), orSynced.Models)
	}
	if orSynced.Models[0].ID != "openrouter/free" || orSynced.Models[0].CostMultiplier == nil || *orSynced.Models[0].CostMultiplier != 0 {
		t.Fatalf("unexpected free model cost multiplier: %+v", orSynced.Models[0])
	}
	// 0.018*0.64 + 0.09*0.16 + 0.30*0.20 = 0.08592 => 0.09
	if orSynced.Models[1].ID != "z-ai/glm-5.3-flash" || orSynced.Models[1].CostMultiplier == nil || *orSynced.Models[1].CostMultiplier != 0.09 {
		t.Fatalf("unexpected glm flash cost multiplier: %+v", orSynced.Models[1])
	}
}

func TestCreateSessionCarriesProviderAndModel(t *testing.T) {
	srv, _ := newTestServer(t)
	sess := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions",
		map[string]string{"title": "x", "provider": "gem", "model": "m1"}))
	if sess.Provider != "gem" || sess.Model != "m1" || sess.ActiveMode != store.ModeChat || sess.ModeLease != store.ModeLeaseNone {
		t.Fatalf("create must persist provider/model: %+v", sess)
	}
	got := decodeJSON[store.Session](t, req(t, http.MethodGet, srv.URL+"/sessions/"+sess.ID, nil))
	if got.Provider != "gem" {
		t.Fatalf("provider lost on read: %+v", got)
	}
	project := decodeJSON[store.Project](t, req(t, http.MethodPost, srv.URL+"/projects", map[string]any{
		"name": "demo", "rootDirs": []string{t.TempDir()},
	}))
	executor := store.ExecutionModel{Provider: "other", Model: "m2", ReasoningEffort: "medium"}
	projectSession := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions", map[string]any{
		"title": "project", "provider": "gem", "model": "m1", "projectID": project.ID,
		"executionModel": executor,
	}))
	if projectSession.ActiveMode != store.ModeCode || projectSession.ModeLease != store.ModeLeaseSession || projectSession.ProjectID != project.ID {
		t.Fatalf("project session must start in Code mode: %+v", projectSession)
	}
	if projectSession.ExecutionModel == nil || *projectSession.ExecutionModel != executor {
		t.Fatalf("lost executor: %+v", projectSession)
	}
	path := srv.URL + "/sessions/" + projectSession.ID
	paused := executor
	paused.Disabled = true
	for _, setting := range []store.ExecutionModel{{Disabled: true}, paused, executor} {
		updated := decodeJSON[store.Session](t, req(t, http.MethodPatch, path, map[string]any{"executionModel": setting}))
		read := decodeJSON[store.Session](t, req(t, http.MethodGet, path, nil))
		for _, value := range []store.Session{updated, read} {
			if value.ExecutionModel == nil || *value.ExecutionModel != setting || value.Provider != "gem" || value.Model != "m1" {
				t.Fatalf("role settings: %+v", value)
			}
		}
	}
}

func TestCloneSessionAtMessageCopiesPrefixAndAttachment(t *testing.T) {
	ms := storetest.New(t)
	homeDir := t.TempDir()
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(homeDir))
	handler := New(eng, ms, ms, hub).WithHome(homeDir).Handler(testToken, nil)
	ctx := context.Background()
	if err := ms.CreateSession(ctx, &store.Session{
		ID:              "sess_clone_source",
		Title:           "Clone source",
		Provider:        "mock",
		Model:           "model",
		LoadedPluginIDs: []string{"plugin_1"},
	}); err != nil {
		t.Fatal(err)
	}
	attachmentService := attachment.NewService(homeDir)
	stored, err := attachmentService.StoreReader("sess_clone_source", "note.txt", "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{
		SessionID:       "sess_clone_source",
		TurnID:          "turn_clone_1",
		UserMessageID:   "msg_clone_1",
		ClientMessageID: "client_clone_1",
		UserText:        "first",
		UserParts:       []store.ContentPart{store.AttachmentPart(stored)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.FinishTurn(ctx, store.FinishTurnInput{
		TurnID:         "turn_clone_1",
		Status:         store.TurnCompleted,
		AssistantParts: store.TextPart("first answer"),
	}); err != nil {
		t.Fatal(err)
	}
	appendAPITestTurn(t, ms, "sess_clone_source", 2)
	firstTurn, err := ms.GetConversationTurn(ctx, "sess_clone_source", "turn_clone_1")
	if err != nil {
		t.Fatal(err)
	}
	boundary := firstTurn.Messages[len(firstTurn.Messages)-1].ID
	body, err := json.Marshal(cloneSessionReq{ThroughMessageID: boundary, TitleSuffix: "（副本）"})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/sessions/sess_clone_source/clone", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+testToken)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var cloned store.Session
	if err := json.Unmarshal(recorder.Body.Bytes(), &cloned); err != nil {
		t.Fatal(err)
	}
	if cloned.ID == "sess_clone_source" || cloned.Title != "Clone source（副本）" || !reflect.DeepEqual(cloned.LoadedPluginIDs, []string{"plugin_1"}) {
		t.Fatalf("cloned session = %+v", cloned)
	}
	targetTurns, err := ms.ListTurnsPage(ctx, cloned.ID, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(targetTurns.Turns) != 1 || len(targetTurns.Turns[0].Messages) != 2 {
		t.Fatalf("cloned turns = %+v", targetTurns.Turns)
	}
	attachments := store.AttachmentsFromParts(targetTurns.Turns[0].Messages[0].Parts)
	if len(attachments) != 1 || !strings.HasPrefix(attachments[0].AttachmentKey, "sessions/"+cloned.ID+"/blobs/") {
		t.Fatalf("cloned attachments = %+v", attachments)
	}
	path, ok, err := attachmentService.Path(cloned.ID, attachments[0].AttachmentKey)
	if err != nil || !ok {
		t.Fatalf("cloned attachment path: path=%q ok=%v err=%v", path, ok, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "hello" {
		t.Fatalf("cloned attachment data=%q err=%v", data, err)
	}
}

func TestPatchSessionProjectBindingPromotesCodeMode(t *testing.T) {
	srv, _ := newTestServer(t)
	project := decodeJSON[store.Project](t, req(t, http.MethodPost, srv.URL+"/projects", map[string]any{
		"name": "demo", "rootDirs": []string{t.TempDir()},
	}))
	sess := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions", map[string]string{
		"title": "chat", "provider": "gem", "model": "m1",
	}))

	bound := decodeJSON[store.Session](t, req(t, http.MethodPatch, srv.URL+"/sessions/"+sess.ID, map[string]string{
		"projectID": project.ID,
	}))
	if bound.ProjectID != project.ID || bound.ActiveMode != store.ModeCode || bound.ModeLease != store.ModeLeaseSession {
		t.Fatalf("binding a project must promote the session to Code mode: %+v", bound)
	}

	unbound := decodeJSON[store.Session](t, req(t, http.MethodPatch, srv.URL+"/sessions/"+sess.ID, map[string]string{
		"projectID": "",
	}))
	if unbound.ProjectID != "" || unbound.ActiveMode != store.ModeCode || unbound.ModeLease != store.ModeLeaseSession {
		t.Fatalf("removing a project must preserve the current mode: %+v", unbound)
	}
}

func TestUnloadSessionPluginIsSessionScopedAndIdempotent(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{
		ID: "sess_apps_a", Provider: "mock", Model: "m", LoadedPluginIDs: []string{"browser", "terminal"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, &store.Session{
		ID: "sess_apps_b", Provider: "mock", Model: "m", LoadedPluginIDs: []string{"browser"},
	}); err != nil {
		t.Fatal(err)
	}

	got := decodeJSON[store.Session](t, req(t, http.MethodDelete, srv.URL+"/sessions/sess_apps_a/plugins/browser", nil))
	if !reflect.DeepEqual(got.LoadedPluginIDs, []string{"terminal"}) {
		t.Fatalf("loaded plugins after unload = %+v", got.LoadedPluginIDs)
	}
	got = decodeJSON[store.Session](t, req(t, http.MethodDelete, srv.URL+"/sessions/sess_apps_a/plugins/browser", nil))
	if !reflect.DeepEqual(got.LoadedPluginIDs, []string{"terminal"}) {
		t.Fatalf("idempotent unload changed loaded plugins = %+v", got.LoadedPluginIDs)
	}
	other, err := st.GetSession(ctx, "sess_apps_b")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(other.LoadedPluginIDs, []string{"browser"}) {
		t.Fatalf("unload leaked into another session: %+v", other.LoadedPluginIDs)
	}
}

func TestGetSessionUsage(t *testing.T) {
	srv, st := newTestServer(t)
	sess := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions",
		map[string]string{"title": "x", "provider": "mock", "model": "m1"}))
	ctx := context.Background()
	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: sess.ID, TurnID: "usage-turn", UserMessageID: "usage-message", ClientMessageID: "usage-send", UserText: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordSessionUsage(ctx, sess.ID, store.UsageRecordInput{
		TurnID:                "usage-turn",
		Provider:              "mock",
		Model:                 "m1",
		EstimatedInputTokens:  100,
		InputUncachedTokens:   10,
		InputCachedTokens:     20,
		CacheCreationTokens:   30,
		OutputContentTokens:   40,
		OutputReasoningTokens: 50,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "usage-turn", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	got := decodeJSON[engine.SessionUsageInfo](t, req(t, http.MethodGet, srv.URL+"/sessions/"+sess.ID+"/usage", nil))
	if got.SessionID != sess.ID || got.RequestCount != 1 || got.LastPromptTokens != 60 || got.LastOutputTokens != 90 || got.CumulativeTotalTokens != 150 {
		t.Fatalf("unexpected session usage: %+v", got)
	}
	if got.ContextSource != "estimate" || got.LastUsageScope != "request" {
		t.Fatalf("unexpected usage sources: %+v", got)
	}
	if got.ContextUsedTokens == nil || *got.ContextUsedTokens != 150 {
		t.Fatalf("measured context missing from response: %+v", got)
	}
	want := store.TurnTokenUsage{InputUncachedTokens: 10, InputCachedTokens: 20, CacheCreationTokens: 30, OutputContentTokens: 40, OutputReasoningTokens: 50}
	if got.LastTurnUsage == nil || *got.LastTurnUsage != want || len(got.LastTurnRoleUsage) != 0 {
		t.Fatalf("unexpected ordinary turn usage: %+v", got)
	}
	if got.InputCalibrationSamples != 1 || got.InputCalibrationFactor != 0.6 || got.ContextEstimatedTokens >= got.ContextRawEstimatedTokens {
		t.Fatalf("unexpected calibrated estimate: %+v", got)
	}

	if _, err := st.BeginTurn(ctx, store.BeginTurnInput{SessionID: sess.ID, TurnID: "handoff", Provider: "mock", Model: "m1", UserMessageID: "handoff-message", ClientMessageID: "handoff-send", UserText: "implement the plan"}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkTurnHandoff(ctx, "handoff", "mock", "m2"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordSessionUsage(ctx, sess.ID, store.UsageRecordInput{
		TurnID: "handoff", TurnRole: store.TurnUsageExecutor, Provider: "mock", Model: "m2",
		AccountingOnly: true, InputCachedTokens: 200, OutputReasoningTokens: 15,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FinishTurn(ctx, store.FinishTurnInput{TurnID: "handoff", Status: store.TurnCompleted}); err != nil {
		t.Fatal(err)
	}
	got = decodeJSON[engine.SessionUsageInfo](t, req(t, http.MethodGet, srv.URL+"/sessions/"+sess.ID+"/usage", nil))
	want = store.TurnTokenUsage{InputCachedTokens: 200, OutputReasoningTokens: 15}
	if got.LastTurnUsage == nil || *got.LastTurnUsage != want || got.CumulativeTotalTokens != 365 ||
		got.ContextUsedTokens == nil || *got.ContextUsedTokens != 150 || len(got.LastTurnRoleUsage) != 2 {
		t.Fatalf("unexpected handoff usage: %+v", got)
	}
	planner, executor := got.LastTurnRoleUsage[0], got.LastTurnRoleUsage[1]
	if planner.Role != store.TurnUsagePlanner || planner.Provider != "mock" || planner.Model != "m1" || planner.Tokens != nil ||
		executor.Role != store.TurnUsageExecutor || executor.Provider != "mock" || executor.Model != "m2" || executor.Tokens == nil || *executor.Tokens != want {
		t.Fatalf("unexpected handoff roles: %+v", got.LastTurnRoleUsage)
	}
}

func TestGetDailyUsage(t *testing.T) {
	srv, st := newTestServer(t)
	now := time.Now()
	if _, err := st.RecordUsage(context.Background(), store.UsageRecordInput{
		OccurredAt:            now,
		Model:                 "gpt-5",
		RequestCount:          2,
		InputUncachedTokens:   10,
		InputCachedTokens:     20,
		CacheCreationTokens:   30,
		OutputContentTokens:   40,
		OutputReasoningTokens: 50,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordUsage(context.Background(), store.UsageRecordInput{
		OccurredAt:          now,
		Model:               "claude-sonnet-4",
		RequestCount:        1,
		InputUncachedTokens: 200,
		OutputContentTokens: 50,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordUsage(context.Background(), store.UsageRecordInput{
		OccurredAt:          now.AddDate(0, 0, -1),
		InputUncachedTokens: 1,
	}); err != nil {
		t.Fatal(err)
	}

	got := decodeJSON[dailyUsageResponse](t, req(t, http.MethodGet, srv.URL+"/usage/daily?days=3", nil))
	if len(got.Days) != 3 {
		t.Fatalf("want 3 days, got %+v", got.Days)
	}
	today := got.Days[2]
	if today.Date != now.Format("2006-01-02") || today.RequestCount != 3 || today.TotalTokens != 400 {
		t.Fatalf("today usage wrong: %+v", today)
	}
	if len(today.Models) != 2 || today.Models[0].Model != "claude-sonnet-4" || today.Models[0].TotalTokens != 250 || today.Models[1].Model != "gpt-5" || today.Models[1].TotalTokens != 150 {
		t.Fatalf("today model usage wrong: %+v", today.Models)
	}
	yesterday := got.Days[1]
	if yesterday.RequestCount != 1 || yesterday.TotalTokens != 1 || len(yesterday.Models) != 1 || yesterday.Models[0].Model != "" {
		t.Fatalf("yesterday usage wrong: %+v", yesterday)
	}
	if len(got.Days[0].Models) != 0 {
		t.Fatalf("empty day should omit models: %+v", got.Days[0].Models)
	}
}

func TestCreateSessionBodyValidation(t *testing.T) {
	srv, _ := newTestServer(t)

	// 空 body 不允许:session 必须显式带 provider/model
	resp, err := http.NewRequest(http.MethodPost, srv.URL+"/sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Header.Set("Authorization", "Bearer "+testToken)
	r, err := http.DefaultClient.Do(resp)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty body must 400, got %d", r.StatusCode)
	}

	// 非空坏 JSON 必须 400,不能静默建空会话
	bad, err := http.NewRequest(http.MethodPost, srv.URL+"/sessions", strings.NewReader(`{bad json`))
	if err != nil {
		t.Fatal(err)
	}
	bad.Header.Set("Authorization", "Bearer "+testToken)
	br, err := http.DefaultClient.Do(bad)
	if err != nil {
		t.Fatal(err)
	}
	br.Body.Close()
	if br.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed json must 400, got %d", br.StatusCode)
	}

	// 空 body 和坏 JSON 都不能留下垃圾 session
	list := decodeJSON[map[string][]store.Session](t, req(t, http.MethodGet, srv.URL+"/sessions", nil))
	if len(list["sessions"]) != 0 {
		t.Fatalf("invalid create must not create a session, got %d", len(list["sessions"]))
	}
}

func TestDeleteSessionCancelsRunningTurn(t *testing.T) {
	// mock 慢流:submit 后 turn 持续 running,delete 必须 cancel 它而非
	// 留 goroutine 跑到自然结束。
	ms := storetest.New(t)
	if err := ms.PutProviderProfile(context.Background(), &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models:      []store.ProviderModel{{ID: "m"}},
	}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := engine.New(ms, hub,
		registry.Static(mock.New(mock.WithScript([]string{"slow"}), mock.WithDelay(2*time.Second))), ms)
	srv := httptest.NewServer(New(eng, ms, ms, hub).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	sess := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions", map[string]string{"title": "d", "provider": "mock", "model": "m"}))
	resp := req(t, http.MethodPost, srv.URL+"/sessions/"+sess.ID+"/submit",
		map[string]string{"clientMessageID": "c1", "text": "hi"})
	resp.Body.Close()
	time.Sleep(100 * time.Millisecond) // 让 turn 进入 running

	resp = req(t, http.MethodDelete, srv.URL+"/sessions/"+sess.ID, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete must 204, got %d", resp.StatusCode)
	}

	// engine.Wait 应很快返回(turn 已被 cancel),不会等满 2s 的 mock 延迟
	waited := make(chan struct{})
	go func() { eng.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(1 * time.Second):
		t.Fatal("delete did not cancel the running turn; goroutine still streaming")
	}
}

func TestDeleteAssistantCancelsRunningTurn(t *testing.T) {
	// mock 慢流:submit 后 turn 持续 running,delete 必须 cancel 它而非
	// 留 goroutine 跑到自然结束。
	ms := storetest.New(t)
	if err := ms.PutProviderProfile(context.Background(), &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models:      []store.ProviderModel{{ID: "m"}},
	}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := engine.New(ms, hub,
		registry.Static(mock.New(mock.WithScript([]string{"slow"}), mock.WithDelay(2*time.Second))), ms)
	srv := httptest.NewServer(New(eng, ms, ms, hub).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	profile := decodeJSON[store.AssistantSnapshot](t, req(t, http.MethodPost, srv.URL+"/assistant/open", map[string]any{"locale": "en", "provider": "mock", "model": "m", "appearance": store.AssistantAppearance{"version": 1, "palette": "original", "body": "classic", "eyes": "classic", "mouth": "classic", "headwear": "antenna", "arms": "classic", "eyewear": "classic", "faceSticker": "blush"}}))
	sess := store.Session{ID: profile.Assistant.SessionID}
	resp := req(t, http.MethodPost, srv.URL+"/sessions/"+sess.ID+"/submit",
		map[string]string{"clientMessageID": "c1", "text": "hi"})
	resp.Body.Close()
	time.Sleep(100 * time.Millisecond) // 让 turn 进入 running

	resp = req(t, http.MethodDelete, srv.URL+"/assistant", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete must 204, got %d", resp.StatusCode)
	}

	// engine.Wait 应很快返回(turn 已被 cancel),不会等满 2s 的 mock 延迟
	waited := make(chan struct{})
	go func() { eng.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(1 * time.Second):
		t.Fatal("delete did not cancel the running turn; goroutine still streaming")
	}
}

func TestArchiveSessionHidesRestoresAndExpires(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(homeDir))
	server := New(eng, ms, ms, hub).WithHome(homeDir)
	handler := server.Handler(testToken, nil)
	sessionID := "sess_archive_lifecycle"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Title: "Archive", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	scratch, err := home.PrepareCodeScratch(homeDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}

	grant := filepath.Join(scratch, ".qoder", "settings.local.json")
	if err := os.Mkdir(filepath.Dir(grant), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(grant, []byte("allow"), 0600); err != nil {
		t.Fatal(err)
	}
	doRequest := func(method, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}
	if recorder := doRequest(http.MethodPost, "/sessions/"+sessionID+"/archive"); recorder.Code != http.StatusOK {
		t.Fatalf("archive status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatalf("archive removed code scratch: %v", err)
	}
	active := doRequest(http.MethodGet, "/sessions")
	if active.Code != http.StatusOK || !strings.Contains(active.Body.String(), `"sessions":[]`) {
		t.Fatalf("active sessions status=%d body=%s", active.Code, active.Body.String())
	}
	archived := doRequest(http.MethodGet, "/sessions?scope=archived")
	if archived.Code != http.StatusOK || !strings.Contains(archived.Body.String(), sessionID) {
		t.Fatalf("archived sessions status=%d body=%s", archived.Code, archived.Body.String())
	}
	if recorder := doRequest(http.MethodPost, "/sessions/"+sessionID+"/restore"); recorder.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if _, err := ms.GetSession(ctx, sessionID); err != nil {
		t.Fatalf("restored session unavailable: %v", err)
	}
	if b, err := os.ReadFile(grant); err != nil || string(b) != "allow" {
		t.Fatalf("lost CLI permission on restore: %s %v", b, err)
	}
	if recorder := doRequest(http.MethodPost, "/sessions/"+sessionID+"/archive"); recorder.Code != http.StatusOK {
		t.Fatalf("second archive status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if err := server.purgeExpiredSessionArchives(ctx, time.Now().Add(31*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	all, err := ms.ListSessions(ctx, store.SessionListOptions{Scope: store.SessionListAll})
	if err != nil || len(all) != 0 {
		t.Fatalf("expired archive was not purged: sessions=%+v err=%v", all, err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("expired archive scratch still exists: %v", err)
	}
	if _, err := home.PrepareSessionWorkspace(homeDir, sessionID); err != nil {
		t.Fatal(err)
	}
	if _, granted, err := home.ExistingCodeScratch(homeDir, sessionID); err != nil || granted {
		t.Fatalf("deleted session retained its Code grant: %v %v", granted, err)
	}
}

func TestSteerTurnRequiresExactRunningTurn(t *testing.T) {
	ctx := context.Background()
	ms := storetest.New(t)
	if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{
		ID:          "mock",
		DisplayName: "mock",
		Protocol:    "openai-compatible",
		BaseURL:     "http://127.0.0.1:11434/v1",
		Models:      []store.ProviderModel{{ID: "m"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ms.CreateSession(ctx, &store.Session{
		ID: "sess_steer", Title: "Steer", Provider: "mock", Model: "m",
	}); err != nil {
		t.Fatal(err)
	}
	hub := event.NewHub()
	eng := engine.New(ms, hub,
		registry.Static(mock.New(mock.WithScript([]string{"slow"}), mock.WithDelay(2*time.Second))), ms)
	handler := New(eng, ms, ms, hub).Handler(testToken, nil)

	submitBody := strings.NewReader(`{"clientMessageID":"client_initial","text":"initial"}`)
	submitRequest := httptest.NewRequest(http.MethodPost, "/sessions/sess_steer/submit", submitBody)
	submitRequest.Header.Set("Authorization", "Bearer "+testToken)
	submitRecorder := httptest.NewRecorder()
	handler.ServeHTTP(submitRecorder, submitRequest)
	if submitRecorder.Code != http.StatusAccepted {
		t.Fatalf("submit status=%d body=%s", submitRecorder.Code, submitRecorder.Body.String())
	}
	var submitted engine.SubmitResult
	if err := json.Unmarshal(submitRecorder.Body.Bytes(), &submitted); err != nil {
		t.Fatal(err)
	}

	queueBody := strings.NewReader(`{"clientMessageID":"client_queued","text":"queued guide"}`)
	queueRequest := httptest.NewRequest(http.MethodPost, "/sessions/sess_steer/submit", queueBody)
	queueRequest.Header.Set("Authorization", "Bearer "+testToken)
	queueRecorder := httptest.NewRecorder()
	handler.ServeHTTP(queueRecorder, queueRequest)
	if queueRecorder.Code != http.StatusAccepted || !strings.Contains(queueRecorder.Body.String(), `"queued":true`) {
		t.Fatalf("queue status=%d body=%s", queueRecorder.Code, queueRecorder.Body.String())
	}
	queuedSteerBody := strings.NewReader(`{"turnID":"` + submitted.TurnID + `"}`)
	queuedSteerRequest := httptest.NewRequest(http.MethodPost,
		"/sessions/sess_steer/queued-inputs/client_queued/steer", queuedSteerBody)
	queuedSteerRequest.Header.Set("Authorization", "Bearer "+testToken)
	queuedSteerRecorder := httptest.NewRecorder()
	handler.ServeHTTP(queuedSteerRecorder, queuedSteerRequest)
	if queuedSteerRecorder.Code != http.StatusAccepted {
		t.Fatalf("queued steer status=%d body=%s", queuedSteerRecorder.Code, queuedSteerRecorder.Body.String())
	}
	queuedInputs, err := ms.ListQueuedInputs(ctx, "sess_steer")
	if err != nil || len(queuedInputs) != 0 {
		t.Fatalf("queued steer should consume queue: %+v err=%v", queuedInputs, err)
	}

	steerBody := strings.NewReader(`{"clientMessageID":"client_steer","text":"change","parts":[{"type":"text","text":"change"}]}`)
	steerRequest := httptest.NewRequest(http.MethodPost,
		"/sessions/sess_steer/turns/"+submitted.TurnID+"/steer", steerBody)
	steerRequest.Header.Set("Authorization", "Bearer "+testToken)
	steerRecorder := httptest.NewRecorder()
	handler.ServeHTTP(steerRecorder, steerRequest)
	if steerRecorder.Code != http.StatusAccepted {
		t.Fatalf("steer status=%d body=%s", steerRecorder.Code, steerRecorder.Body.String())
	}

	wrongBody := strings.NewReader(`{"clientMessageID":"client_wrong","text":"wrong","parts":[{"type":"text","text":"wrong"}]}`)
	wrongRequest := httptest.NewRequest(http.MethodPost,
		"/sessions/sess_steer/turns/turn_wrong/steer", wrongBody)
	wrongRequest.Header.Set("Authorization", "Bearer "+testToken)
	wrongRecorder := httptest.NewRecorder()
	handler.ServeHTTP(wrongRecorder, wrongRequest)
	if wrongRecorder.Code != http.StatusConflict || !strings.Contains(wrongRecorder.Body.String(), "turn_not_active") {
		t.Fatalf("wrong turn status=%d body=%s", wrongRecorder.Code, wrongRecorder.Body.String())
	}

	_ = eng.Cancel("sess_steer")
	eng.Wait()
}

func TestDeleteSessionRemovesCodeScratch(t *testing.T) {
	ctx := context.Background()
	homeDir := t.TempDir()
	ms := storetest.New(t)
	hub := event.NewHub()
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(homeDir))
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithHome(homeDir).Handler(testToken, nil))
	t.Cleanup(srv.Close)

	sessionID := "sess_scratch_cleanup"
	if err := ms.CreateSession(ctx, &store.Session{ID: sessionID, Provider: "mock", Model: "mock", ActiveMode: store.ModeCode}); err != nil {
		t.Fatal(err)
	}
	scratch, err := home.PrepareCodeScratch(homeDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	resp := req(t, http.MethodDelete, srv.URL+"/sessions/"+sessionID, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch still exists after session deletion: %v", err)
	}
}

func TestSubmitStreamAndResume(t *testing.T) {
	srv, _ := newTestServer(t)

	sess := decodeJSON[store.Session](t, req(t, http.MethodPost, srv.URL+"/sessions", map[string]string{"title": "demo", "provider": "mock", "model": "m"}))
	eventsURL := fmt.Sprintf("%s/sessions/%s/events?token=%s", srv.URL, sess.ID, testToken)

	// live 流:先订阅再 submit
	done := make(chan []sseFrame, 1)
	go func() { done <- readSSE(t, eventsURL, "turn.completed", 5*time.Second) }()
	time.Sleep(100 * time.Millisecond)

	resp := req(t, http.MethodPost, srv.URL+"/sessions/"+sess.ID+"/submit",
		map[string]string{"clientMessageID": "c1", "text": "hi"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("want 202, got %d", resp.StatusCode)
	}

	frames := <-done
	var kinds []string
	seqs := map[string]bool{}
	var lastSeq int64
	for _, f := range frames {
		kinds = append(kinds, f.event)
		if f.id != "" {
			seq, err := strconv.ParseInt(f.id, 10, 64)
			if err != nil || seq != lastSeq+1 {
				t.Fatalf("live lifecycle sequence must be contiguous: last=%d frame=%+v frames=%+v", lastSeq, f, frames)
			}
			lastSeq = seq
			if seqs[f.id] {
				t.Fatalf("duplicate seq %s in live stream: %+v", f.id, frames)
			}
			seqs[f.id] = true
		}
		if f.event == "turn.delta" && f.id != "" {
			t.Fatalf("delta must not carry id: %+v", f)
		}
	}
	got := strings.Join(kinds, ",")
	if !strings.HasPrefix(got, "turn.started,turn.delta") || !strings.HasSuffix(got, "turn.completed") {
		t.Fatalf("unexpected live sequence: %s", got)
	}

	// 续传:after=1 只应补发 seq>1 的 lifecycle,不丢不重
	frames = readSSE(t, eventsURL+"&after=1", "turn.completed", 5*time.Second)
	if len(frames) != 1 || frames[0].event != "turn.completed" || frames[0].id != "2" {
		t.Fatalf("resume after=1 must replay exactly seq 2, got %+v", frames)
	}
	frames = readSSE(t, eventsURL+"&after=0", "turn.completed", 5*time.Second, "1")
	if len(frames) != 1 || frames[0].id != "2" {
		t.Fatalf("Last-Event-ID must replay without duplicates and override query position: %+v", frames)
	}

	// tail:无位点的全新连接不回放历史,只看到连接后的新 turn
	done2 := make(chan []sseFrame, 1)
	go func() { done2 <- readSSE(t, eventsURL, "turn.completed", 5*time.Second) }()
	time.Sleep(100 * time.Millisecond)
	resp = req(t, http.MethodPost, srv.URL+"/sessions/"+sess.ID+"/submit",
		map[string]string{"clientMessageID": "c2", "text": "again"})
	resp.Body.Close()
	for _, f := range <-done2 {
		if f.id == "1" || f.id == "2" {
			t.Fatalf("fresh connection must tail, replayed old seq %s", f.id)
		}
	}
}
