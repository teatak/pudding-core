package engine

import (
	"context"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
)

// Keep one idle sandboxed process for reviews and commit messages. An ACP
// client accepts one prompt at a time. A busy client is never shared, so a
// long commit draft cannot consume another request's review deadline.
type agyTextPool struct {
	mu   sync.Mutex
	idle *agyTextProcess
}

type agyTextProcess struct {
	client   *acp.Client
	dir      string
	override string
	timer    *time.Timer
}

func (w *agyTextProcess) close() {
	w.client.Close()
	_ = os.RemoveAll(w.dir)
}

func (p *agyTextPool) take() *agyTextProcess {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.idle
	p.idle = nil
	if w != nil && !w.timer.Stop() {
		// The expiry callback owns this process now.
		return nil
	}
	return w
}

func (p *agyTextPool) stop() {
	if w := p.take(); w != nil {
		w.close()
	}
}

func (p *agyTextPool) acquire(ctx, lifetime context.Context, paths []string, override string) (*agyTextProcess, error) {
	if w := p.take(); w != nil {
		if w.client.Alive() && w.override == override && slices.Contains(paths, w.client.Path) {
			return w, nil
		}
		w.close()
	}
	// The process must outlive the first request's disposable workspace.
	dir, err := os.MkdirTemp("", "pudding-agy-text-")
	if err != nil {
		return nil, err
	}
	c, err := acp.Open(ctx, lifetime, paths, dir, acp.ClientOptions{
		Flags:               []string{"--sandbox", "--include-default-customizations=false"},
		AutoCompactOverride: override,
	})
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &agyTextProcess{client: c, dir: dir, override: override}, nil
}

func (p *agyTextPool) release(lifetime context.Context, w *agyTextProcess) {
	p.mu.Lock()
	if !w.client.Alive() || lifetime.Err() != nil || p.idle != nil {
		p.mu.Unlock()
		w.close()
		return
	}
	p.idle = w
	w.timer = time.AfterFunc(10*time.Minute, func() {
		p.mu.Lock()
		if p.idle == w {
			p.idle = nil
		}
		p.mu.Unlock()
		w.close()
	})
	p.mu.Unlock()
}
