package engine

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
)

func (e *Engine) withTemporaryAgySession(ctx context.Context, launch agyLaunch, cwd string, pool *agyTextPool, use func(*acp.Client, acp.SessionResult) error) error {
	if err := e.auxCtx.Err(); err != nil {
		return err
	}
	var err error
	var c *acp.Client
	if pool != nil {
		w, err := pool.acquire(ctx, e.auxCtx, launch)
		if err != nil {
			return err
		}
		c = w.client
		defer pool.release(e.auxCtx, w)
	} else {
		c, err = launch.Open(ctx, e.auxCtx, launch.paths, cwd, acp.ClientOptions{})
		if err != nil {
			return err
		}
	}
	session, err := c.Session(ctx, cwd, "")
	if err != nil {
		c.Close()
		return err
	}
	id := session.SessionID
	defer e.closeTemporaryAgySession(c, id, pool != nil)
	// The caller bounds the entire operation. A crash leaves a durable
	// cleanup record that becomes eligible once the operation has expired.
	deadline, _ := ctx.Deadline()
	if err := e.store.QueueAgyCleanup(ctx, id, deadline.Add(10*time.Second)); err != nil {
		return err
	}
	return use(c, session)
}

// Only a confirmed session/close allows another request on the same process.
func (e *Engine) closeTemporaryAgySession(c *acp.Client, id string, keepAlive bool) {
	if c != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := c.CloseSession(closeCtx, id)
		cancel()
		if !keepAlive || c.Init.Capabilities.Session.Close == nil || err != nil {
			c.Close()
		}
	}
	if err := e.store.QueueAgyCleanup(context.Background(), id, time.Now()); err != nil {
		slog.Warn("queue temporary Antigravity conversation cleanup", "sessionID", id, "err", err)
	}
	e.NotifyAgyCleanup()
}

func (e *Engine) NotifyAgyCleanup() {
	select {
	case e.agyCleanupWake <- struct{}{}:
	default:
	}
}

func (e *Engine) StartAgyCleanup() {
	e.wg.Go(func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			e.cleanAgyConversations(e.auxCtx, time.Now())
			select {
			case <-e.auxCtx.Done():
				return
			case <-e.agyCleanupWake:
			case <-ticker.C:
			}
		}
	})
}

func (e *Engine) cleanAgyConversations(ctx context.Context, now time.Time) {
	ids, err := e.store.ListAgyCleanup(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("list Antigravity cleanup records", "err", err)
		}
		return
	}
	if len(ids) == 0 {
		return
	}
	launch, err := e.agyLaunch()
	if err != nil {
		if !errors.Is(err, ErrLocalAgent) {
			slog.Warn("read Antigravity config", "err", err)
		}
		return
	}
	for _, id := range ids {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := launch.CleanConversation(attempt, launch.paths, id)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = e.store.FinishAgyCleanup(ctx, id)
		} else {
			slog.Warn("Antigravity conversation cleanup will retry", "sessionID", id, "err", err)
			err = e.store.QueueAgyCleanup(ctx, id, now.Add(time.Hour))
		}
		if err != nil {
			slog.Warn("update Antigravity cleanup record", "sessionID", id, "err", err)
		}
	}
}
