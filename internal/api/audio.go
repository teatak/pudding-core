package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"runtime"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/audio/prompt"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/engine"
)

type audioBindingReq struct {
	Enabled *bool  `json:"enabled"`
	Mode    string `json:"mode,omitempty"`
}

func (s *Server) getAudioBindings(c *cart.Context) error {
	if s.voice == nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "audio_unavailable"})
		return nil
	}
	id, _ := c.Param("id")
	if _, err := s.store.GetSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	c.JSON(http.StatusOK, map[string]any{"bindings": s.voice.Snapshot()})
	return nil
}

func (s *Server) bindAudioInput(c *cart.Context) error {
	if s.voice == nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "audio_unavailable"})
		return nil
	}
	id, _ := c.Param("id")
	if _, err := s.store.GetSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	if runtime.GOOS == "windows" && !engine.IsDesktopRequest(c.Request.Context()) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "audio_unavailable"})
		return nil
	}
	var req audioBindingReq
	if err := decode(c, &req); err != nil {
		return badRequest(c, "invalid json body")
	}
	if req.Enabled == nil {
		return badRequest(c, "enabled is required")
	}
	mode, err := voice.NormalizeInputMode(voice.InputMode(req.Mode))
	if err != nil {
		return badRequest(c, "invalid input mode")
	}
	bindings, err := s.voice.BindInput(id, *req.Enabled, mode)
	return s.writeAudioBindingResult(c, bindings, err)
}

func (s *Server) writeAudioBindingResult(c *cart.Context, bindings voice.Bindings, err error) error {
	if errors.Is(err, voice.ErrSessionRequired) {
		return badRequest(c, "session id is required")
	}
	if errors.Is(err, voice.ErrInvalidInputMode) {
		return badRequest(c, "invalid input mode")
	}
	if err != nil {
		status, code := audioBindingError(err)
		c.JSON(status, map[string]string{"error": code})
		return nil
	}
	c.JSON(http.StatusOK, map[string]any{"ok": true, "bindings": bindings})
	return nil
}

func audioBindingError(err error) (int, string) {
	switch {
	case errors.Is(err, voice.ErrRawInputUnsupported):
		return http.StatusConflict, "audio_input_unsupported"
	case errors.Is(err, voice.ErrInputRouteUnavailable):
		return http.StatusServiceUnavailable, "audio_input_route_unavailable"
	case errors.Is(err, voice.ErrInputUnavailable):
		return http.StatusServiceUnavailable, "audio_input_unavailable"
	default:
		return http.StatusInternalServerError, "audio_binding_failed"
	}
}

// The initial binary reply is both the ready signal and the start chime.
// The device owns the socket from then on. Mode changes and stop still use
// the normal binding endpoint and SSE owner notifications.
func (s *Server) streamAudioInput(c *cart.Context) error {
	service, ok := s.voice.(*voice.Service)
	if runtime.GOOS != "windows" || !ok || !engine.IsDesktopRequest(c.Request.Context()) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "audio_unavailable"})
		return nil
	}
	origin := c.Request.Header.Get("Origin")
	if !isAllowedCORSOrigin(origin) {
		return badRequest(c, "invalid_origin")
	}
	id, _ := c.Param("id")
	if _, err := s.store.GetSession(c.Request.Context(), id); err != nil {
		return s.fail(c, err)
	}
	mode, err := voice.NormalizeInputMode(voice.InputMode(c.Request.URL.Query().Get("mode")))
	if err != nil {
		return badRequest(c, "invalid input mode")
	}
	u, _ := url.Parse(origin)
	conn, err := websocket.Accept(liveUpgrade{c.Response}, c.Request, &websocket.AcceptOptions{OriginPatterns: []string{u.Host}})
	if err != nil {
		return nil
	}
	_, err = service.BindDesktopInput(id, mode, conn)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	if err != nil {
		_, code := audioBindingError(err)
		_ = conn.Write(ctx, websocket.MessageText, []byte(code))
		_ = conn.CloseNow()
		return nil
	}
	if err = conn.Write(ctx, websocket.MessageBinary, prompt.Chime()); err != nil {
		_ = conn.CloseNow()
	}
	return nil
}
