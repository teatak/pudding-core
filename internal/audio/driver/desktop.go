package driver

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/teatak/pudding-core/internal/audio/frame"
)

// The desktop worklet renders and captures one 20 ms mono PCM16 block per
// tick. Keep the call's device separate from any subsequent renderer.
const desktopBytes = 480 * 2

type desktopKey struct{}

type desktopStream struct {
	conn   *websocket.Conn
	failed func(error)
}

func WithDesktopStream(ctx context.Context, conn *websocket.Conn, failed func(error)) context.Context {
	return context.WithValue(ctx, desktopKey{}, desktopStream{conn, failed})
}

// Desktop is a single duplex device driven by the renderer audio clock.
type Desktop struct {
	mu     sync.Mutex
	device *desktopDevice
}

type desktopDevice struct {
	desktopStream
	tick   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
}

func (*Desktop) Name() string                 { return "electron" }
func (*Desktop) Init(context.Context) error   { return nil }
func (d *Desktop) Close() error               { return d.StopCapture(context.Background()) }
func (*Desktop) InputFormat() frame.Format    { return frame.Format{SampleRate: 24000, Channels: 1} }
func (d *Desktop) OutputFormat() frame.Format { return d.InputFormat() }

func (d *Desktop) StartCapture(ctx context.Context, handler CaptureHandler) error {
	stream, ok := ctx.Value(desktopKey{}).(desktopStream)
	if !ok {
		return ErrNotStarted
	}
	if handler == nil {
		return ErrNilHandler
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.device != nil {
		return ErrCaptureNoSignal
	}
	ctx, cancel := context.WithCancel(ctx)
	device := &desktopDevice{
		desktopStream: stream,
		tick:          make(chan struct{}, 1),
		done:          make(chan struct{}),
		cancel:        cancel,
	}
	d.device = device
	stream.conn.SetReadLimit(desktopBytes)
	go func() {
		defer close(device.done)
		// Only Live observes route changes. Never transmit device IDs or labels.
		opened, live := ctx.Value(inputObserverKey{}).(func(string))
		route := 0
		if live {
			opened(strconv.Itoa(route))
		}
		for ctx.Err() == nil {
			// A disconnected renderer or a stalled worklet cannot own the microphone forever.
			readCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			kind, data, err := stream.conn.Read(readCtx)
			stop()
			if err == nil && live && kind == websocket.MessageText && string(data) == "input_changed" {
				route++
				opened(strconv.Itoa(route))
				continue
			}
			if err != nil || kind != websocket.MessageBinary || len(data) != desktopBytes {
				if ctx.Err() == nil {
					stream.failed(ErrCaptureNoSignal)
				}
				return
			}
			select {
			case device.tick <- struct{}{}:
			default:
			}
			handler(frame.PCM16{Format: d.InputFormat(), Data: data, Timestamp: time.Now()})
		}
	}()
	return nil
}

func (d *Desktop) StopCapture(context.Context) error {
	d.mu.Lock()
	device := d.device
	d.device = nil
	d.mu.Unlock()
	if device != nil {
		device.cancel()
		_ = device.conn.CloseNow()
		<-device.done
	}
	return nil
}

func (*Desktop) StartPlayback(context.Context) error { return nil }
func (*Desktop) StopPlayback(context.Context) error  { return nil }

func (d *Desktop) WritePlayback(ctx context.Context, pcm frame.PCM16) error {
	d.mu.Lock()
	device := d.device
	d.mu.Unlock()
	if device == nil {
		return ErrNotStarted
	}
	// Pace replies against the render clock, including when the mic is muted.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-device.done:
		return ErrNotStarted
	case <-device.tick:
	}
	return device.conn.Write(ctx, websocket.MessageBinary, pcm.Data)
}
