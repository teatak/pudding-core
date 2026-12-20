package api

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/audio/live"
)

// Only the active local desktop call may receive images. No attachment,
// transcript entry or persistent frame queue is created for live video.
func (s *Server) shareLiveFrame(c *cart.Context) error {
	if !s.liveAllowed(c) {
		return nil
	}
	s.liveMu.Lock()
	call := s.liveCall
	s.liveMu.Unlock()
	if call == nil || call.frames == nil || c.Request.URL.Query().Get("id") != call.state.ID || !call.connected.Load() {
		return badRequest(c, "live_inactive")
	}
	const maxFrame = 512 << 10
	if c.Request.Header.Get("Content-Type") != "image/jpeg" {
		return badRequest(c, "invalid_frame")
	}
	frame, err := io.ReadAll(io.LimitReader(c.Request.Body, maxFrame+1))
	if err != nil || len(frame) > maxFrame {
		return badRequest(c, "invalid_frame")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame))
	if err != nil || cfg.Width > 1280 || cfg.Height > 1280 {
		return badRequest(c, "invalid_frame")
	}
	// Rendezvous with the call loop. Never build up a backlog behind audio or tools.
	select {
	case call.frames <- frame:
	case <-call.end:
		return badRequest(c, "live_inactive")
	case <-c.Request.Context().Done():
		return nil
	case <-time.After(time.Second):
		return badRequest(c, "live_busy")
	}
	c.String(http.StatusNoContent, "")
	return nil
}

// Cart buffers WriteHeader. Flush the 101 before coder/websocket hijacks it.
type liveUpgrade struct{ *cart.ResponseWriter }

func (w liveUpgrade) WriteHeaderNow() { w.WriteHeaderFinal() }

func (s *Server) liveRTC(c *cart.Context) error {
	return s.joinLiveSocket(c, false)
}

func (s *Server) liveAudio(c *cart.Context) error {
	return s.joinLiveSocket(c, true)
}

func (s *Server) joinLiveSocket(c *cart.Context, audio bool) error {
	if !s.liveAllowed(c) {
		return nil
	}
	origin := c.Request.Header.Get("Origin")
	if !isAllowedCORSOrigin(origin) {
		return badRequest(c, "invalid_origin")
	}
	u, _ := url.Parse(origin)
	s.liveMu.Lock()
	call := s.liveCall
	var pending chan *websocket.Conn
	if call != nil && c.Request.URL.Query().Get("id") == call.state.ID {
		if audio {
			pending, call.audio = call.audio, nil
		} else {
			pending, call.rtc = call.rtc, nil
		}
	}
	s.liveMu.Unlock()
	if pending == nil {
		return badRequest(c, "live_inactive")
	}
	conn, err := websocket.Accept(liveUpgrade{c.Response}, c.Request, &websocket.AcceptOptions{OriginPatterns: []string{u.Host}})
	if err != nil {
		return nil
	}
	select {
	case pending <- conn:
	case <-call.end:
		conn.CloseNow()
	case <-c.Request.Context().Done():
		conn.CloseNow()
	case <-time.After(4 * time.Second):
		conn.CloseNow()
	}
	return nil
}

// Only negotiate once, before the first microphone sample. A failed peer
// connection falls back to the existing audio transport, including on redial.
func (a *assistantCall) connectRTC(ctx context.Context, client *live.Client, name, history string) (live.Session, error) {
	join := make(chan *websocket.Conn)
	a.server.liveMu.Lock()
	a.rtc = join
	a.server.liveMu.Unlock()
	defer func() { a.server.liveMu.Lock(); a.rtc = nil; a.server.liveMu.Unlock() }()
	a.state.Video = "webrtc"
	if err := a.emit(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, live.ErrConnection
	case bridge := <-join:
		socket, err := client.ConnectRTC(ctx, name, history, bridge)
		if err != nil {
			bridge.CloseNow()
		}
		return socket, err
	}
}

func (a *assistantCall) connect(ctx context.Context, client *live.Client, name, history string) (live.Session, error) {
	if a.tryRTC {
		a.tryRTC = false
		socket, err := a.connectRTC(ctx, client, name, history)
		if err == nil || ctx.Err() != nil || errors.Is(err, live.ErrCredentials) || errors.Is(err, live.ErrQuota) {
			return socket, err
		}
	}
	a.state.Video = ""
	if a.frames != nil {
		a.state.Video = "frames"
	}
	return client.Connect(ctx, name, history, a.resume)
}
