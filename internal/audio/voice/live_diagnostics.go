package voice

import (
	"bytes"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/teatak/pudding-core/internal/audio/driver"
	"github.com/teatak/pudding-core/internal/audio/frame"
)

const (
	micTrack = iota
	processedTrack
	playbackTrack
	sentTrack
)

type diagnosticFrame struct {
	track int
	at    time.Duration
	data  []byte
}

// A per-call, explicitly enabled local trace. Files never enter the attachment
// store. Only the writer touches disk. Audio callbacks must never wait for it.
type liveDiagnostics struct {
	desktop bool
	started time.Time
	queue   chan diagnosticFrame
	done    chan struct{}
	failed  atomic.Bool
}

func (l *LiveStream) StartDiagnostics() {
	l.captureMu.Lock()
	defer l.captureMu.Unlock()
	d := &l.diagnostics
	if l.ctx.Err() != nil || d.queue != nil {
		return
	}
	d.started = time.Now()
	d.queue = make(chan diagnosticFrame, 512)
	d.done = make(chan struct{})
	device := l.service.driver
	_, d.desktop = device.(*driver.Desktop)
	go d.write(l.service.homeDir, device.InputFormat(), device.OutputFormat())
}

func (l *LiveStream) DiagnosticsFailed() bool { return l.diagnostics.failed.Load() }

// Record only audio accepted by the socket, including VAD silence and pre-roll.
func (l *LiveStream) RecordSent(pcm []byte) {
	l.captureMu.Lock()
	defer l.captureMu.Unlock()
	if !l.paused {
		l.diagnostics.push(sentTrack, 0, pcm)
	}
}

// The caller holds captureMu, including when the queue is closed.
func (d *liveDiagnostics) push(track int, at time.Duration, pcm []byte) {
	if d.queue == nil || d.failed.Load() {
		return
	}
	select {
	case d.queue <- diagnosticFrame{track, at, bytes.Clone(pcm)}:
	default:
		d.failed.Store(true)
	}
}

func (d *liveDiagnostics) write(home string, input, output frame.Format) {
	defer close(d.done)
	if err := d.writeFiles(home, input, output); err != nil {
		d.failed.Store(true)
		slog.Warn("live audio diagnostics stopped", "error", err)
	}
}

func (d *liveDiagnostics) writeFiles(home string, input, output frame.Format) (err error) {
	if home == "" {
		return errors.New("missing audio diagnostics home")
	}
	root := filepath.Join(home, "diagnostics", "live")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(root, d.started.Format("20060102-150405-"))
	if err != nil {
		return err
	}
	tracks := [...]struct {
		name   string
		format frame.Format
		file   *os.File
		size   int64
	}{
		micTrack:       {name: "mic.wav", format: input},
		processedTrack: {name: "processed.wav", format: input},
		playbackTrack:  {name: "playback.wav", format: output},
		sentTrack:      {name: "sent.wav", format: frame.Format{SampleRate: 16000, Channels: 1}},
	}
	// Electron already applied capture processing. Keep the resulting signal
	// and the actual detector input rather than duplicating the same samples.
	if d.desktop {
		tracks[micTrack].name = "electron-mic.wav"
		tracks[processedTrack].name = "pre-vad.wav"
		tracks[processedTrack].format = tracks[sentTrack].format
	}
	for i := range tracks {
		t := &tracks[i]
		t.file, err = os.OpenFile(filepath.Join(dir, t.name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer func() {
			_, headerErr := t.file.WriteAt(pcm16WAVHeader(t.format, int(t.size)), 0)
			err = errors.Join(err, headerErr, t.file.Close())
		}()
	}
	for f := range d.queue {
		t := &tracks[f.track]
		offset := t.size
		if f.track != sentTrack {
			// Line up capture and playback on the call clock. Leave silence
			// across pauses, but ignore normal callback timing jitter.
			sample := f.at.Microseconds() * int64(t.format.SampleRate) / 1_000_000
			start := sample*2 - int64(len(f.data))
			if start-offset > int64(t.format.BytesPerSecond()/25) {
				offset = start
			}
		}
		if offset+int64(len(f.data)) > math.MaxUint32-36 {
			return errors.New("live recording exceeds WAV size limit")
		}
		if _, err := t.file.WriteAt(f.data, 44+offset); err != nil {
			return err
		}
		t.size = offset + int64(len(f.data))
	}
	if d.failed.Load() {
		return errors.New("live recording queue full")
	}
	return nil
}
