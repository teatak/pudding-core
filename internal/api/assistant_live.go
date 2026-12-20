package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/audio/driver"
	"github.com/teatak/pudding-core/internal/audio/live"
	"github.com/teatak/pudding-core/internal/audio/voice"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/credentialstore"
	"github.com/teatak/pudding-core/internal/engine"
	"github.com/teatak/pudding-core/internal/store"
)

// Only the local desktop owns the physical devices. The renderer holds
// the streaming request open for the lifetime of the call, even off-page.
func (s *Server) liveAllowed(c *cart.Context) bool {
	_, ok := s.voice.(*voice.Service)
	if (runtime.GOOS == "darwin" || runtime.GOOS == "windows") && ok && engine.IsDesktopRequest(c.Request.Context()) {
		return true
	}
	c.JSON(http.StatusForbidden, map[string]string{"error": "live_unavailable"})
	return false
}

func (s *Server) assistantLiveProfiles(c *cart.Context) error {
	if !s.liveAllowed(c) {
		return nil
	}
	profiles, err := s.config.ListProviderProfiles(c.Request.Context())
	if err != nil {
		return s.fail(c, err)
	}
	list := []map[string]string{}
	for _, p := range profiles {
		if provider := live.Provider(p); provider != "" {
			list = append(list, map[string]string{"id": p.ProfileID(), "name": p.DisplayName, "provider": provider})
		}
	}
	c.Response.Header().Set("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{
		"profiles": list, "voices": live.Voices(),
		"openaiVoices": live.OpenAIVoices(), "openaiToolModels": live.OpenAIToolModels(),
	})
	return nil
}

// Model discovery runs separately from loading the local profiles so that
// opening settings and redial never have to wait on either provider.
func (s *Server) assistantLiveModels(c *cart.Context) error {
	if !s.liveAllowed(c) {
		return nil
	}
	id := c.Request.URL.Query().Get("profileID")
	if id == "" {
		return badRequest(c, "invalid_input")
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	p, err := s.config.GetProviderProfile(ctx, id)
	if err != nil || !live.Eligible(p) {
		return s.liveCredentialError(c, err)
	}
	models, err := live.ListModels(ctx, p)
	if err != nil || len(models) == 0 {
		// Keep the last usable catalog in the desktop. Provider errors can contain credentials.
		c.JSON(http.StatusBadGateway, map[string]string{"error": "live_catalog_unavailable"})
		return nil
	}
	c.Response.Header().Set("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{"models": models})
	return nil
}

func (s *Server) liveCredentialError(c *cart.Context, err error) error {
	if errors.Is(err, credentialstore.ErrUnavailable) {
		return s.fail(c, err)
	}
	return badRequest(c, "live_credentials")
}

func (s *Server) previewAssistantLive(c *cart.Context) error {
	if !s.liveAllowed(c) {
		return nil
	}
	var in struct{ ProfileID, Model, Voice, Language string }
	if decode(c, &in) != nil || in.ProfileID == "" || !live.Supported(in.Model) || !live.ValidModelVoice(in.Model, in.Voice) {
		return badRequest(c, "invalid_input")
	}
	ctx := c.Request.Context()
	p, err := s.config.GetProviderProfile(ctx, in.ProfileID)
	if err != nil || !live.Matches(p, in.Model) {
		return s.liveCredentialError(c, err)
	}
	pcm, err := live.New(p.APIKey, in.Model, in.Voice, "minimal", in.Language).Preview(ctx)
	if err != nil {
		return badRequest(c, err.Error())
	}
	c.Response.Header().Set("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{"pcm": pcm})
	return nil
}

type liveState struct {
	Video            string             `json:"video,omitempty"`
	AudioDiagnostics string             `json:"audioDiagnostics,omitempty"`
	ID               string             `json:"id"`
	Phase            string             `json:"phase"`
	Error            string             `json:"error,omitempty"`
	Seconds          int                `json:"seconds"`
	Muted            bool               `json:"muted"`
	Speaking         bool               `json:"speaking"`
	Thinking         bool               `json:"thinking,omitempty"`
	Level            float64            `json:"level"`
	User             string             `json:"user"`
	Answer           string             `json:"answer"`
	Receipt          string             `json:"receipt"`
	TurnIDs          []string           `json:"turnIDs,omitempty"`
	Activities       []liveActivity     `json:"activities,omitempty"`
	NewCaptures      []store.Attachment `json:"newCaptures,omitempty"`
}

type assistantCall struct {
	frames          chan []byte
	tryRTC          bool
	audio           chan *websocket.Conn // guarded by server.liveMu
	rtc             chan *websocket.Conn // guarded by server.liveMu
	diagnosticAudio *voice.LiveStream
	server          *Server
	sessionID       string
	cancel          context.CancelFunc
	controls        chan string
	connected       atomic.Bool
	end             chan struct{}
	keepNotes       bool
	assistantName   string
	resume          string
	state           liveState
	started         time.Time
	dialogue        liveDialogue
	writeState      func(liveState) error
}

// The local stream is ordered and lasts for the entire call, including Gemini
// reconnects. Send each new attachment once, not on every audio level update.
func (a *assistantCall) emit() error {
	state := a.state
	if a.diagnosticAudio != nil {
		if a.diagnosticAudio.DiagnosticsFailed() {
			state.AudioDiagnostics = "failed"
		} else if state.Phase == "connected" {
			state.AudioDiagnostics = "recording"
		}
	}
	for _, w := range a.dialogue.work {
		state.Activities = append(state.Activities, w.activities...)
	}
	if err := a.writeState(state); err != nil {
		return err
	}
	a.state.NewCaptures = nil
	return nil
}

func (s *Server) controlAssistantLive(c *cart.Context) error {
	if !s.liveAllowed(c) {
		return nil
	}
	var in struct{ ID, Action string }
	if decode(c, &in) != nil {
		return badRequest(c, "invalid_json")
	}
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	call := s.liveCall
	if call == nil || in.ID != call.state.ID {
		return badRequest(c, "live_inactive")
	}
	switch in.Action {
	case "end":
		select {
		case <-call.end:
			return nil
		default:
			close(call.end)
		}
		if !call.connected.Load() {
			call.cancel()
		}
	case "mute", "unmute", "interrupt":
		select {
		case call.controls <- in.Action:
		default:
			return badRequest(c, "live_busy")
		}
	default:
		return badRequest(c, "invalid_action")
	}
	c.String(http.StatusNoContent, "")
	return nil
}

func (s *Server) startAssistantLive(c *cart.Context) error {
	if !s.liveAllowed(c) {
		return nil
	}
	var in struct {
		SessionID, ProfileID, ReplaceOwner, Model, ToolModel, Voice, ThinkingLevel, Language string
		History, KeepNotes, WebRTC                                                           bool
	}
	if decode(c, &in) != nil || in.SessionID == "" || in.ProfileID == "" || !live.Supported(in.Model) || !live.ValidModelVoice(in.Model, in.Voice) || !live.ValidThinkingLevel(in.Model, in.ThinkingLevel) {
		return badRequest(c, "invalid_input")
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	snapshot, err := s.store.GetAssistant(ctx)
	if err != nil {
		return s.fail(c, err)
	}
	if snapshot.Assistant == nil || snapshot.Assistant.SessionID != in.SessionID {
		return badRequest(c, "invalid_assistant")
	}
	p, err := s.config.GetProviderProfile(ctx, in.ProfileID)
	if err != nil || !live.Matches(p, in.Model) {
		return s.liveCredentialError(c, err)
	}
	client := live.New(p.APIKey, in.Model, in.Voice, in.ThinkingLevel, in.Language)
	if in.ToolModel != "" && client.SetToolModel(in.ToolModel) != nil {
		return badRequest(c, "invalid_input")
	}
	call := &assistantCall{
		server: s, sessionID: in.SessionID, assistantName: snapshot.Assistant.Name, cancel: cancel, controls: make(chan string, 4),
		state: liveState{ID: store.NewID("live"), Phase: "connecting"}, end: make(chan struct{}), keepNotes: in.KeepNotes,
	}
	var device chan *websocket.Conn
	if runtime.GOOS == "windows" {
		device = make(chan *websocket.Conn)
		call.audio = device
	}
	// The Windows device socket transports PCM independently of provider video.
	if live.IsOpenAI(in.Model) {
		call.tryRTC = in.WebRTC && live.SupportsVideo(in.Model)
	} else {
		call.frames = make(chan []byte)
	}
	s.liveMu.Lock()
	if s.liveCall != nil {
		s.liveMu.Unlock()
		return badRequest(c, "live_busy")
	}
	s.liveCall = call
	s.liveMu.Unlock()
	defer func() { s.liveMu.Lock(); s.liveCall = nil; s.liveMu.Unlock() }()

	c.Response.Header().Set("Cache-Control", "no-store")
	c.Response.Header().Set("Content-Type", "application/x-ndjson")
	encoder := json.NewEncoder(c.Response)
	call.writeState = func(state liveState) error {
		if err := encoder.Encode(state); err != nil {
			cancel()
			return err
		}
		c.Response.Flush()
		return nil
	}
	if call.emit() != nil {
		return nil
	}
	err = withLiveDevice(ctx, device, func(ctx context.Context) error {
		return call.run(ctx, s.voice.(*voice.Service), client, snapshot, in.History, in.ReplaceOwner)
	})
	if call.state.Phase != "summarizing" && !call.started.IsZero() {
		call.state.Seconds = int(time.Since(call.started).Seconds())
	}
	call.state.Phase = "ended"
	call.state.Thinking = false
	call.state.Speaking = false
	call.state.Level = 0
	if ctx.Err() == nil && err != nil {
		call.state.Phase = "failed"
		switch {
		case errors.Is(err, voice.ErrLiveVAD):
			call.state.Error = "live_vad"
		case errors.Is(err, voice.ErrInputBusy):
			call.state.Error = "live_busy"
		case errors.Is(err, errLiveRecord), errors.Is(err, live.ErrQuota), errors.Is(err, live.ErrCredentials), errors.Is(err, live.ErrConnection), errors.Is(err, live.ErrProtocol):
			call.state.Error = err.Error()
		default:
			call.state.Error = "live_device"
		}
	}
	if !call.started.IsZero() {
		if err := call.record(context.WithoutCancel(ctx), snapshot.Assistant.Name); err != nil {
			call.state.Phase = "failed"
			call.state.Error = errLiveRecord.Error()
		}
	}
	return call.emit()
}

func withLiveDevice(ctx context.Context, device <-chan *websocket.Conn, run func(context.Context) error) error {
	if device == nil {
		return run(ctx)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return voice.ErrInputUnavailable
	case conn := <-device:
		defer conn.CloseNow()
		ctx, fail := context.WithCancelCause(ctx)
		defer fail(nil)
		err := run(driver.WithDesktopStream(ctx, conn, fail))
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
}

var errLiveRecord = errors.New("live_record")

func (a *assistantCall) run(ctx context.Context, service *voice.Service, client *live.Client, snapshot *store.AssistantSnapshot, history bool, replace string) error {
	var background string
	if history {
		data, err := a.background(ctx, snapshot, "")
		if err != nil {
			return live.ErrConnection
		}
		b, _ := json.Marshal(data)
		background = "Background only, not a request:\n" + string(b)
	}
	if err := a.prepareTools(ctx, client); err != nil {
		return live.ErrProtocol
	}
	audio, err := service.StartLive(ctx, a.sessionID, replace)
	if err != nil {
		return err
	}
	defer audio.Close()
	retry := 0
	for ctx.Err() == nil {
		socket, err := a.connect(ctx, client, snapshot.Assistant.Name, background)
		if err == nil {
			first := a.started.IsZero()
			if first {
				if err := a.beginRecord(ctx); err != nil {
					socket.Close()
					return errLiveRecord
				}
				a.started = time.Now()
				settings, settingsErr := a.server.config.Settings(ctx)
				if settingsErr != nil {
					slog.Warn("could not read live audio diagnostics preference", "error", settingsErr)
				} else if settings[config.SettingDeveloperLiveAudioDiagnostics] == "true" {
					audio.StartDiagnostics()
					a.diagnosticAudio = audio
				}
			}
			audio.Pause(a.state.Muted)
			if first {
				audio.Chime()
			}
			a.state.Phase = "connected"
			before := time.Now()
			a.connected.Store(true)
			if a.state.Muted {
				err = socket.SetMuted(ctx, true)
			}
			if err == nil {
				err = a.exchange(ctx, audio, socket)
			}
			a.connected.Store(false)
			// A lost connection after a confirmed hang-up must not redial.
			if a.dialogue.hangup != nil && errors.Is(err, live.ErrConnection) {
				socket.Close()
				return nil
			}
			select {
			case <-a.end:
				err = nil
			default:
			}
			if ctx.Err() != nil || !errors.Is(err, live.ErrConnection) {
				audio.Close()
				socket.Close()
				return err
			}
			a.dialogue.resetUtterance()
			audio.Pause(true)
			audio.Interrupt()
			socket.Close()
			if time.Since(before) > 30*time.Second {
				retry = 0
			}
		}
		if !errors.Is(err, live.ErrConnection) || retry >= 2 || a.started.IsZero() {
			return err
		}
		retry++
		a.state.Video = ""
		a.state.Phase = "reconnecting"
		a.state.Thinking = false
		a.state.Speaking = false
		a.state.Level = 0
		if err = a.emit(); err != nil {
			return err
		}
		select {
		case <-audio.Done():
			return voice.ErrInputUnavailable
		case <-time.After(time.Duration(retry) * 500 * time.Millisecond):
		}
	}
	return ctx.Err()
}

// Some Live models complete the tool turn before streaming a separate
// farewell. Don't treat that first turnComplete as the end of playback.
type liveHangup struct {
	requested          time.Time
	hasAudio, complete bool
}

func (h *liveHangup) observe(ev live.Event) {
	for _, part := range ev.ServerContent.ModelTurn.Parts {
		if len(part.InlineData.Data) > 0 {
			h.hasAudio = true
			h.complete = false
			break
		}
	}
	if ev.ServerContent.TurnComplete {
		h.complete = ev.InteractionDone()
	}
}

func (h *liveHangup) ready(now time.Time, playing bool) bool {
	elapsed := now.Sub(h.requested)
	// A silent farewell and a missing final event must both release the mic.
	return elapsed >= 8*time.Second || (!playing && h.complete && (h.hasAudio || elapsed >= 2500*time.Millisecond))
}

// Bridge brief gaps between audio packets for the UI only. Echo control,
// work notifications and hang-up still depend on actual playback.
type liveSpeechIndicator struct {
	lastAudio time.Time
	complete  bool
}

func (s *liveSpeechIndicator) speaking(now time.Time, playing bool) bool {
	if s.lastAudio.IsZero() {
		return false // No model audio yet (e.g. the connection chime).
	}
	if playing {
		s.lastAudio = now
		return true
	}
	return !s.complete && now.Sub(s.lastAudio) < 500*time.Millisecond
}

func (a *assistantCall) exchange(ctx context.Context, audio *voice.LiveStream, socket live.Session) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan live.Event)
	failure := make(chan error, 1)
	go func() {
		for {
			ev, err := socket.Read(ctx)
			if err != nil {
				failure <- err
				return
			}
			select {
			case events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	tick := time.NewTicker(125 * time.Millisecond)
	defer tick.Stop()
	d := &a.dialogue
	duplex, fullDuplex := socket.(live.DuplexSession)
	d.duplex = fullDuplex
	defer d.stopTool()
	quietAfter := time.Now()
	skipOutput := false
	newOutput := true
	var speech liveSpeechIndicator
	var nextFrame time.Time
	interruptPlayback := func() {
		audio.Interrupt()
		speech = liveSpeechIndicator{}
	}
	if err := a.emit(); err != nil {
		return err
	}
	finish := func() error {
		d.stopTool()
		a.state.Seconds = int(time.Since(a.started).Seconds())
		audio.Close()
		if len(a.dialogue.transcript) > 0 {
			a.state.Speaking = false
			a.state.Level = 0
			a.state.Phase = "summarizing"
			a.state.Thinking = false
			if a.emit() == nil && !fullDuplex {
				a.dialogue.summary = finishCallNotes(ctx, socket, events, failure)
			}
		}
		if fullDuplex && duplex.End(ctx) == nil {
			// Drain the terminal event while the websocket reader is still active.
			timeout := time.NewTimer(1500 * time.Millisecond)
			defer timeout.Stop()
			for {
				select {
				case <-events:
				case <-failure:
					return nil
				case <-ctx.Done():
					return nil
				case <-timeout.C:
					return nil
				}
			}
		}
		return nil
	}
	for {
		select {
		case <-a.end:
			return finish()
		case <-audio.Done():
			return voice.ErrInputUnavailable
		case err := <-failure:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case progress := <-d.poll:
			a.applyWork(progress)
		case <-d.viewWait:
			if replies := a.expireViewWait(ctx); len(replies) > 0 {
				if err := socket.Results(ctx, replies); err != nil {
					return err
				}
			}
		case result := <-d.done:
			reply := a.finishDirect(result)
			replies := append([]live.FunctionResult{reply}, a.update(ctx, live.Event{})...)
			if err := socket.Results(ctx, replies); err != nil {
				return err
			}
			quietAfter = time.Now().Add(time.Second)
		case now := <-tick.C:
			a.state.Seconds = int(time.Since(a.started).Seconds())
			input, output, playing := audio.Levels()
			if h := a.dialogue.hangup; h != nil && h.ready(time.Now(), playing) {
				return finish()
			}
			if d.hangup == nil {
				a.checkWork(ctx, now)
				if playing || input > 0.05 {
					quietAfter = now.Add(600 * time.Millisecond)
				}
				if len(d.notices) > 0 && d.done == nil && d.viewWait == nil && newOutput && !a.state.Thinking && (!d.listening || d.stopped) && now.After(quietAfter) {
					// A notification is not a new utterance or authorization.
					d.hasPriorSpeech = d.hasPriorSpeech || d.stopped
					d.resetUtterance()
					if fullDuplex {
						for _, notice := range d.notices {
							if err := socket.SendText(ctx, notice.commentary()); err != nil {
								return err
							}
						}
					} else if err := socket.SendText(ctx, d.workMessage()); err != nil {
						return err
					}
					d.notices = nil
					quietAfter = now.Add(2 * time.Second)
				}
			}
			a.state.Speaking = speech.speaking(now, playing)
			a.state.Level = input
			if a.state.Speaking {
				a.state.Level = output
			}
			if err := a.emit(); err != nil {
				return err
			}
		case cmd := <-a.controls:
			if a.dialogue.hangup != nil {
				continue
			}
			if cmd == "interrupt" {
				skipOutput = !newOutput || a.state.Thinking
				interruptPlayback()
			} else {
				a.state.Muted = cmd == "mute"
				audio.Pause(a.state.Muted)
				if err := socket.SetMuted(ctx, a.state.Muted); err != nil {
					return err
				}
			}
		case frame := <-a.frames:
			if now := time.Now(); d.hangup == nil && !now.Before(nextFrame) {
				nextFrame = now.Add(time.Second)
				if err := socket.SendVideo(ctx, frame); err != nil {
					return err
				}
			}
		case pcm := <-audio.Input():
			if !a.state.Muted {
				if err := socket.SendPCM(ctx, pcm); err != nil {
					return err
				}
				if a.diagnosticAudio != nil {
					audio.RecordSent(pcm)
				}
			}
		case ev := <-events:
			if ev.GoAway != nil {
				return live.ErrConnection
			}
			if update := ev.SessionResumptionUpdate; update != nil && update.Resumable && update.NewHandle != "" {
				a.resume = update.NewHandle
			}
			content := ev.ServerContent
			if ev.VoiceActivity.Type != "" || len(ev.ToolCall.FunctionCalls) > 0 || content.InputTranscription.Text != "" || content.TurnComplete {
				quietAfter = time.Now().Add(1500 * time.Millisecond)
			}
			if content.Interrupted {
				interruptPlayback()
				skipOutput = false
				newOutput = true
			}
			if ev.VoiceActivity.Type == "ACTIVITY_START" {
				speech.complete = true
				skipOutput = false
			}
			results := a.update(ctx, ev)
			if len(results) > 0 {
				if a.dialogue.hangup != nil {
					a.state.Video = ""
					if fullDuplex && !a.state.Muted {
						if err := socket.SetMuted(ctx, true); err != nil {
							return err
						}
					}
					audio.Pause(true)
					a.state.Muted = true
				}
				if err := socket.Results(ctx, results); err != nil {
					return err
				}
			}
			if h := a.dialogue.hangup; h != nil {
				h.observe(ev)
			}
			if !skipOutput && !content.Interrupted {
				if text := content.OutputTranscription.Text; text != "" {
					if newOutput {
						a.state.Answer = ""
					}
					a.state.Answer += text
					a.caption("assistant", text)
					newOutput = false
				}
				for _, part := range content.ModelTurn.Parts {
					if data := part.InlineData.Data; len(data) > 0 {
						if newOutput {
							a.state.Answer = ""
							newOutput = false
						}
						if err := audio.Play(data, false); err != nil {
							return err
						}
						speech = liveSpeechIndicator{lastAudio: time.Now()}
					}
				}
			}
			// Flush every spoken segment, but a local Stop applies to the whole answer.
			if content.TurnComplete {
				speech.complete = true
				if !skipOutput {
					if err := audio.Play(nil, true); err != nil {
						return err
					}
				}
				if ev.InteractionDone() {
					skipOutput = false
					a.publishCallProgress(ctx)
				}
				newOutput = true
			}
		}
	}
}
