// Package driver defines daemon-owned audio device contracts.
package driver

import (
	"context"
	"errors"

	"github.com/teatak/pudding-core/internal/audio/frame"
)

var (
	ErrNotStarted      = errors.New("audio driver: not started")
	ErrNilHandler      = errors.New("audio driver: nil capture handler")
	ErrCaptureNoSignal = errors.New("audio driver: capture has no signal")
)

type CaptureHandler func(frame.PCM16)

// InputRoutePrimer prepares a wireless voice route before capture. It may keep
// writing pcm after returning and keeps the playback route open until StopPlayback.
type InputRoutePrimer interface {
	PrimeInputRoute(ctx context.Context, pcm frame.PCM16) error
}

// InputOpened reports the selected route before the first frame on each open.
// Observers run under the driver's lock and must not block or call the driver.
type inputObserverKey struct{}

func WithInputObserver(ctx context.Context, opened func(string)) context.Context {
	return context.WithValue(ctx, inputObserverKey{}, opened)
}
func InputOpened(ctx context.Context, name string) {
	if opened, _ := ctx.Value(inputObserverKey{}).(func(string)); opened != nil {
		opened(name)
	}
}

// Driver owns local capture, input routing and real-time playback.
type Driver interface {
	Name() string
	Init(ctx context.Context) error
	Close() error

	InputFormat() frame.Format
	OutputFormat() frame.Format

	StartCapture(ctx context.Context, onFrame CaptureHandler) error
	StopCapture(ctx context.Context) error

	StartPlayback(ctx context.Context) error
	WritePlayback(ctx context.Context, pcm frame.PCM16) error
	StopPlayback(ctx context.Context) error
}
