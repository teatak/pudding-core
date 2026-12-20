package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/pudding-core/internal/audio/asr"
	"github.com/teatak/pudding-core/internal/audio/frame"
	"github.com/teatak/pudding-core/internal/audio/prompt"
	"github.com/teatak/pudding-core/internal/config"
	"github.com/teatak/pudding-core/internal/credentialstore/credentialtest"
)

func TestWindowsCreatesLiveRuntime(t *testing.T) {
	dir := t.TempDir()
	voice, installer := newVoiceRuntime(dir, config.NewManager(dir).WithCredentialCipher(credentialtest.Cipher{}), config.DefaultAudioConfig(), nil, nil)
	if voice == nil || installer == nil {
		t.Fatal("Windows Live needs the capture bridge and Silero installer")
	}
}

func TestWindowsDaemonAudio(t *testing.T) {
	d, err := Start(Options{Home: t.TempDir(), Addr: "127.0.0.1:0", Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	client := &http.Client{Timeout: 5 * time.Second}
	request := func(method, route, body string, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+d.Addr()+route, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+d.Token())
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: status=%d body=%s err=%v", method, route, resp.StatusCode, data, err)
		}
		return data
	}
	var voiceStatus struct{ Missing []struct{ Label string } }
	ordinary := request(http.MethodGet, "/settings/audio/runtime", "", http.StatusOK)
	if err := json.Unmarshal(ordinary, &voiceStatus); err != nil || len(voiceStatus.Missing) != 3 || voiceStatus.Missing[0].Label != "asr_model" {
		t.Fatalf("ordinary speech should require SenseVoice and Silero: %s", ordinary)
	}
	data := request(http.MethodGet, "/settings/audio/runtime?profile=live", "", http.StatusOK)
	var status struct {
		Profile string
		Missing []struct{ Label string }
	}
	if err := json.Unmarshal(data, &status); err != nil || status.Profile != "live" || len(status.Missing) != 1 || status.Missing[0].Label != "vad_model" {
		t.Fatalf("Live should only require Silero: %s", data)
	}
	var session struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(request(http.MethodPost, "/sessions", `{"provider":"mock","model":"mock"}`, http.StatusCreated), &session); err != nil || session.ID == "" {
		t.Fatalf("create session: %+v %v", session, err)
	}
	request(http.MethodGet, "/sessions/"+session.ID+"/audio/bindings", "", http.StatusOK)
	if data := request(http.MethodPost, "/sessions/"+session.ID+"/audio/input", `{"enabled":true}`, http.StatusServiceUnavailable); !strings.Contains(string(data), "audio_input_route_unavailable") {
		t.Fatalf("capture requires a local stream: %s", data)
	}
	request(http.MethodGet, "/sessions/"+session.ID+"/audio/stream", "", http.StatusBadRequest)
	t.Run("conversation stream", func(t *testing.T) {
		recognizer := &desktopTestASR{Fake: asr.NewFake(1), frames: make(chan frame.PCM16, 1)}
		if err := d.voice.ReplaceASR(recognizer); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws://"+d.Addr()+"/sessions/"+session.ID+"/audio/stream?mode=transcribe&token="+d.Token(),
			&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"http://" + d.Addr()}}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		kind, ack, err := conn.Read(ctx)
		if err != nil || kind != websocket.MessageBinary || !bytes.Equal(ack, prompt.Chime()) || d.voice.Snapshot().InputOwner != session.ID {
			t.Fatalf("missing chime or wrong input owner: %v %v", err, d.voice.Snapshot())
		}
		if err = conn.Write(ctx, websocket.MessageBinary, bytes.Repeat([]byte{42, 0}, 480)); err != nil {
			t.Fatal(err)
		}
		select {
		case f := <-recognizer.frames:
			if f.Format.SampleRate != 16000 || f.Format.Channels != 1 || !bytes.Equal(f.Data, bytes.Repeat([]byte{42, 0}, 320)) {
				t.Fatalf("incorrect ASR frame: %v, %d bytes", f.Format, len(f.Data))
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		conn.CloseNow()
		for d.voice.Snapshot().InputOwner != "" {
			select {
			case <-ctx.Done():
				t.Fatal("closed renderer still owns microphone")
			case <-time.After(10 * time.Millisecond):
			}
		}
	})
	request(http.MethodGet, "/desktop/about", "", http.StatusOK)
	request(http.MethodDelete, "/sessions/"+session.ID, "", http.StatusNoContent)
}

type desktopTestASR struct {
	*asr.Fake
	frames chan frame.PCM16
}

func (a *desktopTestASR) Feed(_ context.Context, f frame.PCM16) error {
	a.frames <- f
	return nil
}
