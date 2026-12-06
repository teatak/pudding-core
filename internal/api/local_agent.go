package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/engine"
)

func (s *Server) localAgentCatalog(c *cart.Context) error {
	catalog, err := s.engine.LocalAgentCatalog(c.Request.Context())
	if err != nil {
		return localAgentFailure(c, err)
	}
	c.JSON(http.StatusOK, catalog)
	return nil
}

func (s *Server) localAgentQuota(c *cart.Context) error {
	return s.writeLocalAgentQuota(c, c.Request.Context())
}

func (s *Server) remoteAntigravityQuota(c *cart.Context) error {
	return s.writeLocalAgentQuota(c, engine.AllowRemoteConversation(c.Request.Context()))
}

func (s *Server) writeLocalAgentQuota(c *cart.Context, ctx context.Context) error {
	c.Response.Header().Set("Cache-Control", "no-store")
	quota, err := s.engine.LocalAgentQuota(ctx, c.Request.URL.Query().Get("refresh") == "1")
	if err == nil {
		c.JSON(http.StatusOK, quota)
		return nil
	}
	if errors.Is(err, engine.ErrLocalAgentDesktop) {
		return localAgentFailure(c, err)
	}
	code := "local_agent_quota_unavailable"
	switch {
	case errors.Is(err, acp.ErrQuotaCLIUnavailable):
		code = "local_agent_quota_cli_unavailable"
	case errors.Is(err, acp.ErrQuotaCLITooOld):
		code = "local_agent_quota_cli_too_old"
	}
	c.JSON(http.StatusBadGateway, map[string]string{"error": code})
	return nil
}

func (s *Server) remoteAntigravityModels(c *cart.Context) error {
	ctx := c.Request.Context()
	c.Response.Header().Set("Cache-Control", "no-store")
	catalog, err := s.engine.LocalAgentCatalog(engine.AllowRemoteConversation(ctx))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "local_agent_unavailable"})
		return nil
	}
	c.JSON(http.StatusOK, catalog)
	return nil
}

func (s *Server) remoteCodexModels(c *cart.Context) error {
	ctx := c.Request.Context()
	c.Response.Header().Set("Cache-Control", "no-store")
	if id := c.Request.URL.Query().Get("account"); id != "" {
		if s.codex == nil {
			return codexFailure(c, codexaccount.ErrNotInstalled)
		}
		models, err := s.codex.Models(ctx, id)
		if err != nil {
			return codexGrantFailure(c, err)
		}
		c.JSON(http.StatusOK, map[string]any{"models": models})
		return nil
	}
	models := []acp.CatalogModel{}
	if s.codex != nil {
		state, err := s.codex.Status()
		if err != nil {
			return codexFailure(c, err)
		}
		if state.Installed && state.Active != "" {
			items, err := s.codex.Models(ctx, state.Active)
			switch {
			case err == nil:
				models = items
			case errors.Is(err, codexaccount.ErrSignedOut), errors.Is(err, codexaccount.ErrNotInstalled), errors.Is(err, codexaccount.ErrPlan):
				// An unavailable desktop login leaves the browser session signed in.
			default:
				return codexFailure(c, err)
			}
		}
	}
	c.JSON(http.StatusOK, map[string]any{"models": models})
	return nil
}

func isRemoteLocalAgent(ctx context.Context, provider string) bool {
	return !engine.IsDesktopRequest(ctx) && acp.IsProvider(provider)
}

func isLocalAgentFailure(err error) bool {
	return errors.Is(err, engine.ErrLocalAgent) || errors.Is(err, engine.ErrLocalAgentDesktop) || errors.Is(err, acp.ErrSteerBlocked)
}
func localAgentFailure(c *cart.Context, err error) error {
	code, status := "local_agent_unavailable", http.StatusBadRequest
	if errors.Is(err, engine.ErrLocalAgentDesktop) {
		code, status = "local_agent_desktop_required", http.StatusForbidden
	}
	if errors.Is(err, acp.ErrSteerBlocked) {
		code, status = "local_agent_steer_blocked", http.StatusConflict
	}
	c.JSON(status, map[string]string{"error": code, "detail": err.Error()})
	return nil
}
