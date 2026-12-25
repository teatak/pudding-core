package codexaccount

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/teatak/pudding-core/internal/acp"
)

type upstreamError struct {
	status int
	code   string
}

func (e *upstreamError) Error() string { return http.StatusText(e.status) }
func (s *Service) request(ctx context.Context, method, endpoint string, form url.Values, bearer string, result any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, e := http.NewRequestWithContext(ctx, method, endpoint, body)
	if e != nil {
		return e
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, e := s.client.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var payload struct {
			Error json.RawMessage `json:"error"`
		}
		var code string
		if json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&payload) == nil {
			if json.Unmarshal(payload.Error, &code) != nil {
				var obj struct {
					Code string `json:"code"`
				}
				_ = json.Unmarshal(payload.Error, &obj)
				code = obj.Code
			}
		}
		return &upstreamError{resp.StatusCode, code}
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(result)
}
func (s *Service) exchange(ctx context.Context, form url.Values) (tokens, error) {
	var t tokens
	e := s.request(ctx, "POST", s.issuer+"/api/accounts/oauth/token", form, "", &t)
	if e == nil && (t.Access == "" || t.Expires <= 0) {
		e = errors.New("incomplete token response")
	}
	t.Deadline = time.Now().Add(time.Duration(t.Expires) * time.Second)
	return t, e
}
func (s *Service) revoke(ctx context.Context, id, refresh string) error {
	provider, e := oidc.NewProvider(oidc.ClientContext(ctx, s.client), s.issuer)
	if e != nil {
		return e
	}
	var info struct {
		Endpoint string `json:"revocation_endpoint"`
	}
	if e = provider.Claims(&info); e != nil {
		return e
	}
	form := url.Values{"token": {refresh}, "token_type_hint": {"refresh_token"}, "client_id": {id}}
	e = s.request(ctx, "POST", info.Endpoint, form, "", nil)
	var upstream *upstreamError
	if e != nil && (!errors.As(e, &upstream) || upstream.status >= 500) && ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		e = s.request(ctx, "POST", info.Endpoint, form, "", nil)
	}
	return e
}

func unusableRefresh(code string) bool {
	switch code {
	case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
		return true
	}
	return false
}

func (s *Service) credential(ctx context.Context, d snapshot, a *registration) (tokens, error) {
	if a == nil || a.Ref == "" {
		return tokens{}, ErrSignedOut
	}
	if !a.PlanEnabled {
		return tokens{}, ErrPlan
	}
	t, e := s.read(a)
	if e != nil {
		return t, e
	}
	remaining := time.Until(t.Deadline)
	if remaining > time.Minute || (t.Refresh == "" && remaining > 0) {
		return t, nil
	}
	if t.Refresh == "" {
		return tokens{}, s.expireGrant(d, a)
	}
	next, e := s.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {a.ID}, "refresh_token": {t.Refresh}, "resource": {s.resource}})
	if e != nil {
		var up *upstreamError
		if errors.As(e, &up) && unusableRefresh(up.code) {
			return tokens{}, s.expireGrant(d, a)
		}
		return tokens{}, e
	}
	if next.Refresh == "" {
		next.Refresh = t.Refresh
	}
	if next.Scope == "" {
		next.Scope = t.Scope
	}
	// Only the verified login ID token is used as a future sign-in hint.
	next.ID = t.ID
	if err := s.put(d, a, next); err != nil {
		return tokens{}, err
	}
	if !a.PlanEnabled {
		return tokens{}, ErrPlan
	}
	return next, nil
}

func (s *Service) expireGrant(d snapshot, a *registration) error {
	a.Ref = ""
	a.PlanEnabled = false
	if err := s.save(d); err != nil {
		return err
	}
	return ErrSignedOut
}

var ErrLimit = errors.New("codex_usage_limit")
var ErrRestricted = errors.New("codex_access_restricted")
var ErrAccountChanged = errors.New("codex_account_changed")

// Keep grant refresh serialized, but let other registrations start turns
// and renew their credentials while the catalog request is in flight.
func (s *Service) catalogCredential(ctx context.Context, id string) (tokens, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.installed() {
		return tokens{}, ErrNotInstalled
	}
	d, err := s.load()
	if err != nil {
		return tokens{}, err
	}
	return s.credential(ctx, d, d.find(id))
}

func (s *Service) Models(ctx context.Context, id string) ([]acp.CatalogModel, error) {
	t, e := s.catalogCredential(ctx, id)
	if e != nil {
		return nil, e
	}
	var response struct {
		Models []struct {
			Slug       string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
			Default    string `json:"default_reasoning_level"`
			Levels     []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if e = s.request(ctx, "GET", s.resource+"/models", nil, t.Access, &response); e != nil {
		var up *upstreamError
		if errors.As(e, &up) {
			switch {
			case up.status == 401:
				return nil, ErrSignedOut
			case up.code == "subscription_sharing_usage_limit_exceeded":
				return nil, ErrLimit
			case up.status == 403:
				return nil, ErrRestricted
			}
		}
		return nil, e
	}
	out := []acp.CatalogModel{}
	for _, m := range response.Models {
		if m.Visibility != "list" || m.Slug == "" {
			continue
		}
		entry := acp.CatalogModel{CanPlan: true, CanExecute: true, ID: m.Slug, DisplayName: m.Name, ReasoningOptions: []acp.Choice{}}
		for _, l := range m.Levels {
			if l.Effort != "" {
				entry.ReasoningOptions = append(entry.ReasoningOptions, acp.Choice{Value: l.Effort, Name: l.Effort})
				if l.Effort == m.Default {
					entry.DefaultReasoning = m.Default
				}
			}
		}
		out = append(out, entry)
	}
	if response.Models == nil {
		return nil, errors.New("missing model catalog")
	}
	return out, nil
}

// TurnCredential resolves credentials only for the registration that began this turn.
type TurnCredential struct {
	service   *Service
	accountID string
	ctx       context.Context
	cancel    context.CancelFunc
	expiresAt time.Time // last successful lookup, guarded by service.mu
}

func (c *TurnCredential) Token() (string, error) {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := c.ctx.Err(); err != nil {
		return "", err
	}
	d, err := s.load()
	if err != nil {
		return "", err
	}
	t, err := s.credential(c.ctx, d, d.find(c.accountID))
	if err != nil {
		return "", err
	}
	c.expiresAt = t.Deadline
	return t.Access, nil
}

func (c *TurnCredential) ExpiresAt() time.Time {
	c.service.mu.Lock()
	defer c.service.mu.Unlock()
	return c.expiresAt
}

// BeginTurn pins the queued registration and ties the process to its login lifetime.
func (s *Service) BeginTurn(ctx context.Context, id string) (context.Context, *TurnCredential, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return ctx, nil, nil, err
	}
	t, err := s.credential(ctx, d, d.find(id))
	if err != nil {
		return ctx, nil, nil, err
	}
	run, cancel := context.WithCancel(ctx)
	turn := &TurnCredential{service: s, accountID: id, ctx: run, cancel: cancel, expiresAt: t.Deadline}
	if s.turns == nil {
		s.turns = make(map[*TurnCredential]struct{})
	}
	s.turns[turn] = struct{}{}
	return run, turn, func() {
		cancel()
		s.mu.Lock()
		delete(s.turns, turn)
		s.mu.Unlock()
	}, nil
}
