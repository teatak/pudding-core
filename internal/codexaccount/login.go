package codexaccount

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

type attempt struct {
	listener                                            net.Listener
	timer                                               *time.Timer
	state, nonce, verifier, redirect, clientID, subject string
}

var ErrSignedOut = errors.New("codex_signed_out")
var ErrNotInstalled = errors.New("codex_not_installed")
var ErrPlan = errors.New("codex_plan_disabled")
var ErrLoginPending = errors.New("codex_login_pending")

func (s *Service) stopLocked() {
	if a := s.pending; a != nil {
		a.timer.Stop()
		a.listener.Close()
		s.pending = nil
	}
}
func (s *Service) Cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked()
	s.notice = ""
}

func (s *Service) Start(id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.installed() {
		return "", ErrNotInstalled
	}
	d, err := s.load()
	if err != nil {
		return "", err
	}
	if d.Host == "" {
		d.Host = newHost()
		if err = s.save(d); err != nil {
			return "", err
		}
	}
	a := &attempt{state: rand.Text(), nonce: rand.Text(), verifier: rand.Text() + rand.Text(), clientID: id}
	q := url.Values{"scope": {"openid profile email offline_access resource.invoke " + direct}, "response_type": {"code"}, "resource": {s.resource}, "ext_agent_host_id": {d.Host}, "state": {a.state}, "nonce": {a.nonce}, "code_challenge_method": {"S256"}}
	if id == "" {
		q.Set("client_id", "dynamic_agent_client")
		q.Set("agent_name_hint", "Pudding")
	} else {
		reg := d.find(id)
		if reg == nil {
			return "", ErrSignedOut
		}
		a.subject = reg.Subject
		q.Set("client_id", id)
		if reg.Email != "" {
			q.Set("login_hint", reg.Email)
		}
		if reg.Ref != "" {
			t, e := s.read(reg)
			if e != nil {
				return "", e
			}
			if t.ID != "" {
				q.Set("id_token_hint", t.ID)
			}
			if !reg.PlanEnabled {
				q.Set("prompt", "consent")
			}
		}
	}
	hash := sha256.Sum256([]byte(a.verifier))
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(hash[:]))
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	base := "http://" + ln.Addr().String()
	a.listener = ln
	a.redirect = base + "/auth/callback"
	q.Set("redirect_uri", a.redirect)
	s.stopLocked()
	s.notice = ""
	s.pending = a
	a.timer = time.AfterFunc(5*time.Minute, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending == a {
			s.stopLocked()
			s.notice = "expired"
		}
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/start", func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(a.state)) != 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// The retained ID token hint goes straight from loopback to the system browser.
		w.Header().Set("Location", s.issuer+"/api/accounts/authorize?"+q.Encode())
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("GET /auth/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(a.state)) != 1 {
			http.NotFound(w, r)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pending != a {
			http.Error(w, "Sign-in expired.", http.StatusGone)
			return
		}
		defer s.stopLocked()
		values := r.URL.Query()
		if reason := values.Get("error"); reason != "" {
			s.notice = "login_failed"
			if reason == "access_denied" {
				s.notice = "cancelled"
			}
		} else if err := s.complete(r.Context(), a, values); err != nil {
			s.notice = "login_failed"
		} else {
			s.notice = "connected"
		}
		if s.notice == "connected" {
			w.Write([]byte("Connected. Return to Pudding."))
		} else {
			http.Error(w, "Sign-in did not complete. Return to Pudding.", http.StatusBadRequest)
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second}
	server.SetKeepAlivesEnabled(false)
	go server.Serve(ln)
	return base + "/auth/start?state=" + url.QueryEscape(a.state), nil
}

func (s *Service) complete(ctx context.Context, a *attempt, q url.Values) error {
	id := q.Get("client_id")
	if a.clientID != "" {
		if id != "" && id != a.clientID {
			return errors.New("registration mismatch")
		}
		id = a.clientID
	}
	if id == "" || id == "dynamic_agent_client" || q.Get("code") == "" {
		return errors.New("incomplete callback")
	}
	t, e := s.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {id}, "code": {q.Get("code")}, "code_verifier": {a.verifier}, "redirect_uri": {a.redirect}, "resource": {s.resource}})
	if e != nil {
		return e
	}
	ctx = oidc.ClientContext(ctx, s.client)
	p, e := oidc.NewProvider(ctx, s.issuer)
	if e != nil {
		return e
	}
	verified, e := p.Verifier(&oidc.Config{ClientID: id}).Verify(ctx, t.ID)
	if e != nil {
		return e
	}
	if verified.Subject == "" || verified.Nonce != a.nonce || (a.subject != "" && a.subject != verified.Subject) {
		return errors.New("identity mismatch")
	}
	var claims struct {
		Email string `json:"email"`
	}
	if e = verified.Claims(&claims); e != nil {
		return e
	}
	d, e := s.load()
	if e != nil {
		return e
	}
	reg := d.find(id)
	if reg == nil {
		d.Accounts = append(d.Accounts, registration{ID: id, Subject: verified.Subject})
		reg = &d.Accounts[len(d.Accounts)-1]
	}
	if reg.Subject != verified.Subject {
		return errors.New("registration identity mismatch")
	}
	reg.Email = claims.Email
	d.Active = id
	return s.put(d, reg, t)
}
func splitScopes(scope string) []string { return strings.Fields(scope) }
