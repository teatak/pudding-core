package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/teatak/pudding-core/internal/audio/driver"
	"github.com/teatak/pudding-core/internal/audio/dsp/resample"
	"github.com/teatak/pudding-core/internal/audio/frame"
)

var ErrInputBusy = errors.New("voice: microphone already in use")

var ErrLiveVAD = errors.New("voice: live speech detector unavailable")

type LiveVAD interface {
	Speech([]byte) bool
	Reset()
	Close()
}

// Keep the input clock running for server turn detection. Replay just the
// onset once Silero confirms speech, never the whole stretch of background.
type liveGate struct {
	vad          LiveVAD
	onset        []byte
	protectUntil time.Time
}

// Let WebRTC settle on the first reply. Keep the uplink clock running and
// never let protected samples come back through the VAD onset buffer.
func (g *liveGate) firstReply(now time.Time) {
	g.protectUntil = now.Add(500 * time.Millisecond)
	g.onset = nil
	g.vad.Reset()
}

func (g *liveGate) filter(pcm []byte, now time.Time, level float64, playing bool) []byte {
	if now.Before(g.protectUntil) {
		clear(pcm)
		return pcm
	}
	if g.vad.Speech(pcm) {
		// A faint echo can still open Silero just after warm-up. Only require
		// stronger speech to start the first interruption, never to sustain it.
		if !g.protectUntil.IsZero() {
			if playing && now.Before(g.protectUntil.Add(1500*time.Millisecond)) && level < 0.02 {
				g.onset = nil
				clear(pcm)
				return pcm
			}
			g.protectUntil = time.Time{}
		}
		if len(g.onset) == 0 {
			return pcm
		}
		speech := append(g.onset, pcm...)
		g.onset = nil
		return speech
	}
	const keep = 16000 * 2 * 320 / 1000 // 320 ms of mono PCM16
	g.onset = append(g.onset, pcm...)
	if len(g.onset) > keep {
		g.onset = g.onset[len(g.onset)-keep:]
	}
	clear(pcm)
	return pcm
}

// LiveStream holds the same capture lease as BindInput. Only the DSP is shared:
// no ASR, sentence events, attachment recording or engine submission.
type LiveStream struct {
	service            *Service
	session            string
	ctx                context.Context
	cancel             context.CancelFunc
	done               chan struct{}
	input              chan []byte
	captureMu          sync.Mutex
	gate               liveGate
	inputResampler     *resample.Linear
	paused             bool
	changed            chan struct{}
	playbackGeneration atomic.Uint64
	level              atomic.Int64
	outputLevel        atomic.Int64
	mu                 sync.Mutex
	buffer             bytes.Buffer
	chimeBytes         int
	wake               chan struct{}
	flushing           bool
	playing            atomic.Bool
	output             *resample.Linear
}

func (s *Service) StartLive(ctx context.Context, session, replaceOwner string) (*LiveStream, error) {
	s.inputOpMu.Lock()
	defer s.inputOpMu.Unlock()
	if session == "" {
		return nil, ErrSessionRequired
	}
	d := s.driver
	if d == nil || d.InputFormat().Channels != 1 || d.OutputFormat().Channels != 1 {
		return nil, ErrInputUnavailable
	}
	before := s.manager.Snapshot()
	if s.live != nil || before.InputOwner != "" && before.InputOwner != replaceOwner {
		return nil, ErrInputBusy
	}
	if s.newLiveVAD == nil {
		return nil, ErrLiveVAD
	}
	vad, err := s.newLiveVAD(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLiveVAD, err)
	}
	if before.InputOwner != "" {
		after := s.manager.ReleaseSession(before.InputOwner)
		s.stopInput()
		s.publishAudioBindings(before, after)
	}
	if !s.driverReady {
		if err := d.Init(ctx); err != nil {
			vad.Close()
			return nil, err
		}
		s.driverReady = true
	}
	ctx, cancel := context.WithCancel(ctx)
	l := &LiveStream{service: s, session: session, ctx: ctx, cancel: cancel, done: make(chan struct{}), input: make(chan []byte, 10), changed: make(chan struct{}, 1), wake: make(chan struct{}, 1), output: resample.NewLinear(24000, d.OutputFormat().SampleRate)}
	l.paused = true
	l.gate.vad = vad
	l.inputResampler = resample.NewLinear(d.InputFormat().SampleRate, 16000)
	s.resetCaptureDSP()
	if s.aec != nil {
		s.aec.Reset()
	}
	// A new output route can also reopen the same input. Only a different
	// microphone needs consent again. Keep the WebSocket and playback alive.
	var device string
	observed := driver.WithInputObserver(ctx, func(name string) {
		if device != "" && name != device {
			l.Pause(true)
			select {
			case l.changed <- struct{}{}:
			default:
			}
		}
		device = name
	})
	err = d.StartCapture(observed, func(pcm frame.PCM16) {
		if ctx.Err() != nil {
			return
		}
		processed, err := s.processCapture(pcm)
		if err != nil {
			cancel()
			return
		}
		l.captureMu.Lock()
		defer l.captureMu.Unlock()
		if l.paused || ctx.Err() != nil || len(l.changed) > 0 {
			return
		}
		level := pcmRMSLevel(processed)
		l.level.Store(int64(level * inputLevelScale))
		data := l.inputResampler.Process(processed.Data)
		if len(data) > 0 {
			select {
			case l.input <- l.gate.filter(data, time.Now(), level, l.playing.Load()):
			default:
			} // never block PortAudio on network I/O
		}
	})
	if err == nil {
		err = d.StartPlayback(ctx)
	}
	if err != nil {
		cancel()
		_ = d.StopCapture(context.Background())
		_ = d.StopPlayback(context.Background())
		vad.Close()
		return nil, err
	}
	s.live = l
	go l.playback()
	return l, nil
}

func (l *LiveStream) InputChanged() <-chan struct{} { return l.changed }
func (l *LiveStream) Done() <-chan struct{}         { return l.ctx.Done() }
func (l *LiveStream) Input() <-chan []byte          { return l.input }
func (l *LiveStream) Pause(paused bool) {
	l.captureMu.Lock()
	defer l.captureMu.Unlock()
	if l.ctx.Err() != nil {
		return
	}
	l.paused = paused
	l.gate.vad.Reset()
	l.gate.onset = nil
	l.inputResampler.Reset()
	l.level.Store(0)
	for {
		select {
		case <-l.input:
		default:
			return
		}
	}
}

func (l *LiveStream) Levels() (float64, float64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return float64(l.level.Load()) / inputLevelScale, float64(l.outputLevel.Load()) / inputLevelScale, l.playing.Load() || l.buffer.Len() > 0
}

func (l *LiveStream) Play(data []byte, finish bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.enqueueLocked(data, finish)
}

func (l *LiveStream) enqueueLocked(data []byte, finish bool) error {
	// An audio response may arrive faster than playback. Bound buffered PCM,
	// but keep WebSocket reads independent so barge-in can drop it immediately.
	if l.buffer.Len() > l.service.driver.OutputFormat().BytesPerSecond()*20 {
		return ErrInputUnavailable
	}
	l.buffer.Write(l.output.Process(data))
	l.flushing = finish
	select {
	case l.wake <- struct{}{}:
	default:
	}
	return nil
}

func (l *LiveStream) Interrupt() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.playbackGeneration.Add(1)
	l.buffer.Reset()
	l.chimeBytes = 0
	l.output.Reset()
	l.flushing = false
}

func (l *LiveStream) Chime() {
	const n = 2880
	data := make([]byte, n*2)
	for i := range n {
		v := math.Sin(2*math.Pi*740*float64(i)/24000) * math.Sin(math.Pi*float64(i)/n)
		binary.LittleEndian.PutUint16(data[i*2:], uint16(int16(v*2600)))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.enqueueLocked(data, true)
	l.chimeBytes = l.buffer.Len()
}

func (l *LiveStream) playback() {
	defer close(l.done)
	s := l.service
	format := s.driver.OutputFormat()
	ref := resample.NewLinear(format.SampleRate, s.driver.InputFormat().SampleRate)
	period := 20
	if d, ok := s.driver.(interface{ PeriodMillis() int }); ok {
		period = d.PeriodMillis()
	}
	buf := make([]byte, format.BytesPerSecond()*period/1000)
	firstReply := true
	for l.ctx.Err() == nil {
		l.mu.Lock()
		if l.buffer.Len() == 0 || l.buffer.Len() < len(buf) && !l.flushing {
			l.playing.Store(false)
			l.outputLevel.Store(0)
			l.mu.Unlock()
			select {
			case <-l.ctx.Done():
				return
			case <-l.wake:
				continue
			}
		}
		l.playing.Store(true)
		generation := l.playbackGeneration.Load()
		n, _ := l.buffer.Read(buf)
		reply := n > l.chimeBytes
		l.chimeBytes = max(0, l.chimeBytes-n)
		clear(buf[n:])
		l.mu.Unlock()
		f := frame.PCM16{Format: format, Data: buf, Timestamp: time.Now()}
		level := pcmRMSLevel(f)
		l.outputLevel.Store(int64(level * inputLevelScale))
		// PortAudio detaches both streams while refreshing the device list.
		// Wait for its watcher to reopen output without discarding the reply.
		var failedAt time.Time
		for generation == l.playbackGeneration.Load() {
			if err := s.driver.WritePlayback(l.ctx, f); err == nil {
				break
			}
			if failedAt.IsZero() {
				failedAt = time.Now()
			}
			if time.Since(failedAt) > 8*time.Second {
				l.cancel()
				return
			}
			select {
			case <-l.ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		if generation != l.playbackGeneration.Load() {
			continue
		}
		// Start once on audible model output, not the chime, leading
		// silence, or packets still waiting for an output device.
		const audibleRMS = 0.003 // about -50 dBFS
		if firstReply && reply && level > audibleRMS {
			firstReply = false
			l.captureMu.Lock()
			l.gate.firstReply(time.Now())
			l.captureMu.Unlock()
		}
		if s.aec != nil {
			if err := s.aec.PushRender(frame.PCM16{Format: s.driver.InputFormat(), Data: ref.Process(buf), Timestamp: f.Timestamp}); err != nil {
				l.cancel()
				return
			}
		}
	}
}

func (l *LiveStream) Close() {
	s := l.service
	s.inputOpMu.Lock()
	defer s.inputOpMu.Unlock()
	if s.live == l {
		s.stopLiveLocked()
	}
}

func (s *Service) stopLiveLocked() {
	l := s.live
	if l == nil {
		return
	}
	l.cancel()
	<-l.done
	_ = s.driver.StopCapture(context.Background())
	l.captureMu.Lock()
	l.gate.vad.Close()
	l.captureMu.Unlock()
	_ = s.driver.StopPlayback(context.Background())
	s.resetCaptureDSP()
	if s.aec != nil {
		s.aec.Reset()
	}
	s.live = nil
}
