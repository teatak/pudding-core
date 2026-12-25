package api

import (
	"errors"
	"net/http"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/store"
)

func (s *Server) WithCodexAccounts(accounts *codexaccount.Service) *Server {
	s.codex = accounts
	return s
}

// Resolve defaults at selection time. A missing explicit registration must
// never redirect chat history, a review prompt or a diff to another account.
func (s *Server) bindCodexAccounts(provider string, account *string, executor *store.ExecutionModel, reviewer *store.ApprovalModel) error {
	var state *codexaccount.State
	bind := func(name string, id *string, enabled bool) error {
		if id == nil {
			return nil
		}
		if name != codexaccount.Provider {
			if *id != "" {
				return codexaccount.ErrAccountChanged
			}
			return nil
		}
		if !enabled {
			return nil
		}
		if s.codex == nil {
			if *id != "" {
				return codexaccount.ErrNotInstalled
			}
			return nil
		}
		if state == nil {
			current, err := s.codex.Status()
			if err != nil {
				return err
			}
			state = &current
		}
		if *id == "" {
			*id = state.Active
			return nil
		}
		if !state.CanUse(*id) {
			return codexaccount.ErrSignedOut
		}
		return nil
	}
	if err := bind(provider, account, true); err != nil {
		return err
	}
	if executor != nil {
		if err := bind(executor.Provider, &executor.CodexAccountID, !executor.Disabled); err != nil {
			return err
		}
	}
	if reviewer != nil {
		return bind(reviewer.Provider, &reviewer.CodexAccountID, reviewer.Enabled)
	}
	return nil
}

func (s *Server) codexAllowed(c *cart.Context) bool {
	if !engine.IsDesktopRequest(c.Request.Context()) {
		_ = localAgentFailure(c, engine.ErrLocalAgentDesktop)
		return false
	}
	if s.codex == nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "codex_unavailable"})
		return false
	}
	return true
}
func codexFailure(c *cart.Context, e error) error {
	status, code := http.StatusBadGateway, "codex_unavailable"
	switch {
	case errors.Is(e, credentialstore.ErrUnavailable):
		status, code = 503, "credential_storage_unavailable"
	case errors.Is(e, codexaccount.ErrSignedOut):
		status, code = 401, "codex_signed_out"
	case errors.Is(e, codexaccount.ErrNotInstalled):
		status, code = 409, "codex_not_installed"
	case errors.Is(e, codexaccount.ErrPlan):
		status, code = 403, "codex_plan_disabled"
	case errors.Is(e, codexaccount.ErrAccountChanged):
		status, code = 409, "codex_account_changed"
	case errors.Is(e, codexaccount.ErrLoginPending):
		status, code = 409, "codex_login_pending"
	case errors.Is(e, codexaccount.ErrRestricted):
		status, code = 403, "codex_access_restricted"
	case errors.Is(e, codexaccount.ErrLimit):
		status, code = 429, "codex_usage_limit"
	}
	c.JSON(status, map[string]string{"error": code})
	return nil
}
func (s *Server) codexStatus(c *cart.Context) error {
	if !s.codexAllowed(c) {
		return nil
	}
	state, e := s.codex.Status()
	if e != nil {
		return codexFailure(c, e)
	}
	c.JSON(200, state)
	return nil
}
func (s *Server) codexModels(c *cart.Context) error {
	if !s.codexAllowed(c) {
		return nil
	}
	items, e := s.codex.Models(c.Request.Context(), c.Request.URL.Query().Get("account"))
	if e != nil {
		return codexFailure(c, e)
	}
	c.JSON(200, map[string]any{"models": items})
	return nil
}

func (s *Server) remoteCodexAccount(c *cart.Context) error {
	c.Response.Header().Set("Cache-Control", "no-store")
	if s.codex == nil {
		c.JSON(200, codexaccount.State{Accounts: []codexaccount.Account{}})
		return nil
	}
	state, err := s.codex.Status()
	if err != nil {
		return codexFailure(c, err)
	}
	available := codexaccount.State{Installed: state.Installed, Pending: state.Pending, Accounts: []codexaccount.Account{}}
	for _, account := range state.Accounts {
		if state.Installed && account.SignedIn && account.PlanEnabled {
			available.Accounts = append(available.Accounts, account)
			if account.ID == state.Active {
				available.Active = account.ID
			}
		}
	}
	c.JSON(200, available)
	return nil
}

func (s *Server) selectCodexAccount(c *cart.Context) error {
	var input struct {
		ID string `json:"id"`
	}
	if err := decode(c, &input); err != nil || input.ID == "" {
		return badRequest(c, "invalid_request")
	}
	if s.codex == nil {
		return codexFailure(c, codexaccount.ErrNotInstalled)
	}
	if err := s.codex.Select(c.Request.Context(), input.ID); err != nil {
		return codexGrantFailure(c, err)
	}
	c.JSON(http.StatusOK, map[string]string{})
	return nil
}

// An expired Codex grant is independent of the caller's Pudding login.
func codexGrantFailure(c *cart.Context, err error) error {
	if errors.Is(err, codexaccount.ErrSignedOut) {
		c.JSON(http.StatusConflict, map[string]string{"error": "codex_signed_out"})
		return nil
	}
	return codexFailure(c, err)
}

func (s *Server) codexAccountAction(c *cart.Context) error {
	if !s.codexAllowed(c) {
		return nil
	}
	action, _ := c.Param("action")
	if action == "select" {
		return s.selectCodexAccount(c)
	}
	var input struct {
		ID string `json:"id"`
	}
	if err := decode(c, &input); err != nil {
		c.JSON(400, map[string]string{"error": "invalid_request"})
		return nil
	}
	var e error
	result := map[string]string{}
	switch action {
	case "login":
		result["authorizationURL"], e = s.codex.Start(input.ID, codexaccount.LoginPageOptions{
			Language: c.Request.Header.Get("Accept-Language"),
			Dev:      desktopOAuthReturnScheme() == "pudding-dev",
		})
	case "cancel":
		s.codex.Cancel()
	case "logout":
		e = s.codex.Logout(c.Request.Context(), input.ID)
		if e == nil && s.engine != nil {
			s.engine.CloseCodexAccount(input.ID)
		}
	default:
		c.JSON(404, map[string]string{"error": "not_found"})
		return nil
	}
	if e != nil {
		return codexFailure(c, e)
	}
	c.JSON(200, result)
	return nil
}
