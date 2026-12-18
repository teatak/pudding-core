package engine

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/teatak/pudding-core/internal/acp"
)

type localAgentQuotaCache struct {
	mu        sync.Mutex
	snapshot  acp.QuotaSnapshot
	expiresAt time.Time
	launch    agyLaunch
}

func (e *Engine) LocalAgentQuota(ctx context.Context, refresh bool) (acp.QuotaSnapshot, error) {
	if !interactiveAgentRequest(ctx) {
		return acp.QuotaSnapshot{}, ErrLocalAgentDesktop
	}
	launch, err := e.agyLaunch()
	if err != nil {
		return acp.QuotaSnapshot{}, err
	}
	cache := &e.localQuota
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return acp.QuotaSnapshot{}, err
	}
	if !refresh && time.Now().Before(cache.expiresAt) && maps.Equal(cache.launch.Env, launch.Env) && slices.Equal(cache.launch.paths, launch.paths) {
		return cache.snapshot, nil
	}
	snapshot, err := launch.ReadQuota(ctx, launch.paths)
	if err != nil {
		return acp.QuotaSnapshot{}, err
	}
	cache.snapshot = snapshot
	cache.launch = launch
	cache.expiresAt = time.Now().Add(time.Minute)
	return snapshot, nil
}
