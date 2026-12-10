package main

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/version"
)

const (
	// defaultHeartbeat is how often a process refreshes its instances row.
	defaultHeartbeat = 15 * time.Second
	// heartbeatWriteTimeout bounds one write, including the final stopped mark
	// that runs after the process was told to stop.
	heartbeatWriteTimeout = 5 * time.Second
)

// setConfigHash recomputes the fingerprint after a successful reload, so the
// next heartbeat reports the configuration that is now running. A failure keeps
// the previous value and is logged without the tree.
func (a *app) setConfigHash(ctx context.Context, cfg *config.Config) {
	fp, err := config.Fingerprint(cfg)
	if err != nil {
		a.logger.WarnContext(ctx, "could not fingerprint the reloaded configuration; the instance keeps reporting the previous one", "error", err)
		return
	}
	a.configHash.Store(&fp)
}

// startHeartbeat records this process in the instances table at start and then
// every interval, in every serve mode. stop ends it and marks the row stopped;
// it must run before the database pool closes. The final write uses a context
// that outlives the cancelled parent but is bounded.
func (a *app) startHeartbeat(parent context.Context, interval time.Duration) (stop func()) {
	if interval <= 0 {
		interval = defaultHeartbeat
	}
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	started := time.Now()
	beat := func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, heartbeatWriteTimeout)
		defer cancel()
		err := a.db.Queries().UpsertInstanceHeartbeat(ctx, db.UpsertInstanceHeartbeatParams{
			ID:         a.instanceID,
			Host:       host,
			Mode:       a.mode.String(),
			Version:    version.Version,
			ConfigHash: *a.configHash.Load(),
			StartedAt:  started,
		})
		if err != nil && ctx.Err() == nil {
			a.logger.WarnContext(ctx, "recording the instance heartbeat failed", "error", err)
		}
	}

	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Go(func() {
		beat(ctx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				beat(ctx)
			}
		}
	})

	return func() {
		cancel()
		wg.Wait()
		final, done := context.WithTimeout(context.WithoutCancel(parent), heartbeatWriteTimeout)
		defer done()
		if err := a.db.Queries().MarkInstanceStopped(final, a.instanceID); err != nil {
			a.logger.WarnContext(final, "marking the instance stopped failed", "error", err)
		}
	}
}
