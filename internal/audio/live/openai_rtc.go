package live

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/pudding-core/internal/audio/dsp/resample"
)

// Electron negotiates audio and a send-only video transceiver without opening
// the camera. Only Core authenticates the offer and supplies the session,
// including the very same Responses tools as the voice-only connection.
func (c *Client) rtcRequest(name, history, offer string) map[string]any {
	session := c.openAISetup(name, history, false)["session"].(map[string]any)
	delete(session["audio"].(map[string]any), "format")
	session["instructions"] = session["instructions"].(string) + " " + sharedView
	return map[string]any{"session": session, "transport": map[string]string{"type": "webrtc", "sdp": offer}}
}

func (c *Client) ConnectRTC(ctx context.Context, name, history string, bridge *websocket.Conn) (Session, error) {
	if !IsOpenAI(c.model) || !SupportsVideo(c.model) || !ValidModelVoice(c.model, c.voice) {
		return nil, ErrProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	bridge.SetReadLimit(128 << 10)
	kind, offer, err := bridge.Read(ctx)
	if err != nil || kind != websocket.MessageText || !strings.HasPrefix(string(offer), "v=0") {
		return nil, ErrConnection
	}
	body, err := json.Marshal(c.rtcRequest(name, history, string(offer)))
	if err != nil {
		return nil, ErrProtocol
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/live/sessions", bytes.NewReader(body))
	if err != nil {
		return nil, ErrProtocol
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrConnection
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrCredentials
	case http.StatusTooManyRequests:
		return nil, ErrQuota
	case http.StatusCreated, http.StatusOK:
	default:
		return nil, ErrConnection
	}
	var answer struct{ Transport struct{ SDP string } }
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer) != nil || answer.Transport.SDP == "" {
		return nil, ErrConnection
	}
	if err := bridge.Write(ctx, websocket.MessageText, []byte(answer.Transport.SDP)); err != nil {
		return nil, ErrConnection
	}
	bridge.SetReadLimit(4 << 20)
	s := &openAISession{Socket: &Socket{bridge}, input: resample.NewLinear(16000, 24000), rtc: true}
	ev, err := s.receive(ctx)
	if err != nil {
		return nil, err
	}
	if ev.Type != "session.started" {
		return nil, ErrConnection
	}
	return s, nil
}
