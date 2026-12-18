package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/acp"
	"github.com/teatak/pudding-core/internal/codexaccount"
	"github.com/teatak/pudding-core/internal/config"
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

func (s *Server) acpCatalog(c *cart.Context) error {
	query := c.Request.URL.Query()
	catalog, err := s.engine.ACPCatalog(c.Request.Context(), query.Get("provider"), query.Get("model"))
	return writeAgentCatalog(c, catalog, err)
}

func (s *Server) testAgent(c *cart.Context) error {
	if !engine.IsDesktopRequest(c.Request.Context()) {
		return localAgentFailure(c, engine.ErrLocalAgentDesktop)
	}
	var profile config.AgentProfile
	if err := decode(c, &profile); err != nil {
		return badRequest(c, "invalid agent")
	}
	catalog, err := s.engine.TestAgent(c.Request.Context(), profile)
	if invalidAgentInput(c, err) {
		return nil
	}
	return writeAgentCatalog(c, catalog, err)
}

func (s *Server) agentProfiles(c *cart.Context) error {
	if !engine.IsDesktopRequest(c.Request.Context()) {
		return localAgentFailure(c, engine.ErrLocalAgentDesktop)
	}
	c.Response.Header().Set("Cache-Control", "no-store")
	if c.Request.Method == http.MethodGet {
		profiles, err := s.config.ListAgents()
		if err != nil {
			return s.fail(c, err)
		}
		c.JSON(http.StatusOK, map[string]any{"agents": profiles})
		return nil
	}
	manager, ok := s.config.(interface {
		SaveAgent(string, config.AgentProfile) (config.AgentProfile, error)
		DeleteAgent(string) error
	})
	if !ok {
		return badRequest(c, "settings are read-only")
	}
	id, _ := c.Param("id")
	if c.Request.Method == http.MethodDelete {
		if err := manager.DeleteAgent(id); err != nil {
			return s.fail(c, err)
		}
		c.String(http.StatusNoContent, "")
		return nil
	}
	var profile config.AgentProfile
	if err := decode(c, &profile); err != nil {
		return badRequest(c, "invalid agent")
	}
	saved, err := manager.SaveAgent(id, profile)
	if errors.Is(err, config.ErrAgentConflict) {
		c.JSON(http.StatusConflict, map[string]string{"error": "agent_conflict"})
		return nil
	}
	if invalidAgentInput(c, err) {
		return nil
	}
	if errors.Is(err, config.ErrInvalidSetting) {
		return badRequest(c, err.Error())
	}
	if err != nil {
		return s.fail(c, err)
	}
	// A connection test can queue a temporary conversation before AGY is configured.
	if saved.ID == acp.Provider && saved.Enabled {
		s.engine.NotifyAgyCleanup()
	}
	c.JSON(http.StatusOK, saved)
	return nil
}

func invalidAgentInput(c *cart.Context, err error) bool {
	switch {
	case errors.Is(err, config.ErrAgentEnv):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "agent_invalid_env"})
	case errors.Is(err, config.ErrAgentThreshold):
		c.JSON(http.StatusBadRequest, map[string]string{"error": "agent_invalid_threshold"})
	default:
		return false
	}
	return true
}

func writeAgentCatalog(c *cart.Context, catalog acp.Catalog, err error) error {
	if err != nil {
		var rpc *acp.RPCError
		if errors.As(err, &rpc) && rpc.Code == -32000 {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "local_agent_auth_required", "detail": rpc.Message})
			return nil
		}
		return localAgentFailure(c, err)
	}
	c.JSON(http.StatusOK, catalog)
	return nil
}

func (s *Server) acpQuota(c *cart.Context) error {
	return s.writeACPQuota(c, c.Request.Context())
}

func (s *Server) remoteACPQuota(c *cart.Context) error {
	return s.writeACPQuota(c, engine.AllowRemoteConversation(c.Request.Context()))
}

func (s *Server) writeACPQuota(c *cart.Context, ctx context.Context) error {
	c.Response.Header().Set("Cache-Control", "no-store")
	quota, err := s.engine.ACPQuota(ctx, c.Request.URL.Query().Get("provider"))
	if err != nil {
		return quotaFailure(c, err)
	}
	c.JSON(http.StatusOK, quota)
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
	return quotaFailure(c, err)
}

func quotaFailure(c *cart.Context, err error) error {
	if errors.Is(err, engine.ErrLocalAgentDesktop) || errors.Is(err, engine.ErrLocalAgent) {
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

func (s *Server) remoteACPModels(c *cart.Context) error {
	c.Response.Header().Set("Cache-Control", "no-store")
	query := c.Request.URL.Query()
	catalog, err := s.engine.ACPCatalog(engine.AllowRemoteConversation(c.Request.Context()), query.Get("provider"), query.Get("model"))
	if errors.Is(err, engine.ErrLocalAgentDesktop) {
		return localAgentFailure(c, err)
	}
	if err != nil {
		// CLI errors may include local paths, command lines or sign-in URLs.
		var rpc *acp.RPCError
		if errors.As(err, &rpc) && rpc.Code == -32000 {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "local_agent_auth_required"})
		} else {
			c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "local_agent_unavailable"})
		}
		return nil
	}
	c.JSON(http.StatusOK, catalog)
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

func (s *Server) remoteAgentDenied(ctx context.Context, provider string) bool {
	return isRemoteLocalAgent(ctx, provider) && !s.engine.SupportsRemoteLocalAgent(strings.TrimSpace(provider))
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
