package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/gc"
	"github.com/spj/sindri/internal/notify"
	"github.com/spj/sindri/internal/queue"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/scan"
	"github.com/spj/sindri/internal/scanjob"
	"github.com/spj/sindri/internal/worker"
)

// Job kinds besides gc.JobKind. Each is also its own dedupe key.
const (
	jobEvictProxyCache = "evict_proxy_cache"
	jobPurgeUploads    = "purge_uploads"
	// jobRotateHFKey replaces the key that signs Hugging Face upload URLs when it
	// is old enough (ADR 37 decision 7). Monthly, with no setting: an operator
	// who wants one now runs `sindri huggingface rotate-signing-key`.
	jobRotateHFKey = "rotate_hf_signing_key"
)

// finishedJobRetention is how long a finished job stays readable through
// /api/v1/jobs before the purge job removes it.
const finishedJobRetention = 30 * 24 * time.Hour

// instanceRetention is how long an instance row survives without a heartbeat.
const instanceRetention = 7 * 24 * time.Hour

// orphanStagingFloor is the youngest staged state the purge removes without a
// session row vouching for it. A session's first bytes are staged just before
// its row is written, and a purge reads the table once, so a day of margin
// makes that window irrelevant.
const orphanStagingFloor = 24 * time.Hour

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// decisionDeleteBatch bounds one delete of old admission decisions, so a
// backlog (a long outage of the purge, a busy webhook) is removed in short
// transactions instead of one that locks and bloats the table.
const decisionDeleteBatch = 10000

// deleteOldDecisions deletes recorded decisions older than cutoff in batches
// and returns how many it deleted, including those before a failure.
func (a *app) deleteOldDecisions(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	for {
		n, err := a.db.Queries().DeleteAdmissionDecisionsBefore(ctx, db.DeleteAdmissionDecisionsBeforeParams{
			Cutoff:  cutoff,
			MaxRows: decisionDeleteBatch,
		})
		total += n
		if err != nil {
			return total, err
		}
		if n < decisionDeleteBatch {
			return total, nil
		}
	}
}

// handlers are the jobs this binary knows how to run.
func (a *app) handlers(cfg config.Worker) map[string]worker.Handler {
	h := map[string]worker.Handler{
		gc.JobKind: func(ctx context.Context, _ queue.Job) (json.RawMessage, error) {
			res, err := a.collector.Collect(ctx)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		},
		jobEvictProxyCache: func(ctx context.Context, _ queue.Job) (json.RawMessage, error) {
			res, err := a.reg.EvictStaleCache(ctx, cfg.Retention.ProxyStaleAfter.Duration())
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		},
		jobPurgeUploads: func(ctx context.Context, _ queue.Job) (json.RawMessage, error) {
			// In this order: sessions that expired are gone from the table before
			// it is read, and what is purged is judged against the table as it
			// stands, so nothing a session still owns is touched.
			cutoff := time.Now().Add(-cfg.Retention.UploadMaxIdle.Duration())
			// One step failing must not stop the others: the purge, the jobs'
			// retention and the HF staging would otherwise never run again
			// behind one session that cannot be expired. The errors are joined
			// and returned at the end, so the job still reports them.
			var failures []error
			sessions, err := a.reg.ExpireUploadSessions(ctx, cutoff)
			if err != nil {
				a.logger.ErrorContext(ctx, "expiring idle upload sessions", "error", err, "expired", sessions)
				failures = append(failures, fmt.Errorf("expiring idle upload sessions: %w", err))
			}
			var uploads int
			live, err := a.reg.LiveUploadIDs(ctx)
			if err != nil {
				// Without the live set nothing staged can be judged.
				failures = append(failures, err)
			} else {
				// A backing store dates an upload by when it began, so a session
				// opened between the snapshot above and the purge looks old only if
				// it is old: the purge never goes closer than a day.
				uploads, err = a.blobs.PurgeUploads(ctx, earlier(cutoff, time.Now().Add(-orphanStagingFloor)), live)
				if err != nil {
					failures = append(failures, fmt.Errorf("purging staged uploads: %w", err))
				}
			}
			// Before the jobs go: a delivery whose job ended without
			// recording an outcome would otherwise read pending forever.
			deliveries, err := notify.SweepOrphaned(ctx, a.db.Queries())
			if err != nil {
				return nil, errors.Join(append(failures, err)...)
			}
			jobs, err := a.queue.DeleteFinished(ctx, finishedJobRetention)
			if err != nil {
				return nil, errors.Join(append(failures, err)...)
			}
			// A row of a process that stopped long ago, or died without a
			// clean stop, is only history by now.
			instances, err := a.db.Queries().DeleteInstancesNotSeenSince(ctx, time.Now().Add(-instanceRetention))
			if err != nil {
				failures = append(failures, fmt.Errorf("deleting stale instances: %w", err))
			}
			// Recorded admission decisions are observation, kept for a
			// configured time (ADR 40).
			decisions, err := a.deleteOldDecisions(ctx, time.Now().Add(-cfg.Retention.Decisions.Duration()))
			if err != nil {
				failures = append(failures, fmt.Errorf("deleting old admission decisions: %w", err))
			}
			// Rows only; the collector reclaims what no other root reaches.
			staging, err := a.reg.PurgeExpiredHFStaging(ctx)
			if err != nil {
				return nil, errors.Join(append(failures, err)...)
			}
			res, err := json.Marshal(map[string]int64{"sessions": int64(sessions), "uploads": int64(uploads), "jobs": jobs, "deliveries": deliveries, "hf_staging": staging, "instances": instances, "decisions": decisions})
			if err != nil {
				return nil, err
			}
			return res, errors.Join(failures...)
		},
		jobRotateHFKey: func(ctx context.Context, _ queue.Job) (json.RawMessage, error) {
			rot, err := a.reg.RotateHFSigningKey(ctx, false, registry.HFKeyRotateAfter)
			if err != nil {
				return nil, err
			}
			return json.Marshal(rot)
		},
	}
	// Webhook deliveries have a lane of their own (workerLanes): a slow
	// receiver must not hold up gc, retention, or scans, and none of them may
	// hold up a delivery.
	h[notify.JobKind] = a.webhookMetrics.wrap(a.deliverer.Handle)
	// Present only when scanning is enabled, so a worker without scanning
	// never claims a scan job it cannot run.
	if a.scanner != nil {
		h[scanjob.JobKind] = a.scanMetrics.wrap(a.scanner.Handle)
		h[scanjob.RescanJobKind] = scan.NewRescanner(a.db.Queries(), a.queue, a.logger).Handle
	}
	return h
}

// schedules are the recurring jobs. The re-scan schedule exists only when
// scanning is enabled and its interval is positive; handlers registers the
// matching handler under the same condition on scanning, because a schedule
// without a handler makes worker.Run fail.
func schedules(cfg config.Worker, scanning config.Scanning) []worker.Schedule {
	s := []worker.Schedule{
		{Kind: jobEvictProxyCache, Interval: cfg.Retention.Interval.Duration()},
		{Kind: jobPurgeUploads, Interval: cfg.Retention.Interval.Duration()},
		{Kind: jobRotateHFKey, Interval: registry.HFKeyRotateEvery},
	}
	if cfg.GC.Interval > 0 {
		s = append(s, worker.Schedule{Kind: gc.JobKind, Interval: cfg.GC.Interval.Duration()})
	}
	if scanning.Enabled && scanning.RescanInterval > 0 {
		s = append(s, worker.Schedule{Kind: scanjob.RescanJobKind, Interval: scanning.RescanInterval.Duration()})
	}
	return s
}

// startBackground starts the work that runs beside the HTTP server: the
// worker, when the configuration enables it. Upload sessions are rows, so their
// expiry is a job like any other (ADR 20, ADR 39). stop cancels the worker and
// waits for it, and must run before the database pool closes: a worker
// stopping mid-job hands the job back through the database.
func (a *app) startBackground(parent context.Context, cfg *config.Config, bo buildOptions) (stop func()) {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup

	if effectiveWorker(cfg, bo.Mode) {
		if cfg.Worker.GC.Grace.Duration() < time.Hour {
			a.logger.WarnContext(ctx, "worker.gc.grace is under an hour; a push slower than the grace period can lose a layer the moment it is uploaded",
				"grace", cfg.Worker.GC.Grace.String())
		}
		handlers := a.handlers(cfg.Worker)
		for kind, h := range bo.ExtraHandlers {
			handlers[kind] = h
		}
		opts := worker.Options{
			Queue:     a.queue,
			Handlers:  handlers,
			Owner:     a.instanceID,
			Poll:      bo.WorkerPoll,
			Backoff:   bo.WorkerBackoff,
			Schedules: schedules(cfg.Worker, cfg.Scanning),
			Logger:    a.logger,
		}
		for _, lane := range workerLanes(opts) {
			wg.Go(func() {
				if err := worker.Run(ctx, lane); err != nil {
					a.logger.ErrorContext(ctx, "the worker did not start", "owner", lane.Owner, "error", err.Error())
				}
			})
		}
	} else {
		a.logger.InfoContext(ctx, "worker not running in this process; queued jobs wait for a worker elsewhere",
			"mode", bo.Mode.String(), "worker_enabled", cfg.Worker.Enabled)
	}

	return func() {
		cancel()
		wg.Wait()
	}
}

// workerLanes splits opts into worker loops with disjoint handler sets, so a
// scan that runs for an hour cannot hold up gc, retention, or uploads purging
// (SIN-81), and a slow webhook receiver cannot hold up any of them, or be held
// up by them. Scan kinds get one loop and webhook deliveries another, each with
// its own lease owner; every other kind stays in the first. Each schedule goes
// with its handler, so a schedule is enqueued by one loop only (the queue's
// dedupe key would admit one anyway). A loop with no handler is not started,
// and the first loop that is started keeps the original owner. The lanes share
// a queue table, which keeps this within ADR 20.
func workerLanes(opts worker.Options) []worker.Options {
	// laneOf names the loop a kind runs in; "" is the general one.
	laneOf := func(kind string) string {
		switch kind {
		case scanjob.JobKind, scanjob.RescanJobKind:
			return "-scan"
		case notify.JobKind:
			return "-notify"
		default:
			return ""
		}
	}
	byLane := map[string]*worker.Options{}
	for _, suffix := range []string{"", "-scan", "-notify"} {
		l := opts
		l.Owner = opts.Owner + suffix
		l.Handlers = map[string]worker.Handler{}
		l.Schedules = nil
		byLane[suffix] = &l
	}
	for kind, h := range opts.Handlers {
		byLane[laneOf(kind)].Handlers[kind] = h
	}
	for _, s := range opts.Schedules {
		l := byLane[laneOf(s.Kind)]
		if _, ok := l.Handlers[s.Kind]; ok {
			l.Schedules = append(l.Schedules, s)
		} else {
			// A schedule without a handler would make worker.Run fail; it
			// stays with the general loop, as it did before lanes existed.
			byLane[""].Schedules = append(byLane[""].Schedules, s)
		}
	}
	var lanes []worker.Options
	for _, suffix := range []string{"", "-scan", "-notify"} {
		if l := byLane[suffix]; len(l.Handlers) > 0 {
			lanes = append(lanes, *l)
		}
	}
	switch len(lanes) {
	case 0:
		return []worker.Options{opts}
	default:
		lanes[0].Owner = opts.Owner
	}
	return lanes
}

// instanceID names this process: in the instances table, and as the prefix of
// the lease owner of each worker lane, so a job's owner can be matched to its
// instance. It carries the host and process for an operator reading the jobs
// table, and a random suffix so that two processes can never share a name.
func instanceID() string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s/%d/%s", host, os.Getpid(), hex.EncodeToString(b))
}
