package main

import (
	"context"
	"crypto/rand"
	"fmt"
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
	fp, err := config.Fingerprint(cfg, a.fingerprintKey)
	if err != nil {
		a.logger.WarnContext(ctx, "could not fingerprint the reloaded configuration; the instance keeps reporting the previous one", "error", err)
		return
	}
	a.configHash.Store(&fp)
}

// loadFingerprintKey returns the deployment's fingerprint key. Every process
// offers a fresh random key and reads the stored one back, so the first writer
// wins and all replicas hash with the same key.
func loadFingerprintKey(ctx context.Context, database *db.DB) ([]byte, error) {
	fresh := make([]byte, config.FingerprintKeySize)
	if _, err := rand.Read(fresh); err != nil {
		return nil, fmt.Errorf("generating a fingerprint key: %w", err)
	}
	q := database.Queries()
	if err := q.InsertFingerprintKey(ctx, fresh); err != nil {
		return nil, fmt.Errorf("storing the fingerprint key: %w", err)
	}
	key, err := q.GetFingerprintKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the fingerprint key: %w", err)
	}
	return key, nil
}

// startHeartbeat records this process in the instances table at start and then
// every interval, in every serve mode. stop ends the loop, waits for a write in
// flight, and only then marks the row stopped; it must run before the database
// pool closes. Writes are not cancelled with the parent, only bounded, so a
// cancelled write cannot land after the stopped mark and clear it.
func (a *app) startHeartbeat(parent context.Context, interval time.Duration) (stop func()) {
	if interval <= 0 {
		interval = defaultHeartbeat
	}
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	started := time.Now()
	writeCtx := context.WithoutCancel(parent)
	beat := func() {
		ctx, cancel := context.WithTimeout(writeCtx, heartbeatWriteTimeout)
		defer cancel()
		err := a.db.Queries().UpsertInstanceHeartbeat(ctx, db.UpsertInstanceHeartbeatParams{
			ID:         a.instanceID,
			Host:       host,
			Mode:       a.mode.String(),
			Version:    version.Version,
			ConfigHash: *a.configHash.Load(),
			StartedAt:  started,
		})
		if err != nil {
			a.logger.WarnContext(ctx, "recording the instance heartbeat failed", "error", err)
		}
	}

	loop, endLoop := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Go(func() {
		beat()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-loop.Done():
				return
			case <-t.C:
				beat()
			}
		}
	})

	return func() {
		endLoop()
		wg.Wait()
		final, done := context.WithTimeout(writeCtx, heartbeatWriteTimeout)
		defer done()
		if err := a.db.Queries().MarkInstanceStopped(final, a.instanceID); err != nil {
			a.logger.WarnContext(final, "marking the instance stopped failed", "error", err)
		}
	}
}
