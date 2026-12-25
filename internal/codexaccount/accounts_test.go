package codexaccount

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
	"golang.org/x/net/html"
)

func TestSelectAccountWithoutRefreshToken(t *testing.T) {
	ctx := context.Background()
	for _, remaining := range []time.Duration{30 * time.Second, -time.Minute} {
		t.Run(remaining.String(), func(t *testing.T) {
			s := New(t.TempDir(), credentialtest.Cipher{})
			s.installed = func() bool { return true }
			d := snapshot{Active: "current", Accounts: []registration{{ID: "current"}, {ID: "other"}}}
			if err := s.put(d, &d.Accounts[0], tokens{Access: "current-token", Scope: direct, Deadline: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			if err := s.put(d, &d.Accounts[1], tokens{Access: "other-token", Scope: direct, Deadline: time.Now().Add(remaining)}); err != nil {
				t.Fatal(err)
			}
			err := s.Select(ctx, "other")
			state, readErr := s.Status()
			if readErr != nil || len(state.Accounts) != 2 || !state.Accounts[0].SignedIn {
				t.Fatalf("account state: %+v %v", state, readErr)
			}
			if remaining > 0 {
				if err != nil || state.Active != "other" || !state.Accounts[1].SignedIn {
					t.Fatalf("valid access before expiry: %+v %v", state, err)
				}
			} else if !errors.Is(err, ErrSignedOut) || state.Active != "current" || state.Accounts[1].SignedIn || state.Accounts[1].PlanEnabled {
				t.Fatalf("expired grant: %+v %v", state, err)
			}
		})
	}
}

func TestRunningTurnsShareRenewedCredential(t *testing.T) {
	s := New(t.TempDir(), credentialtest.Cipher{})
	var refreshes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/accounts/oauth/token" || r.FormValue("grant_type") != "refresh_token" ||
			r.FormValue("client_id") != "account" || r.FormValue("refresh_token") != "original-refresh" {
			t.Error("unexpected refresh request")
		}
		refreshes.Add(1)
		json.NewEncoder(w).Encode(tokens{Access: "renewed", Refresh: "rotated-refresh", Expires: 3600})
	}))
	defer upstream.Close()
	s.issuer = upstream.URL
	d := snapshot{Active: "account", Accounts: []registration{{ID: "account"}}}
	original := tokens{Access: "original", Refresh: "original-refresh", Scope: direct, Deadline: time.Now().Add(time.Hour)}
	if err := s.put(d, &d.Accounts[0], original); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var running []*TurnCredential
	for range 2 {
		_, credential, release, err := s.BeginTurn(ctx, d.Active)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if token, err := credential.Token(); err != nil || token != original.Access {
			t.Fatal("turn did not begin with the current credential")
		}
		running = append(running, credential)
	}
	original.Deadline = time.Now().Add(-time.Second)
	if err := s.put(d, &d.Accounts[0], original); err != nil {
		t.Fatal(err)
	}
	for _, credential := range running {
		if token, err := credential.Token(); err != nil || token != "renewed" || !credential.ExpiresAt().After(time.Now()) {
			t.Fatal("active turn did not receive the renewed credential")
		}
	}
	if n := refreshes.Load(); n != 1 {
		t.Fatalf("got %d OAuth exchanges, want one", n)
	}
}

// The fake OpenID provider signs real tokens and checks the loopback PKCE exchange.
func TestBrowserLoginAndAccountLifecycle(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	var base, nonce, challenge, redirect, issued, scope, modelError string
	revoked, grant, subject := "", "authorization_code", "subject"
	refreshes := 0
	mux := http.NewServeMux()
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	base = upstream.URL
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": base, "jwks_uri": base + "/keys", "revocation_endpoint": base + "/revoke", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{"kid": "key", "kty": "RSA", "alg": "RS256", "n": enc(key.N.Bytes()), "e": "AQAB"}}})
	})
	mux.HandleFunc("/api/accounts/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != grant || r.FormValue("client_id") != issued || r.FormValue("resource") != base+"/v1" {
			t.Error("incorrect grant parameters")
		}
		if grant == "refresh_token" {
			if r.FormValue("refresh_token") != "refresh-"+issued {
				t.Error("wrong refresh token")
			}
			refreshes++
			json.NewEncoder(w).Encode(tokens{Access: "rotated-" + issued, Refresh: "latest-" + issued, Expires: 3600})
			return
		}
		h := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if enc(h[:]) != challenge || r.FormValue("redirect_uri") != redirect {
			t.Error("incorrect PKCE or callback")
		}
		header := enc([]byte(`{"alg":"RS256","kid":"key"}`))
		claims, _ := json.Marshal(map[string]any{"iss": base, "aud": issued, "sub": subject, "email": "same@example.test", "nonce": nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()})
		payload := header + "." + enc(claims)
		digest := sha256.Sum256([]byte(payload))
		sig, e := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if e != nil {
			t.Error(e)
			return
		}
		json.NewEncoder(w).Encode(tokens{Access: "secret-" + issued, Refresh: "refresh-" + issued, ID: payload + "." + enc(sig), Expires: 2, Scope: scope})
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if modelError != "" {
			w.WriteHeader(429)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": modelError}})
			return
		}
		if r.Header.Get("Authorization") != "Bearer rotated-"+issued {
			t.Error("incorrect catalog credential")
		}
		w.Write([]byte(`{"models":[{"slug":"model-b","display_name":"B","visibility":"list","supported_reasoning_levels":[{"effort":"low"}],"default_reasoning_level":"low"},{"slug":"private","visibility":"hide"}]}`))
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) { revoked = r.FormValue("token") })
	home := t.TempDir()
	startService := func() *Service {
		s := New(home, credentialtest.Cipher{})
		s.installed = func() bool { return true }
		s.issuer = base
		s.resource = base + "/v1"
		t.Cleanup(s.Cancel)
		return s
	}
	s := startService()
	page := LoginPageOptions{Language: "en-GB", Dev: true}
	browser := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start := func(id string) url.Values {
		local, e := s.Start(id, page)
		if e != nil {
			t.Fatal(e)
		}
		resp, e := browser.Get(local)
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
		u, e := resp.Location()
		if e != nil {
			t.Fatal(e)
		}
		q := u.Query()
		nonce = q.Get("nonce")
		challenge = q.Get("code_challenge")
		redirect = q.Get("redirect_uri")
		if strings.Contains(local, "id_token") || u.Scheme+"://"+u.Host != base || !strings.HasPrefix(q.Get("ext_agent_host_id"), "urn:uuid:") {
			t.Fatal("unexpected authorization URL")
		}
		return q
	}
	callback := func(q url.Values, code int) {
		t.Helper()
		resp, e := browser.Get(redirect + "?" + q.Encode())
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("callback %d, want %d", resp.StatusCode, code)
		}
		if code == http.StatusNotFound {
			return
		}
		copy := loginPageLanguages[0]
		heading := copy.failed
		if code == http.StatusOK {
			heading = copy.connected
		} else if q.Get("error") == "access_denied" {
			heading = copy.cancelled
		}
		checkLoginPage(t, resp, copy, heading, "pudding-dev://oauth/return/codex")
	}
	finish := func(q url.Values, status int) {
		callback(url.Values{"state": {q.Get("state")}, "client_id": {issued}, "code": {"code"}}, status)
	}
	ctx := context.Background()
	s.installed = func() bool { return false }
	if _, e := s.Start("", page); !errors.Is(e, ErrNotInstalled) {
		t.Fatalf("missing CLI: %v", e)
	}
	s.installed = func() bool { return true }
	issued = "client-A"
	scope = "openid"
	q := start("")
	host := q.Get("ext_agent_host_id")
	if q.Get("client_id") != "dynamic_agent_client" || q.Get("agent_name_hint") != "Pudding" {
		t.Fatal("wrong first registration")
	}
	callback(url.Values{"state": {"wrong"}, "code": {"bad"}}, 404)
	finish(q, 200)
	if _, e := s.Models(ctx, issued); !errors.Is(e, ErrPlan) {
		t.Fatalf("identity only: %v", e)
	}
	q = start(issued)
	if q.Get("prompt") != "consent" || q.Get("id_token_hint") == "" || q.Get("agent_name_hint") != "" {
		t.Fatal("incorrect reconsent")
	}
	scope = "openid " + direct
	finish(q, 200)
	s = startService()
	q = start(issued)
	if q.Get("ext_agent_host_id") != host {
		t.Fatal("host changed after restart")
	}
	callback(url.Values{"state": {q.Get("state")}, "error": {"access_denied"}}, 400)
	state, e := s.Status()
	if e != nil || state.Active != issued || !state.Accounts[0].PlanEnabled || state.Pending || state.Notice != "cancelled" {
		t.Fatalf("cancel lost account: %+v %v", state, e)
	}
	grant = "refresh_token"
	models, e := s.Models(ctx, issued)
	if e != nil || len(models) != 1 || models[0].ID != "model-b" || models[0].DefaultReasoning != "low" {
		t.Fatalf("models: %+v %v", models, e)
	}
	if _, e = s.Models(ctx, issued); e != nil || refreshes != 1 {
		t.Fatalf("rotation: %d %v", refreshes, e)
	}
	modelError = "subscription_sharing_usage_limit_exceeded"
	if _, e = s.Models(ctx, issued); !errors.Is(e, ErrLimit) {
		t.Fatal(e)
	}
	modelError = ""
	grant = "authorization_code"
	q = start(issued)
	nonce = "wrong"
	finish(q, 400)
	q = start(issued)
	subject = "other"
	finish(q, 400)
	if state, _ := s.Status(); state.Active != issued || !state.Accounts[0].PlanEnabled {
		t.Fatal("failed returning sign-in replaced original")
	}
	issued = "client-B"
	q = start("")
	finish(q, 200)
	state, _ = s.Status()
	if len(state.Accounts) != 2 || state.Active != issued {
		t.Fatal("duplicate email merged")
	}
	issued = "client-A" // expected credential in the mock catalog
	if models, err := s.Models(ctx, issued); err != nil || len(models) != 1 {
		t.Fatalf("non-default catalog %v %v", models, err)
	}
	_, pinned, release, err := s.BeginTurn(ctx, issued)
	if err != nil {
		t.Fatal(err)
	}
	if token, err := pinned.Token(); err != nil || token != "rotated-client-A" {
		t.Fatal("queued turn switched registrations")
	}
	release()
	if _, _, _, err := s.BeginTurn(ctx, "unknown"); !errors.Is(err, ErrSignedOut) {
		t.Fatal("unknown account fell back to default")
	}
	if _, err := s.Models(ctx, "unknown"); !errors.Is(err, ErrSignedOut) {
		t.Fatal("unknown catalog fell back to default")
	}
	issued = "client-B"
	grant = "refresh_token"
	runB, credentialB, releaseB, err := s.BeginTurn(ctx, "client-B")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseB()
	savedAccounts, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	savedB, err := s.read(savedAccounts.find("client-B"))
	if err != nil {
		t.Fatal(err)
	}
	accessB, err := credentialB.Token()
	if err != nil || accessB != "rotated-client-B" || savedB.Deadline.IsZero() || !credentialB.ExpiresAt().Equal(savedB.Deadline) {
		t.Fatal("turn did not receive the renewed access token and its expiry")
	}
	if e = s.Select(ctx, "client-A"); e != nil {
		t.Fatal(e)
	}
	if saved, err := startService().Status(); err != nil || saved.Active != "client-A" || runB.Err() != nil {
		t.Fatalf("selection must persist and keep the other account's running turn: %v %v", saved, err)
	}
	if token, err := credentialB.Token(); err != nil || token != accessB {
		t.Fatal("running turn did not keep its original account")
	}
	if e = s.Select(ctx, "client-B"); e != nil {
		t.Fatal(e)
	}
	grant = "authorization_code"
	issued = "client-A"
	q = start(issued)
	finish(q, 400) // The browser returned client B's subject.
	if state, _ := s.Status(); state.Active != "client-B" {
		t.Fatal("failed account switch changed the active registration")
	}
	subject = "subject"
	q = start(issued)
	finish(q, 200)
	grant = "refresh_token"
	if _, e = s.Models(ctx, issued); e != nil {
		t.Fatal(e)
	}
	runA, credentialA, releaseA, err := s.BeginTurn(ctx, issued)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseA()
	if e = s.Logout(ctx, "client-A"); e != nil || revoked != "latest-client-A" {
		t.Fatalf("revocation: %s %v", revoked, e)
	}
	if runA.Err() != context.Canceled || runB.Err() != nil {
		t.Fatal("logout must cancel only the signed-out registration's turn")
	}
	if token, err := credentialA.Token(); token != "" || !errors.Is(err, context.Canceled) {
		t.Fatal("the signed-out turn could still fetch a credential")
	}
	state, _ = s.Status()
	raw, _ := json.Marshal(state)
	disk, _ := os.ReadFile(s.path)
	if state.Active != "client-A" || state.Accounts[0].SignedIn || !state.Accounts[1].SignedIn || strings.Contains(string(raw), "secret-") || strings.Contains(string(disk), "refresh-") {
		t.Fatal("invalid public or persisted account state")
	}
	q = start("client-A")
	if e := s.Select(ctx, "client-B"); !errors.Is(e, ErrLoginPending) {
		t.Fatalf("unfinished desktop login: %v", e)
	}
	if q.Get("client_id") != "client-A" || q.Has("id_token_hint") {
		t.Fatal("signed-out registration not retained")
	}
	s.Cancel()
	if e := s.Select(ctx, "client-B"); e != nil {
		t.Fatal(e)
	}
	if e := s.Select(ctx, "client-A"); !errors.Is(e, ErrSignedOut) {
		t.Fatalf("signed-out account: %v", e)
	}
	if saved, err := s.Status(); err != nil || saved.Active != "client-B" {
		t.Fatalf("failed selection replaced the usable account: %v %v", saved, err)
	}
}

func TestLoginPageLanguages(t *testing.T) {
	for _, copy := range loginPageLanguages {
		t.Run(copy.locale, func(t *testing.T) {
			for _, label := range []string{copy.returnLabel, copy.connected, copy.next, copy.cancelled, copy.reconnect, copy.failed, copy.expired, copy.retry} {
				if strings.TrimSpace(label) == "" {
					t.Fatal("missing login page translation")
				}
			}
			w := httptest.NewRecorder()
			LoginPageOptions{Language: copy.locale}.write(w, "expired")
			resp := w.Result()
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusGone {
				t.Fatalf("expired login returned %d", resp.StatusCode)
			}
			checkLoginPage(t, resp, copy, copy.expired, "pudding://oauth/return/codex")
		})
	}
}

func checkLoginPage(t *testing.T, resp *http.Response, copy loginPageCopy, heading, returnURL string) {
	t.Helper()
	if resp.Header.Get("Content-Type") != "text/html; charset=utf-8" || resp.Header.Get("Content-Language") != copy.locale {
		t.Fatalf("unexpected page type or language: %v", resp.Header)
	}
	doc, err := html.Parse(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var title, label, href string
	for n := range doc.Descendants() {
		if n.Type != html.ElementNode || (n.Data != "h1" && n.Data != "a") {
			continue
		}
		var content strings.Builder
		for child := range n.Descendants() {
			if child.Type == html.TextNode {
				content.WriteString(child.Data)
			}
		}
		if n.Data == "h1" {
			title = strings.TrimSpace(content.String())
			continue
		}
		label = strings.TrimSpace(content.String())
		for _, attr := range n.Attr {
			if attr.Key == "href" {
				href = attr.Val
			}
		}
	}
	if title != heading || label != copy.returnLabel || href != returnURL {
		t.Fatalf("unexpected heading %q or return action %q (%q)", title, label, href)
	}
}

func TestResolveExecutableWindowsAndUnix(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	localAppData := filepath.Join(root, "AppData", "Local")
	appData := filepath.Join(root, "AppData", "Roaming")

	npmCmd := filepath.Join(appData, "npm", "codex.cmd")
	if err := os.MkdirAll(filepath.Dir(npmCmd), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npmCmd, []byte("@echo off\r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := resolveExecutable("windows", home, localAppData, appData, npmCmd, os.Stat); got != "" {
		t.Fatalf("windows .cmd shim should be ignored, got %q", got)
	}

	officialExe := filepath.Join(localAppData, "Programs", "OpenAI", "Codex", "bin", "codex.exe")
	if err := os.MkdirAll(filepath.Dir(officialExe), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(officialExe, []byte("exe"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := resolveExecutable("windows", home, localAppData, appData, npmCmd, os.Stat); got != officialExe {
		t.Fatalf("windows official installer fallback = %q, want %q", got, officialExe)
	}

	pathBin := filepath.Join(root, "custom", "codex.exe")
	if got := resolveExecutable("windows", home, localAppData, appData, pathBin, os.Stat); got != pathBin {
		t.Fatalf("PATH executable should take priority: got %q, want %q", got, pathBin)
	}

	unixBin := filepath.Join(home, ".local", "bin", "codex")
	// Windows filesystems do not expose Unix execute bits through os.Chmod.
	files := fstest.MapFS{".local/bin/codex": {Mode: 0644}}
	stat := func(path string) (os.FileInfo, error) {
		name, err := filepath.Rel(home, path)
		if err != nil {
			return nil, err
		}
		return files.Stat(filepath.ToSlash(name))
	}
	if got := resolveExecutable("linux", home, "", "", "", stat); got != "" {
		t.Fatalf("non-executable unix fallback should be ignored, got %q", got)
	}
	files[".local/bin/codex"].Mode = 0755
	if got := resolveExecutable("linux", home, "", "", "", stat); got != unixBin {
		t.Fatalf("executable unix fallback = %q, want %q", got, unixBin)
	}
}
