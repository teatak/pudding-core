package api

import (
	"errors"
	"net/http"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/engine"
)

func (s *Server) WithCodexAccounts(accounts *codexaccount.Service) *Server {
	s.codex = accounts
	return s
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
func (s *Server) codexAccountAction(c *cart.Context) error {
	if !s.codexAllowed(c) {
		return nil
	}
	var input struct {
		ID string `json:"id"`
	}
	if err := decode(c, &input); err != nil {
		c.JSON(400, map[string]string{"error": "invalid_request"})
		return nil
	}
	action, _ := c.Param("action")
	var e error
	result := map[string]string{}
	switch action {
	case "login":
		result["authorizationURL"], e = s.codex.Start(input.ID)
	case "cancel":
		s.codex.Cancel()
	case "logout":
		e = s.codex.Logout(c.Request.Context(), input.ID)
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
