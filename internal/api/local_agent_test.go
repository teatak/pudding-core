package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/event"
	"github.com/teatak/pudding-core/internal/plugin"
	"github.com/teatak/pudding-core/internal/prompt"
	"github.com/teatak/pudding-core/internal/provider/mock"
	"github.com/teatak/pudding-core/internal/provider/registry"
	"github.com/teatak/pudding-core/internal/skill"
	"github.com/teatak/pudding-core/internal/store"
	"github.com/teatak/pudding-core/internal/store/storetest"
	"github.com/teatak/pudding-core/internal/tool"
)

func TestLocalAgentRemoteBoundary(t *testing.T) {
	srv, st := newTestServer(t)
	ctx := context.Background()
	if err := st.CreateSession(ctx, &store.Session{ID: "local", Provider: acp.Provider, Model: "flash"}); err != nil {
		t.Fatal(err)
	}
	assistant, err := st.OpenAssistant(ctx, "Puddy", "mock", "mock", store.AssistantAppearance{"version": 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ method, path, body string }{
		{"GET", "/desktop/local-agent-catalog", ""},
		{"GET", "/desktop/local-agent-quota?refresh=1", ""},
		{"GET", "/desktop/codex/account", ""},
		{"GET", "/desktop/codex/models", ""},
		{"POST", "/desktop/codex/account/login", "{}"},
		{"POST", "/desktop/codex/account/logout", "{}"},
		{"PATCH", "/sessions/" + assistant.Assistant.SessionID, `{"provider":"local_agent:antigravity","model":"flash"}`},
	} {
		t.Run(test.path+test.method, func(t *testing.T) {
			request, err := http.NewRequest(test.method, srv.URL+test.path, bytes.NewBufferString(test.body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer "+testToken)
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(engine.RequestSourceHeader, "remote")
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var body map[string]any
			_ = json.NewDecoder(response.Body).Decode(&body)
			if response.StatusCode != 403 || body["error"] != "local_agent_desktop_required" {
				t.Fatalf("%d: %+v", response.StatusCode, body)
			}
		})
	}
	if session, err := st.GetSession(ctx, assistant.Assistant.SessionID); err != nil || session.Provider != "mock" {
		t.Fatalf("remote model selection changed the assistant: %v, %v", session, err)
	}
	// Existing history remains readable remotely.
	request, _ := http.NewRequest("GET", srv.URL+"/sessions/local", nil)
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set(engine.RequestSourceHeader, "remote")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
}

func TestInteractiveLocalAgentsFromDesktopAndRemote(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	for _, cli := range []struct{ name, fixture string }{{"agy", "acp"}, {"codex", "codex"}} {
		name := cli.name
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if output, err := exec.Command("go", "build", "-o", filepath.Join(bin, name), "../engine/testdata/"+cli.fixture).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v %s", cli.name, err, output)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("LOCALAPPDATA", home)

	const accountID, accessToken = "desktop-registration", "fixture-active-account"
	cipher := credentialtest.Cipher{}
	creds := credentialstore.NewScoped(home, "codex", cipher)
	authorized := func(id, email, token string) map[string]any {
		t.Helper()
		credential, err := json.Marshal(map[string]any{"access_token": token, "deadline": time.Now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		ref, err := creds.Write(id, credential)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"id": id, "email": email, "ref": ref, "planEnabled": true}
	}
	accountState, err := json.Marshal(map[string]any{"active": accountID, "accounts": []any{
		authorized(accountID, "desktop@example.test", accessToken),
		authorized("work-registration", "work@example.test", "fixture-work-account"),
		authorized("rejected-registration", "rejected@example.test", "fixture-rejected-grant"),
		map[string]any{"id": "signed-out", "email": "private@example.test"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	accountFile := filepath.Join(home, "config", "codex-accounts.json")
	if err := os.WriteFile(accountFile, accountState, 0600); err != nil {
		t.Fatal(err)
	}

	upstream := http.DefaultTransport
	http.DefaultTransport = googleOAuthRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.openai.com" {
			return upstream.RoundTrip(r)
		}
		model := "fixture-model"
		switch r.Header.Get("Authorization") {
		case "Bearer " + accessToken:
		case "Bearer fixture-work-account":
			model = "work-model"
		case "Bearer fixture-rejected-grant":
			return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"invalid_token"}`))}, nil
		default:
			return nil, fmt.Errorf("unexpected Codex catalog request")
		}
		if r.URL.Path != "/v1/models" {
			return nil, fmt.Errorf("unexpected Codex catalog path")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			fmt.Sprintf(`{"models":[{"slug":%q,"display_name":"Fixture Codex","visibility":"list","default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low"}]}]}`, model),
		))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = upstream })

	ctx := context.Background()
	ms := storetest.New(t)
	hub := event.NewHub()
	codex := codexaccount.New(home, cipher)
	plugins := plugin.NewService(home, ms)
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(home), engine.WithCodexAccounts(codex), engine.WithPlugins(plugins))
	srv := httptest.NewServer(New(eng, ms, ms, hub).WithCodexAccounts(codex).WithPlugins(plugins).Handler(testToken, nil))
	defer srv.Close()
	defer func() { eng.Stop(); eng.Wait() }()
	requestFrom := func(t *testing.T, source, method, path string, body any, expected int, dst any) string {
		t.Helper()
		input, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(method, srv.URL+path, bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		if source == "remote" {
			req.Header.Set(engine.RequestSourceHeader, source)
		}
		response, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != expected {
			t.Fatalf("%s %s: %d %s %v", method, path, response.StatusCode, data, err)
		}
		if dst != nil && json.Unmarshal(data, dst) != nil {
			t.Fatalf("%s %s: invalid response: %s", method, path, data)
		}
		return string(data)
	}
	t.Run("independent commit drafts use only the selected model and staged changes", func(t *testing.T) {
		root := t.TempDir()
		runProjectGit(t, root, "init", "--quiet")
		for _, file := range []string{"included.txt", "unrelated.txt"} {
			if err := os.WriteFile(filepath.Join(root, file), []byte(file), 0600); err != nil {
				t.Fatal(err)
			}
		}
		runProjectGit(t, root, "add", "included.txt")
		createProjectSession(t, ms, "draft-project", "draft-session", root)
		path := "/sessions/draft-session/project/"
		var tree struct{ Roots []projectRootView }
		requestFrom(t, "desktop", "GET", path+"tree", nil, 200, &tree)
		body := map[string]string{"rootID": tree.Roots[0].ID, "language": "en"}
		path += "git/commit/draft"
		requestFrom(t, "desktop", "POST", path, body, 400, nil)
		for _, test := range []struct{ provider, model, prefix string }{{codexaccount.Provider, "fixture-model", "fixture reply"}, {acp.Provider, "pro", "pro/"}} {
			body["provider"], body["model"] = test.provider, test.model
			requestFrom(t, "remote", "POST", path, body, 403, nil)
			var result projectGitGenerateCommitMessageResp
			requestFrom(t, "desktop", "POST", path, body, 200, &result)
			if !strings.HasPrefix(result.Message, test.prefix) || !strings.Contains(result.Message, "included.txt") || strings.Contains(result.Message, "unrelated.txt") {
				t.Fatalf("wrong draft from %s: %q", test.provider, result.Message)
			}
			body["model"] = "removed"
			var failure map[string]string
			requestFrom(t, "desktop", "POST", path, body, 400, &failure)
			if failure["error"] != "no_model" {
				t.Fatalf("removed model: %v", failure)
			}
		}
		sess, err := ms.GetSession(ctx, "draft-session")
		if err != nil || sess.Model != "mock" || sess.Provider != "mock" {
			t.Fatalf("draft changed session model: %+v %v", sess, err)
		}
	})
	t.Run("agy delegates to Codex and follows up", func(t *testing.T) {
		eng.SetLocalHostEndpoint(srv.URL + "/local-agent-mcp")
		defer eng.SetLocalHostEndpoint("")
		parent := &store.Session{ID: "collaboration", Title: "Collaboration", Provider: acp.Provider, Model: "flash", ActiveMode: store.ModeWork, ModeLease: store.ModeLeaseSession, LoadedPluginIDs: []string{plugin.BuiltinSubagentID}}
		if err := ms.CreateSession(ctx, parent); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Submit(engine.WithRequestSource(ctx, "desktop"), engine.SubmitInput{SessionID: parent.ID, ClientMessageID: "dispatch", Text: "delegate to fixture Codex"}); err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		children, err := ms.ListChildSessions(ctx, parent.ID)
		if err != nil || len(children) != 1 {
			t.Fatalf("expected one Codex child, got %v, %v", children, err)
		}
		child := children[0]
		if child.Provider != codexaccount.Provider || child.Model != "fixture-model" {
			t.Fatalf("wrong model: %s/%s", child.Provider, child.Model)
		}
		page, err := ms.ListTurnsPage(ctx, child.ID, "", 3)
		if err != nil || len(page.Turns) != 2 {
			t.Fatalf("expected two turns in child: %+v, %v", page, err)
		}
		for i, want := range []string{"first answer from Codex", "second answer from resumed Codex"} {
			turn := page.Turns[i]
			receipt, err := ms.GetMessage(ctx, parent.ID, "collaboration_result_"+turn.ID)
			if turn.Status != store.TurnCompleted || err != nil || !strings.Contains(receipt.Text, want) {
				t.Fatalf("missing result %q for %s (%s): %+v %v", want, turn.ID, turn.Error, receipt, err)
			}
		}
		parentPage, err := ms.ListTurnsPage(ctx, parent.ID, "", 4)
		if err != nil || len(parentPage.Turns) != 2 || parentPage.Turns[0].Status != store.TurnCompleted || parentPage.Turns[1].Status != store.TurnCompleted || parentPage.Turns[1].ClientMessageID != "collaboration_wake_"+page.Turns[0].ID+"_" {
			t.Fatalf("expected the Codex child result to wake its Antigravity parent: %+v %v", parentPage, err)
		}
		received := false
		for _, msg := range parentPage.Turns[1].Messages {
			if msg.Role == store.RoleAssistant && msg.Text == "agy received both Codex answers" {
				received = true
			}
		}
		if !received {
			t.Fatalf("agy did not receive the follow-up: %+v", parentPage.Turns[1].Messages)
		}
		if err := codex.Select(ctx, "work-registration"); err != nil {
			t.Fatal(err)
		}
		path := "/sessions/" + child.ID
		followUp := map[string]string{"clientMessageID": "desktop-follow-up", "text": "subsession follow-up"}
		var denial struct{ Error string }
		requestFrom(t, "desktop", http.MethodPost, path+"/submit", followUp, http.StatusConflict, &denial)
		if denial.Error != "codex_account_changed" {
			t.Fatalf("switched account: %+v", denial)
		}
		switched, err := eng.Submit(engine.WithRequestSource(ctx, "desktop"), engine.SubmitInput{SessionID: parent.ID, ClientMessageID: "switched", Text: "ask Codex after account switch"})
		if err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		switchedTurn, err := ms.GetConversationTurn(ctx, parent.ID, switched.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		refused := false
		for _, msg := range switchedTurn.Messages {
			if msg.Role == store.RoleAssistant && strings.Contains(msg.Text, codexaccount.ErrAccountChanged.Error()) {
				refused = true
			}
		}
		if !refused {
			t.Fatal("follow-up did not report the changed Codex account")
		}
		if err := codex.Select(ctx, accountID); err != nil {
			t.Fatal(err)
		}
		fresh, err := eng.Submit(engine.WithRequestSource(ctx, "desktop"), engine.SubmitInput{SessionID: parent.ID, ClientMessageID: "reset", Text: "reset fixture Codex"})
		if err != nil {
			t.Fatal(err)
		}
		eng.Wait()
		after, err := ms.GetConversationTurn(ctx, parent.ID, fresh.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		hasAnswer := func(turn *store.ConversationTurn, text string) bool {
			return slices.ContainsFunc(turn.Messages, func(msg *store.Message) bool {
				return msg.Role == store.RoleAssistant && msg.Kind == store.MessageKindText && strings.Contains(msg.Text, text)
			})
		}
		if !hasAnswer(after, "fresh Codex context") {
			t.Fatalf("reset did not deliver a fresh Codex context: %+v", after.Messages)
		}
		requestFrom(t, "remote", http.MethodPost, path+"/submit", followUp, http.StatusForbidden, nil)
		if err := ms.CreateChildSession(ctx, parent.ID, &store.Session{ID: "unregistered-child", Provider: codexaccount.Provider, Model: "fixture-model"}); err != nil {
			t.Fatal(err)
		}
		requestFrom(t, "desktop", http.MethodPost, "/sessions/unregistered-child/submit", followUp, http.StatusForbidden, nil)
		requestFrom(t, "desktop", http.MethodPost, path+"/submit", followUp, http.StatusAccepted, nil)
		eng.Wait()
		direct, _, err := ms.LookupSubmission(ctx, child.ID, followUp["clientMessageID"])
		if err != nil || direct == nil || direct.Status != store.TurnCompleted {
			t.Fatalf("direct follow-up: %+v %v", direct, err)
		}
		result, err := ms.GetConversationTurn(ctx, child.ID, direct.ID)
		if err != nil || !hasAnswer(result, "second answer from resumed Codex") {
			t.Fatalf("desktop did not resume the Codex child: %+v %v", result, err)
		}
		requestFrom(t, "desktop", http.MethodPost, path+"/submit", map[string]string{"clientMessageID": "failed-child", "text": "subsession retry"}, http.StatusAccepted, nil)
		eng.Wait()
		failed, _, err := ms.LookupSubmission(ctx, child.ID, "failed-child")
		if err != nil || failed == nil || failed.Status != store.TurnFailed {
			t.Fatalf("expected a failed Codex turn to retry: %+v %v", failed, err)
		}
		var retry engine.SubmitResult
		requestFrom(t, "desktop", http.MethodPost, path+"/turns/"+failed.ID+"/retry", map[string]string{"clientMessageID": "desktop-retry"}, http.StatusAccepted, &retry)
		eng.Wait()
		result, err = ms.GetConversationTurn(ctx, child.ID, retry.TurnID)
		if err != nil || result.Status != store.TurnCompleted || result.RetryOfTurnID != failed.ID || !hasAnswer(result, "retried the original request on the resumed Codex thread") {
			t.Fatalf("desktop retry did not resume the original child: %+v %v", result, err)
		}
	})
	t.Run("Puddy opens with Codex and a desktop user switches an API child to Codex", func(t *testing.T) {
		var opened store.AssistantSnapshot
		requestFrom(t, "desktop", http.MethodPost, "/assistant/open", map[string]any{
			"locale": "en", "appearance": store.AssistantAppearance{"version": 1},
			"provider": codexaccount.Provider, "model": "fixture-model",
		}, http.StatusOK, &opened)
		if opened.Assistant == nil || opened.Assistant.SessionID == "" {
			t.Fatal("Codex did not initialize Puddy's conversation")
		}
		const parentID, parentTurn, childID = "api-parent", "api-turn", "api-child"
		if err := ms.PutProviderProfile(ctx, &store.ProviderProfile{ID: "mock", Protocol: "openai-compatible", Models: []store.ProviderModel{{ID: "mock"}}}); err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateSession(ctx, &store.Session{ID: parentID, Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ms.BeginTurn(ctx, store.BeginTurnInput{SessionID: parentID, TurnID: parentTurn, ClientMessageID: "parent", UserMessageID: "parent-input", UserText: "delegate"}); err != nil {
			t.Fatal(err)
		}
		_, err := ms.DispatchChild(ctx, store.DispatchChildInput{
			ParentSessionID: parentID, ParentTurnID: parentTurn, CallID: "api",
			Child: &store.Session{ID: childID, Provider: "mock", Model: "mock"},
			Input: store.QueueInputInput{SessionID: childID, ClientMessageID: "dispatch_" + parentTurn + "_api", Provider: "mock", Model: "mock", Text: "first task"},
		})
		if err != nil {
			t.Fatal(err)
		}
		eng.TryDrainQueued(childID)
		eng.Wait()
		initial, _, err := ms.LookupSubmission(ctx, childID, "dispatch_"+parentTurn+"_api")
		if err != nil || initial == nil || initial.Status != store.TurnCompleted || initial.Provider != "mock" {
			t.Fatalf("initial API task: %+v %v", initial, err)
		}
		requestFrom(t, "desktop", http.MethodPatch, "/sessions/"+childID, map[string]string{"provider": codexaccount.Provider, "model": "fixture-model"}, http.StatusOK, nil)
		for _, id := range []string{opened.Assistant.SessionID, childID} {
			for _, prompt := range []struct{ id, text, reply string }{
				{"codex-start", "subsession first question", "first answer from Codex"},
				{"codex-continue", "subsession follow-up", "second answer from resumed Codex"},
			} {
				requestFrom(t, "desktop", http.MethodPost, "/sessions/"+id+"/submit", map[string]string{"clientMessageID": prompt.id, "text": prompt.text}, http.StatusAccepted, nil)
				eng.Wait()
				turn, _, err := ms.LookupSubmission(ctx, id, prompt.id)
				if err != nil || turn == nil || turn.Provider != codexaccount.Provider || turn.Status != store.TurnCompleted {
					t.Fatalf("%s/%s: %+v %v", id, prompt.id, turn, err)
				}
				full, err := ms.GetConversationTurn(ctx, id, turn.ID)
				if err != nil || !slices.ContainsFunc(full.Messages, func(m *store.Message) bool { return m.Role == store.RoleAssistant && m.Text == prompt.reply }) {
					t.Fatalf("%s did not receive the Codex reply %q: %v", id, prompt.reply, err)
				}
			}
			requestFrom(t, "remote", http.MethodPost, "/sessions/"+id+"/submit", map[string]string{"clientMessageID": "remote-codex", "text": "follow up"}, http.StatusForbidden, nil)
		}
	})
	t.Run("user selects Antigravity for Puddy and an API-created child", func(t *testing.T) {
		assistant, err := ms.OpenAssistant(ctx, "Puddy", "mock", "mock", store.AssistantAppearance{"version": 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateSession(ctx, &store.Session{ID: "manual-agy-parent", Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		if err := ms.CreateChildSession(ctx, "manual-agy-parent", &store.Session{ID: "manual-agy-child", Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{assistant.Assistant.SessionID, "manual-agy-child"} {
			path := "/sessions/" + id
			requestFrom(t, "desktop", http.MethodPatch, path, map[string]string{"provider": acp.Provider, "model": "flash"}, http.StatusOK, nil)
			requestFrom(t, "desktop", http.MethodPost, path+"/submit", map[string]string{"clientMessageID": "manual", "text": "hello from user"}, http.StatusAccepted, nil)
			eng.Wait()
			page, err := ms.ListTurnsPage(ctx, id, "", 1)
			if err != nil || len(page.Turns) != 1 || page.Turns[0].Provider != acp.Provider || page.Turns[0].Status != store.TurnCompleted ||
				!slices.ContainsFunc(page.Turns[0].Messages, func(m *store.Message) bool {
					return m.Role == store.RoleAssistant && strings.Contains(m.Text, "hello from user")
				}) {
				t.Fatalf("manual Antigravity conversation %s: %+v %v", id, page, err)
			}
		}
	})
	for _, source := range []string{"desktop", "remote"} {
		t.Run(source, func(t *testing.T) {
			request := func(method, path string, body any, expected int, dst any) string {
				t.Helper()
				return requestFrom(t, source, method, path, body, expected, dst)
			}
			selectPath := "/" + source + "/codex/account/select"
			var quotaErr map[string]string
			request(http.MethodGet, "/remote/quota/antigravity?refresh=1", nil, http.StatusBadGateway, &quotaErr)
			if quotaErr["error"] == "" || quotaErr["error"] == "local_agent_desktop_required" {
				t.Fatalf("unexpected remote quota response for %s: %+v", source, quotaErr)
			}
			var accounts codexaccount.State
			raw := request(http.MethodGet, "/remote/codex/account", nil, http.StatusOK, &accounts)
			if len(accounts.Accounts) != 3 || accounts.Active != accountID || strings.Contains(raw, "private@example.test") || strings.Contains(raw, "fixture-active-account") {
				t.Fatalf("unexpected paired account list: %s", raw)
			}
			request(http.MethodPost, selectPath, map[string]string{"id": "work-registration"}, http.StatusOK, nil)
			saved, err := codex.Status()
			if err != nil || saved.Active != "work-registration" || saved.Pending {
				t.Fatalf("global account selection: %v %v", saved, err)
			}
			var workCatalog struct{ Models []acp.CatalogModel }
			request(http.MethodGet, "/remote/models/codex?account=work-registration", nil, http.StatusOK, &workCatalog)
			if len(workCatalog.Models) != 1 || workCatalog.Models[0].ID != "work-model" {
				t.Fatalf("wrong active account's models: %+v", workCatalog)
			}
			request(http.MethodGet, "/remote/models/codex?account="+accountID, nil, http.StatusConflict, nil)
			request(http.MethodPost, selectPath, map[string]string{"id": "signed-out"}, http.StatusConflict, nil)
			request(http.MethodGet, "/remote/codex/account", nil, http.StatusOK, &accounts)
			if accounts.Active != "work-registration" {
				t.Fatal("unavailable account replaced current selection")
			}
			if source == "remote" {
				request(http.MethodPost, selectPath, map[string]string{"id": "rejected-registration"}, http.StatusOK, nil)
				var failure struct{ Error string }
				request(http.MethodGet, "/remote/models/codex?account=rejected-registration", nil, http.StatusConflict, &failure)
				if failure.Error != "codex_signed_out" {
					t.Fatalf("rejected grant reported as %q", failure.Error)
				}
				request(http.MethodGet, "/remote/models/codex", nil, http.StatusOK, &workCatalog)
				if workCatalog.Models == nil || len(workCatalog.Models) != 0 {
					t.Fatalf("discovery returned models for a rejected grant: %+v", workCatalog)
				}
			}
			request(http.MethodPost, selectPath, map[string]string{"id": accountID}, http.StatusOK, nil)
			for _, test := range []struct{ provider, model, catalog, option, output, approvalOutput string }{
				{acp.Provider, "flash", "/remote/models/antigravity", "allow-this", "flash/", "allow-this"},
				{codexaccount.Provider, "fixture-model", "/remote/models/codex", "accept", "fixture reply", "approval decision accept"},
			} {
				t.Run(test.provider, func(t *testing.T) {
					if source == "remote" {
						var catalog struct{ Models []acp.CatalogModel }
						raw := request(http.MethodGet, test.catalog, nil, http.StatusOK, &catalog)
						if len(catalog.Models) == 0 || catalog.Models[0].ID != test.model || len(catalog.Models[0].ReasoningOptions) == 0 ||
							strings.Contains(raw, accountID) || strings.Contains(raw, "desktop@example.test") || strings.Contains(raw, accessToken) {
							t.Fatalf("unexpected remote catalog: %s", raw)
						}
					}
					var session store.Session
					request(http.MethodPost, "/sessions", map[string]string{"provider": test.provider, "model": test.model}, http.StatusCreated, &session)
					sessionPath := "/sessions/" + session.ID
					request(http.MethodPatch, sessionPath, map[string]string{"provider": test.provider, "model": test.model}, http.StatusOK, &session)
					submit := func(id, prompt string) string {
						t.Helper()
						var result engine.SubmitResult
						request(http.MethodPost, sessionPath+"/submit", map[string]string{"clientMessageID": id, "text": prompt}, http.StatusAccepted, &result)
						return result.TurnID
					}
					waitTurn := func(id string, status store.TurnStatus, text string) *store.ConversationTurn {
						t.Helper()
						wait, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						if err := eng.WaitSession(wait, session.ID); err != nil {
							t.Fatal(err)
						}
						turn, err := ms.GetConversationTurn(ctx, session.ID, id)
						if err != nil {
							t.Fatal(err)
						}
						var output strings.Builder
						for _, message := range turn.Messages {
							if message.Role == "assistant" {
								output.WriteString(message.Text)
							}
						}
						if turn.Status != status || !strings.Contains(output.String(), text) {
							t.Fatalf("turn %s: %s (%s), output %q", id, turn.Status, turn.Error, output.String())
						}
						return turn
					}
					waitApproval := func() string {
						t.Helper()
						for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
							var pending struct{ Approvals []approvalView }
							request(http.MethodGet, sessionPath+"/approvals", nil, http.StatusOK, &pending)
							if len(pending.Approvals) == 1 && pending.Approvals[0].ApprovalKind == engine.ApprovalKindAgentPermission {
								return pending.Approvals[0].ID
							}
						}
						t.Fatal("missing agent approval")
						return ""
					}
					waitTurn(submit("hello", "hello"), store.TurnCompleted, test.output)
					pending := submit("approve", "permission-test")
					request(http.MethodPost, sessionPath+"/approvals/"+waitApproval()+"/approve", map[string]string{"optionID": test.option}, http.StatusAccepted, nil)
					waitTurn(pending, store.TurnCompleted, test.approvalOutput)
					stopped := submit("stop", "permission-test")
					waitApproval()
					request(http.MethodPost, sessionPath+"/cancel", nil, http.StatusAccepted, nil)
					waitTurn(stopped, store.TurnCancelled, "")
					// A fresh thread lets the retry fixture fail from its own
					// input without matching an earlier approval in replayed history.
					request(http.MethodPost, "/sessions", map[string]string{"provider": test.provider, "model": test.model}, http.StatusCreated, &session)
					sessionPath = "/sessions/" + session.ID
					failed := submit("fail", "crash")
					waitTurn(failed, store.TurnFailed, "")
					var retried engine.SubmitResult
					request(http.MethodPost, sessionPath+"/turns/"+failed+"/retry", map[string]string{"clientMessageID": "retry"}, http.StatusAccepted, &retried)
					if turn := waitTurn(retried.TurnID, store.TurnCompleted, test.output); turn.RetryOfTurnID != failed {
						t.Fatalf("retry was not linked to %s: %+v", failed, turn)
					}
				})
			}
			if source == "remote" {
				assistant, err := ms.OpenAssistant(ctx, "Puddy", acp.Provider, "flash", store.AssistantAppearance{"version": 1})
				if err != nil {
					t.Fatal(err)
				}
				id := assistant.Assistant.SessionID
				desktop := engine.WithRequestSource(ctx, "desktop")
				turn, err := eng.Submit(desktop, engine.SubmitInput{SessionID: id, ClientMessageID: "first", Text: "steering-start"})
				if err != nil {
					t.Fatal(err)
				}
				queued, err := eng.Submit(desktop, engine.SubmitInput{SessionID: id, ClientMessageID: "later", Text: "keep original"})
				if err != nil || !queued.Queued {
					t.Fatalf("queue assistant input: %v %v", queued, err)
				}
				path := "/sessions/" + id
				request(http.MethodPost, path+"/turns/"+turn.TurnID+"/steer", map[string]string{"clientMessageID": "follow-up", "text": "follow up"}, http.StatusForbidden, nil)
				request(http.MethodPost, path+"/queued-inputs/later/steer", map[string]string{"turnID": turn.TurnID}, http.StatusForbidden, nil)
				request(http.MethodPatch, path+"/queued-inputs/later", map[string]string{"text": "edit"}, http.StatusForbidden, nil)
				inputs, err := ms.ListQueuedInputs(ctx, id)
				if err != nil || len(inputs) != 1 || inputs[0].Text != "keep original" || inputs[0].Status != store.QueuedInputQueued {
					t.Fatalf("assistant queue changed: %v %v", inputs, err)
				}
				request(http.MethodPatch, path+"/queued-inputs/later", map[string]string{"status": "cancelled"}, http.StatusOK, nil)
				request(http.MethodPost, path+"/cancel", nil, http.StatusAccepted, nil)
			}
		})
	}
}

func TestLocalAgentHostMCP(t *testing.T) {
	// Use the same subprocess fixture as engine tests, selected through the actual
	// standalone-install discovery path; no developer login or real model needed.
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin", "agy")
	if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", bin, "../engine/testdata/acp").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	t.Setenv("HOME", home)
	ms := storetest.New(t)
	hub := event.NewHub()
	skills := skill.NewService(home)
	plugins := plugin.NewService(home, ms)
	builtins := tool.NewBuiltinRunner(tool.WithHomeDir(home), tool.WithSkills(skills), tool.WithPluginEndpoints(plugins))
	t.Cleanup(func() { _ = builtins.Close() })
	plugins.WithBuiltinToolAvailability(builtins.ToolAvailable)
	eng := engine.New(ms, hub, registry.Static(mock.New()), ms, engine.WithAttachmentHome(home), engine.WithTools(builtins), engine.WithSkills(skills), engine.WithPlugins(plugins))
	apiServer := New(eng, ms, ms, hub).WithHome(home).WithSkills(skills).WithPlugins(plugins)
	srv := httptest.NewServer(apiServer.Handler(testToken, nil))
	defer srv.Close()
	defer func() { eng.Stop(); eng.Wait() }()
	eng.SetLocalHostEndpoint(srv.URL + "/local-agent-mcp")
	ctx := engine.WithRequestSource(context.Background(), "desktop")
	if err := ms.CreateSession(ctx, &store.Session{ID: "host", Provider: acp.Provider, Model: "flash", ActiveMode: store.ModeCode, ModeLease: store.ModeLeaseSession}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := eng.SetSessionDirectories(ctx, "host", []string{root}); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(home, "skills", "host-refresh")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeGuides := func(version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("HOST_RULE_"+version), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: host-refresh\ndescription: Test live host instructions.\n---\nHOST_SKILL_"+version), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeUserPrompt := func(content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "pudding.md"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeGuides("V1")
	writeUserPrompt("HOST_USER_V1")
	submit, err := eng.Submit(ctx, engine.SubmitInput{SessionID: "host", ClientMessageID: "one", Text: "hold"})
	if err != nil {
		t.Fatal(err)
	}
	var state *store.LocalAgentState
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		state, err = ms.GetLocalAgentState(ctx, "host", "local_agent:antigravity", "")
		if err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state == nil {
		t.Fatalf("accepted turn did not prepare an ACP session: %v", err)
	}
	// The first ACP block contains the current host instructions. Later blocks
	// can include earlier tool calls and other conversation history.
	hostPromptText := func(want int) string {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			log, err := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, line := range bytes.Split(log, []byte("\n")) {
				var msg struct {
					Method string
					Params struct{ Prompt []acp.Content }
				}
				if json.Unmarshal(line, &msg) != nil || msg.Method != "session/prompt" {
					continue
				}
				count++
				if count == want {
					if len(msg.Params.Prompt) == 0 || msg.Params.Prompt[0].Type != "text" {
						t.Fatalf("ACP prompt %d has no initial host text", want)
					}
					return msg.Params.Prompt[0].Text
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("ACP prompt %d not received", want)
		return ""
	}
	if text := hostPromptText(1); !strings.Contains(text, "HOST_RULE_V1") || !strings.Contains(text, "HOST_USER_V1") || !strings.Contains(text, `"userInstructions"`) || strings.Contains(text, "HOST_SKILL_V1") || strings.Contains(text, tool.AttachmentPresent) {
		t.Fatalf("prompt must supply current project and user rules without unselected Skills or %s: %s", tool.AttachmentPresent, text)
	}
	log, err := os.ReadFile(filepath.Join(state.CWD, "rpc.log"))
	if err != nil {
		t.Fatal(err)
	}
	secret := ""
	for _, line := range bytes.Split(log, []byte("\n")) {
		var msg struct {
			Params struct {
				Servers []acp.MCPServer `json:"mcpServers"`
			}
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		for _, server := range msg.Params.Servers {
			for _, env := range server.Env {
				if env.Name == "PUDDING_MCP_HOST_TOKEN" {
					secret = env.Value
				}
			}
		}
	}
	if secret == "" {
		t.Fatal("no scoped MCP configured")
	}
	call := func(token, method string, params any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		request, _ := http.NewRequest("POST", srv.URL+"/local-agent-mcp", bytes.NewReader(raw))
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(response.Body).Decode(&out)
		return response.StatusCode, out
	}
	if status, _ := call(testToken, "tools/list", map[string]any{}); status != 401 {
		t.Fatal("general daemon token opened scoped host")
	}
	status, initialized := call(secret, "initialize", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("host initialize: %d", status)
	}
	if instructions, _ := initialized["result"].(map[string]any)["instructions"].(string); !strings.Contains(instructions, prompt.SessionLinkInstruction) {
		t.Fatalf("host initialization omitted conversation links: %s", instructions)
	}
	status, catalog := call(secret, "tools/list", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("host catalog: %d", status)
	}
	var names []string
	var runDescription string
	for _, item := range catalog["result"].(map[string]any)["tools"].([]any) {
		def := item.(map[string]any)
		name := def["name"].(string)
		names = append(names, name)
		if name == "run_tool" {
			runDescription, _ = def["description"].(string)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"discover_tools", "run_tool"}) {
		t.Fatalf("host tools = %v", names)
	}
	for _, want := range []string{tool.AttachmentPresent, `{"scope":"antigravity","path":"<filename>"}`, `{"scope":"project"|"temp","path":"<path>"}`} {
		if !strings.Contains(runDescription, want) {
			t.Fatalf("run_tool description missing %q: %s", want, runDescription)
		}
	}
	// Wait for the user prompt to become active without sending a second prompt.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		turn, release, err := eng.AcquireLocalHost(secret)
		if err == nil {
			if turn.TurnID != submit.TurnID {
				t.Fatal("wrong turn")
			}
			release()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, params := range []any{
		// Calling a known schema never requires a preliminary catalog call.
		map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}}},
		map[string]any{"name": "discover_tools", "arguments": map[string]any{"query": "builtin_time_get_current"}},
	} {
		status, out := call(secret, "tools/call", params)
		result, ok := out["result"].(map[string]any)
		if status != 200 || !ok || result["isError"] == true {
			t.Fatalf("host call: %d %+v", status, out)
		}
	}
	// Assert the standard MCP text blocks that clients actually consume, not
	// extension fields. Selected skills and project rules must resolve from disk.
	hostText := func(name string, arguments any) string {
		t.Helper()
		status, out := call(secret, "tools/call", map[string]any{"name": name, "arguments": arguments})
		result, ok := out["result"].(map[string]any)
		if status != 200 || !ok || result["isError"] == true {
			t.Fatalf("host text: %d %+v", status, out)
		}
		var text strings.Builder
		for _, block := range result["content"].([]any) {
			if b := block.(map[string]any); b["type"] == "text" {
				text.WriteString(b["text"].(string))
			}
		}
		return text.String()
	}
	business := func(name string, args any) string {
		return hostText("run_tool", map[string]any{"tool": name, "arguments": args})
	}
	// Deliver a native artifact through the bound host. Only its receipt travels
	// back over MCP, while the transcript and HTTP attachment keep the image.
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	artifacts := filepath.Join(brain, state.AgentSessionID)
	other := filepath.Join(brain, "00000000-0000-4000-8000-000000000001")
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewGray(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{artifacts, other} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cat.png"), imageData.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	present := func(path string) map[string]any {
		t.Helper()
		status, out := call(secret, "tools/call", map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": tool.AttachmentPresent, "arguments": map[string]string{"scope": "antigravity", "path": path}}})
		if status != http.StatusOK {
			t.Fatalf("host delivery HTTP status: %d", status)
		}
		return out["result"].(map[string]any)
	}
	result := present("cat.png")
	blocks := result["content"].([]any)
	if result["isError"] == true || len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "text" {
		t.Fatalf("expected a text-only image receipt: %+v", result)
	}
	var receipt struct{ URL, AttachmentKey string }
	if err := json.Unmarshal([]byte(blocks[0].(map[string]any)["text"].(string)), &receipt); err != nil || receipt.URL == "" {
		t.Fatalf("missing delivery receipt: %v %+v", err, receipt)
	}
	savedTurn, err := ms.GetConversationTurn(ctx, "host", submit.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	var saved []store.Attachment
	for _, msg := range savedTurn.Messages {
		saved = append(saved, store.AttachmentsFromParts(msg.Parts)...)
	}
	if len(saved) != 1 || saved[0].AttachmentKey != receipt.AttachmentKey || saved[0].URL != receipt.URL {
		t.Fatalf("unexpected persisted attachments: %+v", saved)
	}
	req, _ := http.NewRequest("GET", srv.URL+receipt.URL, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	blob, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(blob, imageData.Bytes()) {
		t.Fatalf("could not open delivered image: status=%d err=%v", resp.StatusCode, err)
	}
	for _, path := range []string{filepath.Join(other, "cat.png"), "../" + filepath.Base(other) + "/cat.png"} {
		if result := present(path); result["isError"] != true {
			t.Fatalf("cross-session path accepted: %q", path)
		}
	}
	if err := os.Symlink(filepath.Join(other, "cat.png"), filepath.Join(artifacts, "link.png")); err != nil {
		t.Fatal(err)
	}
	if result := present("link.png"); result["isError"] != true {
		t.Fatal("image symlink delivered a different session's artifact")
	}
	if err := os.Rename(artifacts, artifacts+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, artifacts); err != nil {
		t.Fatal(err)
	}
	if result := present("cat.png"); result["isError"] != true {
		t.Fatal("symlinked session directory delivered a different session's artifact")
	}
	// Agents naturally search for "file read" before knowing builtin_file_read.
	// All words must match, while an exact name still selects only that tool.
	for _, query := range []string{"file read", "BuIlTiN_fIlE_rEaD", "file no-such-operation"} {
		var catalog struct{ Matches []debugMCPTool }
		if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]string{"query": query})), &catalog); err != nil {
			t.Fatal(err)
		}
		if query == "file no-such-operation" {
			if len(catalog.Matches) != 0 {
				t.Fatalf("query must match every word: %+v", catalog.Matches)
			}
			continue
		}
		found := false
		for _, match := range catalog.Matches {
			found = found || match.Name == tool.FileRead
			if query == "BuIlTiN_fIlE_rEaD" {
				if !json.Valid(match.InputSchema) {
					t.Fatalf("exact query omitted the schema: %+v", match)
				}
			} else if len(match.InputSchema) != 0 || len([]rune(match.Description)) > 160 {
				t.Fatalf("keyword discovery returned a verbose definition: %+v", match)
			}
		}
		if !found || (query == "BuIlTiN_fIlE_rEaD" && len(catalog.Matches) != 1) {
			t.Fatalf("query %q did not find the required tool: %+v", query, catalog.Matches)
		}
	}
	// Searching "session" used to return large schemas for incidental mentions
	// in descriptions, hiding the collaboration tools in native-client previews.
	var sessionCatalog struct{ Matches []debugMCPTool }
	if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]any{"query": "session", "includeInstructions": false})), &sessionCatalog); err != nil {
		t.Fatal(err)
	}
	foundSessions := map[string]bool{}
	descriptionMatches := false
	for _, match := range sessionCatalog.Matches {
		foundSessions[match.Name] = true
		if len(match.InputSchema) != 0 || len([]rune(match.Description)) > 160 {
			t.Fatalf("session keyword result is not compact: %+v", match)
		}
		if !strings.Contains(match.Name, "session") {
			descriptionMatches = true
		} else if descriptionMatches {
			t.Fatalf("name match ranked after a description-only match: %+v", sessionCatalog.Matches)
		}
	}
	if !foundSessions[tool.SessionList] || !foundSessions[tool.SessionRead] || !foundSessions[tool.SessionSend] || !descriptionMatches {
		t.Fatalf("session discovery lost eligible candidates: %+v", sessionCatalog.Matches)
	}
	var sendDescription string
	var sendSchema json.RawMessage
	for _, def := range tool.SessionDefinitions() {
		if def.Name == tool.SessionSend {
			sendDescription, sendSchema = def.Description, def.InputSchema
		}
	}
	for _, queries := range [][]string{{"session", tool.SessionSend}, {tool.SessionSend, "session"}} {
		var mixed struct{ Matches []debugMCPTool }
		if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]any{"queries": queries})), &mixed); err != nil {
			t.Fatal(err)
		}
		if len(mixed.Matches) < 2 || mixed.Matches[0].Name != tool.SessionSend {
			t.Fatalf("exact query must rank first: %+v", mixed.Matches)
		}
		sendCount := 0
		for _, match := range mixed.Matches {
			if match.Name == tool.SessionSend {
				sendCount++
				if match.Description != sendDescription || !bytes.Equal(match.InputSchema, sendSchema) {
					t.Fatalf("mixed query shortened the explicitly requested tool: %+v", match)
				}
			} else if len(match.InputSchema) != 0 || len([]rune(match.Description)) > 160 {
				t.Fatalf("mixed query expanded a keyword-only candidate: %+v", match)
			}
		}
		if sendCount != 1 {
			t.Fatalf("mixed query returned %d copies of the exact tool", sendCount)
		}
	}
	// The shared catalog used by invited-agent REST clients keeps full schemas;
	// only the local host's discovery response is shortened.
	sess, err := ms.GetSession(ctx, "host")
	if err != nil {
		t.Fatal(err)
	}
	sharedCatalog, err := apiServer.sessionToolCatalog(ctx, sess, submit.TurnID, store.ModeCode, []string{"file read"}, false)
	if err != nil {
		t.Fatal(err)
	}
	sharedMatches := sharedCatalog["matches"].([]debugMCPTool)
	if len(sharedMatches) == 0 {
		t.Fatal("shared catalog lost keyword matches")
	}
	for _, match := range sharedMatches {
		if !json.Valid(match.InputSchema) {
			t.Fatalf("shared catalog lost a full schema: %+v", match)
		}
	}
	if text := hostText("discover_tools", map[string]any{}); !strings.Contains(text, "HOST_RULE_V1") || !strings.Contains(text, "HOST_USER_V1") || !strings.Contains(text, "host-refresh") {
		t.Fatalf("initial rules or skill catalog missing: %s", text)
	}
	batchText := hostText("discover_tools", map[string]any{"queries": []string{tool.FileRead, tool.FileSlice, tool.FileRead}})
	var batchCatalog struct {
		Matches             []debugMCPTool `json:"matches"`
		ProjectInstructions *string        `json:"projectInstructions"`
		UserInstructions    *string        `json:"userInstructions"`
	}
	if err := json.Unmarshal([]byte(batchText), &batchCatalog); err != nil {
		t.Fatal(err)
	}
	if len(batchCatalog.Matches) != 2 || batchCatalog.ProjectInstructions != nil || batchCatalog.UserInstructions != nil || strings.Contains(batchText, "HOST_RULE_V1") || strings.Contains(batchText, "HOST_USER_V1") {
		t.Fatalf("unexpected batch catalog or repeated rules: %s", batchText)
	}
	batchNames := map[string]bool{}
	for _, match := range batchCatalog.Matches {
		if len(match.InputSchema) == 0 {
			t.Fatalf("batch match missing inputSchema: %+v", match)
		}
		batchNames[match.Name] = true
	}
	if !batchNames[tool.FileRead] || !batchNames[tool.FileSlice] {
		t.Fatalf("batch queries missing expected tools: %+v", batchCatalog.Matches)
	}
	tooManyQueries := make([]string, 17)
	for i := range tooManyQueries {
		tooManyQueries[i] = tool.FileRead
	}
	if status, out := call(secret, "tools/call", map[string]any{"name": "discover_tools", "arguments": map[string]any{"queries": tooManyQueries}}); status != 200 || out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("expected >16 queries rejected: %d %+v", status, out)
	} else if content, _ := json.Marshal(out["result"].(map[string]any)["content"]); !strings.Contains(string(content), "16") {
		t.Fatalf("expected max queries error detail: %s", content)
	}
	if text := business(tool.SkillRead, map[string]string{"skill_id": "host-refresh"}); strings.Count(text, "HOST_SKILL_V1") != 1 {
		t.Fatalf("skill body must be delivered once: %s", text)
	}
	writeGuides("V2")
	if text := business(tool.FileList, map[string]string{"scope": "project", "path": "."}); strings.Contains(text, "HOST_RULE_V1") || strings.Contains(text, "HOST_SKILL_V1") || !strings.Contains(text, "HOST_RULE_V2") || strings.Count(text, "HOST_SKILL_V2") != 1 {
		t.Fatalf("refreshed instructions missing or stale: %s", text)
	}
	for _, text := range []string{
		business(tool.FileList, map[string]string{"scope": "project", "path": "."}),
		hostText("discover_tools", map[string]any{"query": tool.FileRead}),
	} {
		if strings.Contains(text, "HOST_RULE_V2") || strings.Contains(text, "projectInstructions") || strings.Contains(text, "HOST_SKILL_V2") {
			t.Fatalf("unchanged instructions repeated: %s", text)
		}
	}
	if text := hostText("discover_tools", map[string]any{}); strings.Contains(text, "HOST_RULE_V1") || strings.Contains(text, "HOST_SKILL_V1") || !strings.Contains(text, "HOST_RULE_V2") || strings.Count(text, "HOST_SKILL_V2") != 1 {
		t.Fatalf("unfiltered catalog must keep returning latest rules: %s", text)
	}
	query := map[string]string{"query": tool.SkillValidate}
	if text := hostText("discover_tools", query); strings.Contains(text, `"name":"builtin_skill_validate"`) {
		t.Fatalf("unloaded plugin tool visible: %s", text)
	}
	loadArgs := map[string]string{"plugin_id": plugin.BuiltinSkillAuthoringID}
	var loaded struct{ Content string }
	if err := json.Unmarshal([]byte(business(tool.PluginLoad, loadArgs)), &loaded); err != nil || loaded.Content == "" {
		t.Fatalf("first load missing plugin document: %v", err)
	}
	for _, text := range []string{business(tool.PluginLoad, loadArgs), hostText("discover_tools", query)} {
		if strings.Contains(text, `"content":`) {
			t.Fatalf("unchanged plugin document repeated: %s", text)
		}
	}
	for range 2 {
		var catalog struct {
			Instructions map[string]struct{ Content string }
		}
		if err := json.Unmarshal([]byte(hostText("discover_tools", map[string]any{})), &catalog); err != nil {
			t.Fatal(err)
		}
		if catalog.Instructions[tool.PluginSkillReference+":"+plugin.BuiltinSkillAuthoringID].Content != loaded.Content {
			t.Fatal("unfiltered catalog did not restore the complete loaded plugin document")
		}
	}
	lightCatalogText := hostText("discover_tools", map[string]any{"includeInstructions": false})
	var lightCatalog struct {
		Tools               []string                   `json:"tools"`
		Plugins             []map[string]any           `json:"plugins"`
		Skills              []map[string]any           `json:"skills"`
		Instructions        map[string]json.RawMessage `json:"instructions"`
		ProjectInstructions *string                    `json:"projectInstructions"`
		UserInstructions    *string                    `json:"userInstructions"`
	}
	if err := json.Unmarshal([]byte(lightCatalogText), &lightCatalog); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(lightCatalog.Tools, tool.FileSearch) || len(lightCatalog.Plugins) == 0 || len(lightCatalog.Skills) == 0 {
		t.Fatalf("lightweight catalog missing tools/plugins/skills: %s", lightCatalogText)
	}
	if lightCatalog.ProjectInstructions != nil || lightCatalog.UserInstructions != nil || len(lightCatalog.Instructions) != 0 || strings.Contains(lightCatalogText, "HOST_RULE_V2") || strings.Contains(lightCatalogText, "HOST_USER_V1") {
		t.Fatalf("lightweight catalog repeated unchanged instructions: %s", lightCatalogText)
	}
	if text := hostText("discover_tools", query); !strings.Contains(text, `"name":"builtin_skill_validate"`) || !strings.Contains(text, "inputSchema") {
		t.Fatalf("loaded plugin tool unavailable: %s", text)
	}
	for _, name := range []string{"pudding_session_tools", "pudding_session_call"} {
		_, out := call(secret, "tools/call", map[string]any{"name": name, "arguments": map[string]any{}})
		result := out["result"].(map[string]any)
		if result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "unknown tool") {
			t.Fatalf("external tool %s on host: %+v", name, result)
		}
	}
	// Verify strict schema separation and rejection of mixed/unknown fields.
	for i, invalid := range []any{
		map[string]any{"name": "discover_tools", "arguments": map[string]any{"tool": "builtin_time_get_current"}},
		map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}, "query": "extra"}},
	} {
		status, out := call(secret, "tools/call", invalid)
		result, ok := out["result"].(map[string]any)
		if status != 200 || !ok || result["isError"] != true {
			t.Fatalf("expected mixed fields rejected: %d %+v", status, out)
		}
		content, _ := json.Marshal(result["content"])
		field := []string{"tool", "query"}[i]
		if !strings.Contains(string(content), "unknown field") || !strings.Contains(string(content), field) || !strings.Contains(string(content), "Example:") {
			t.Fatalf("field error and corrected example missing: %s", content)
		}
	}
	if err := eng.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
	_, out := call(secret, "tools/call", map[string]any{"name": "run_tool", "arguments": map[string]any{"tool": "builtin_time_get_current", "arguments": map[string]string{"timezone": "UTC"}}})
	if out["result"].(map[string]any)["isError"] != true {
		t.Fatal("idle host executed a call")
	}
	writeGuides("V3")
	writeUserPrompt("HOST_USER_V3")
	if _, err := eng.Submit(ctx, engine.SubmitInput{SessionID: "host", ClientMessageID: "next", Text: "hold"}); err != nil {
		t.Fatal(err)
	}
	if text := hostPromptText(2); !strings.Contains(text, "HOST_RULE_V3") || !strings.Contains(text, "HOST_USER_V3") || strings.Count(text, "HOST_SKILL_V3") != 1 || strings.Contains(text, "HOST_RULE_V2") || strings.Contains(text, "HOST_USER_V1") || strings.Contains(text, "HOST_SKILL_V2") || !strings.Contains(text, plugin.BuiltinSkillAuthoringID) || strings.Contains(text, tool.PluginSkillReference+":"+plugin.BuiltinSkillAuthoringID) || strings.Contains(text, tool.AttachmentPresent) {
		t.Fatalf("next prompt must refresh rules, user instructions, selected Skills and loaded plugins without %s: %s", tool.AttachmentPresent, text)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, release, err := eng.AcquireLocalHost(secret); err == nil {
			release()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if text := hostText("discover_tools", map[string]any{}); !strings.Contains(text, "HOST_RULE_V3") || !strings.Contains(text, "HOST_USER_V3") || !strings.Contains(text, "HOST_SKILL_V3") || strings.Contains(text, "HOST_SKILL_V2") || strings.Contains(text, "HOST_USER_V1") {
		t.Fatalf("next turn did not refresh selected instructions: %s", text)
	}
	writeUserPrompt("")
	if text := hostText("discover_tools", map[string]any{"query": tool.FileRead}); !strings.Contains(text, `"userInstructions":""`) || strings.Contains(text, "HOST_USER_V3") {
		t.Fatalf("clearing pudding.md must deliver an empty userInstructions update once: %s", text)
	}
	if text := hostText("discover_tools", map[string]any{"query": tool.FileRead}); strings.Contains(text, "userInstructions") {
		t.Fatalf("cleared userInstructions repeated unexpectedly: %s", text)
	}
	if text := hostText("discover_tools", map[string]any{}); strings.Contains(text, "userInstructions") || strings.Contains(text, "HOST_USER_V3") {
		t.Fatalf("unfiltered catalog must omit empty userInstructions: %s", text)
	}
	if err := eng.Cancel("host"); err != nil {
		t.Fatal(err)
	}
	eng.Wait()
}

func TestLocalHostToolsAttachmentGuidance(t *testing.T) {
	tools := localHostTools(false)
	var runDescription string
	for _, item := range tools {
		if item.Name == "run_tool" {
			runDescription = item.Description
			break
		}
	}
	if !strings.Contains(runDescription, tool.AttachmentPresent) || !strings.Contains(runDescription, `{"scope":"project"|"temp","path":"<path>"}`) {
		t.Fatalf("non-antigravity run_tool description missing attachment guidance: %s", runDescription)
	}
	if strings.Contains(runDescription, "antigravity") || strings.Contains(runDescription, "Antigravity") {
		t.Fatalf("non-antigravity run_tool description unexpectedly mentions antigravity: %s", runDescription)
	}
}
