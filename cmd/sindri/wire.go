package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/spj/sindri/internal/api"
	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/gc"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/notify"
	"github.com/spj/sindri/internal/proto/huggingface"
	"github.com/spj/sindri/internal/proto/npm"
	"github.com/spj/sindri/internal/proto/oci"
	"github.com/spj/sindri/internal/proto/pypi"
	"github.com/spj/sindri/internal/queue"
	"github.com/spj/sindri/internal/reconcile"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
	"github.com/spj/sindri/internal/resolve"
	"github.com/spj/sindri/internal/scan"
	"github.com/spj/sindri/internal/server"
	"github.com/spj/sindri/internal/sigverify"
	"github.com/spj/sindri/internal/storage"
	"github.com/spj/sindri/internal/ui"
	"github.com/spj/sindri/internal/version"
	"github.com/spj/sindri/internal/worker"
)

// app is a wired server: everything `serve` builds from one configuration.
// Integration tests build the same thing, so they exercise the real wiring
// rather than a copy of it that drifts.
type app struct {
	logger      *slog.Logger
	db          *db.DB
	reg         *registry.Registry
	reconciler  *reconcile.Reconciler
	credentials *config.CredentialStore
	auth        *auth.Chain
	server      *server.Server
	blobs       storage.BlobStore
	cas         *cas.Store
	queue       *queue.Queue
	collector   *gc.Collector
	// scanner is nil unless scanning is enabled.
	scanner     *scan.Scanner
	scanMetrics *scanMetrics
	// notifier holds the webhook set; reload swaps it. deliverer runs the
	// deliver_webhook jobs.
	notifier       *notify.Notifier
	deliverer      *notify.Deliverer
	webhookMetrics *webhookMetrics

	// mode is which halves of the server this process runs.
	mode serveMode
	// instanceID names this process in the instances table and, as a prefix,
	// on the job leases its worker lanes hold.
	instanceID string
	// configHash is config.Fingerprint of the running configuration, which the
	// heartbeat reports; a reload replaces it.
	configHash atomic.Pointer[string]
	// fingerprintKey keys config.Fingerprint; it is the same on every replica.
	fingerprintKey []byte
}

// buildOptions carries what differs between `serve` and a test.
type buildOptions struct {
	// Blobs overrides the configured blob store; tests pass memstore.
	Blobs storage.BlobStore
	// RemoteOptions adjusts the proxy client; tests point it at stubs.
	RemoteOptions func(*remote.Options)
	// OIDCClient reaches the identity provider; tests pass the stub's.
	OIDCClient *http.Client
	// WorkerPoll overrides how often an idle worker looks for jobs; tests
	// shorten it.
	WorkerPoll time.Duration
	// WorkerBackoff overrides the first retry delay of a failed job; tests
	// shorten it.
	WorkerBackoff time.Duration
	// ExtraHandlers adds job kinds to the worker; tests use it to hold a
	// job running while the server stops.
	ExtraHandlers map[string]worker.Handler
	// WebhookClient sends webhook deliveries; tests pass the receiver's.
	// Redirects are never followed whatever it says.
	WebhookClient *http.Client
	// Mode selects which halves of the server run; the zero value runs both.
	Mode serveMode
	// HeartbeatEvery overrides how often the instances row is refreshed; tests
	// shorten it.
	HeartbeatEvery time.Duration
}

// build migrates the database and wires every component. close finishes the pending upstream failure records, then releases
// the database pool.
func build(ctx context.Context, cfg *config.Config, logger *slog.Logger, bo buildOptions) (*app, func(), error) {
	dbOpts := db.Options{
		URL:            cfg.Database.URL,
		MaxConns:       cfg.Database.MaxConns,
		MinConns:       cfg.Database.MinConns,
		ConnectTimeout: cfg.Database.ConnectTimeout.Duration(),
	}

	logger.InfoContext(ctx, "migrating database", "url", cfg.Database.Redacted())
	if err := db.Migrate(ctx, dbOpts, logger); err != nil {
		return nil, nil, err
	}
	database, err := db.Open(ctx, dbOpts)
	if err != nil {
		return nil, nil, err
	}

	blobs := bo.Blobs
	if blobs == nil {
		blobs, err = openBlobStore(ctx, cfg.Storage)
		if err != nil {
			database.Close()
			return nil, nil, err
		}
	}

	// Every write records its intent on the blobs table first, which is what
	// makes the garbage collector safe beside it (ADR 19).
	casStore := cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, string(cfg.Storage.Backend))))
	reg := registry.New(database, casStore, string(cfg.Storage.Backend))
	warnUpstreamCredentials(ctx, reg, logger)
	jobs := queue.New(database)
	metricsReg := prometheus.NewRegistry()
	collector, err := gc.New(gc.Options{
		Database: database,
		CAS:      casStore,
		Grace:    cfg.Worker.GC.Grace.Duration(),
		Logger:   logger,
	})
	if err != nil {
		database.Close()
		return nil, nil, err
	}
	creds := config.NewCredentialStore(cfg.Credentials)
	notifier := notify.New(notify.Options{
		Webhooks:    webhooksFromConfig(cfg.Notifications),
		MaxAttempts: cfg.Notifications.MaxAttempts,
		PublicURL:   cfg.PublicURL,
		Version:     version.Version,
	})
	webhookMx, err := newWebhookMetrics(metricsReg)
	if err != nil {
		database.Close()
		return nil, nil, err
	}
	deliverer := notify.NewDeliverer(notify.DelivererOptions{
		Notifier: notifier, DB: database, Client: bo.WebhookClient, Logger: logger,
	})

	var scanner *scan.Scanner
	var scanMx *scanMetrics
	if cfg.Scanning.Enabled {
		// Jobs are enqueued whenever scanning is on, so a worker elsewhere (or
		// started later) can run them. Only a process that runs the worker
		// builds the scanner and prepares its cache directory.
		if effectiveWorker(cfg, bo.Mode) {
			scanner, scanMx, err = buildScanner(ctx, cfg.Scanning, logger, casStore, database.Queries(), evidence.New(database, casStore, string(cfg.Storage.Backend)), metricsReg)
			if err != nil {
				database.Close()
				return nil, nil, err
			}
		}
		reg.SetScanOnPublish(true)
	}
	if scanner != nil {
		scanner.SetNotifier(notifier)
	}

	remoteOpts := remote.Options{Registry: reg, Logger: logger, Credentials: creds}
	if bo.RemoteOptions != nil {
		bo.RemoteOptions(&remoteOpts)
	}
	remoteClient := remote.New(remoteOpts)
	resolver := resolve.New(reg, remoteClient)
	reconciler := reconcile.New(database, reg, creds.Names)

	if cfg.Auth.StaticToken == config.DevStaticToken {
		logger.WarnContext(ctx, "auth.static_token is the development default; anyone who has read the README is an administrator of this server")
	}
	tokens := auth.NewTokenService(database)
	chain := auth.NewChain(cfg.Auth.StaticToken, tokens, nil, cfg.Auth.Admins)
	var sessions http.Handler
	// A worker-only process serves no auth route and checks no token, so it
	// does not contact the identity provider.
	if o := cfg.Auth.OIDC; o != nil && bo.Mode != serveWorker {
		verifier, err := auth.NewOIDC(ctx, auth.OIDCConfig{
			Issuer:        o.Issuer,
			ClientID:      o.ClientID,
			GroupsClaim:   o.GroupsClaim,
			UsernameClaim: o.UsernameClaim,
			HTTPClient:    bo.OIDCClient,
		})
		if err != nil {
			// Not fatal: CI and the operator keep working on machine and
			// bootstrap tokens, and discovery is retried on demand.
			logger.WarnContext(ctx, "identity provider discovery failed; user tokens are refused until it succeeds",
				"issuer", o.Issuer, "error", err)
		}
		chain.SetOIDC(verifier)
		sessions = auth.NewSessions(auth.SessionConfig{
			ClientID:     o.ClientID,
			ClientSecret: o.ClientSecret,
			RedirectURL:  o.RedirectURL,
			Scopes:       o.Scopes,
		}, verifier, chain).Handler()
	}
	// A virtual repository answers only from members the caller may read.
	resolver.SetMemberAccess(func(ctx context.Context, m model.Repository) bool {
		p, _ := auth.PrincipalFromContext(ctx)
		return auth.Authorize(p, m, auth.RoleRead) == nil
	})

	lifecycleSvc := lifecycle.New(database)
	lifecycleSvc.SetLogger(logger)
	lifecycleSvc.SetNotifier(notifier)
	// Every serve mode that can answer a decision records it; the worker-only
	// mode serves no API, so its recorder simply stays idle. Closed in the
	// cleanup below, before the pool.
	droppedDecisions := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sindri_decision_records_dropped_total",
		Help: "Admission decision records lost before they were stored: the buffer was full, or a write failed. The decisions themselves were answered.",
	})
	if err := metricsReg.Register(droppedDecisions); err != nil {
		database.Close()
		return nil, nil, fmt.Errorf("registering decision log metrics: %w", err)
	}
	decisionLog := lifecycle.NewDecisionLog(ctx, lifecycle.NewDecisionSink(database, logger), lifecycle.DecisionLogOptions{
		Logger: logger,
		OnDrop: func(n int) { droppedDecisions.Add(float64(n)) },
	})
	lifecycleSvc.SetDecisionRecorder(decisionLog)
	if path := cfg.Signatures.TrustedRoot; path != "" {
		// Not fatal: key-signed bundles verify without a root. A keyless
		// promotion will refuse with this cause.
		if _, err := os.Stat(path); err != nil {
			logger.Warn("signatures.trustedRoot is not readable; keyless signature gates will refuse until it is", "path", path, "error", err)
		}
	}
	lifecycleSvc.SetSignatureVerifier(sigverify.New(database.Queries(), casStore, sigverify.NewRoots(sigverify.RootConfig{
		Path:     cfg.Signatures.TrustedRoot,
		CacheDir: cfg.Signatures.ResolvedTUFCacheDir,
	})))
	evidenceSvc := evidence.New(database, casStore, string(cfg.Storage.Backend))
	signIn := cfg.Auth.OIDC != nil && cfg.Auth.OIDC.RedirectURL != ""
	uiHandler, err := ui.Handler(ui.Options{
		Registry:  reg,
		Lifecycle: lifecycleSvc,
		Evidence:  evidenceSvc,
		Notifier:  notifier,
		NotifyDB:  database,
		PublicURL: cfg.PublicURL,
		Logger:    logger,
		RequestID: server.RequestIDFromContext,
		SignOut:   signIn,
		DocsURL:   cfg.UI.DocsURL,

		ScanEnabled: cfg.Scanning.Enabled,
	})
	if err != nil {
		decisionLog.Close()
		database.Close()
		return nil, nil, err
	}

	apiHandler := api.Handler(api.Options{
		Registry:    reg,
		Lifecycle:   lifecycleSvc,
		Evidence:    evidenceSvc,
		Auth:        chain,
		RequestID:   server.RequestIDFromContext,
		Credentials: creds.Names,
		Reconciler:  reconciler,
		Tokens:      tokens,
		GC:          collector,
		Queue:       jobs,
		ScanEnabled: cfg.Scanning.Enabled,
		Notifier:    notifier,
		NotifyDB:    database,
	})
	ociHandler := oci.Handler(oci.Options{
		Resolver: resolver,
		CAS:      casStore,
		Auth:     chain,
	})
	pypiHandler := pypi.Handler(pypi.Options{
		Resolver: resolver,
		Auth:     chain,
	})
	npmHandler := npm.Handler(npm.Options{
		Resolver:  resolver,
		Auth:      chain,
		Verifier:  chain,
		PublicURL: cfg.PublicURL,
	})

	hfHandler := huggingface.Handler(huggingface.Options{
		Resolver:  resolver,
		Auth:      chain,
		PublicURL: cfg.PublicURL,
		Logger:    logger,
		RequestID: server.RequestIDFromContext,
	})

	var approvedFindings func(context.Context) (map[string]int64, error)
	if cfg.Scanning.Enabled {
		approvedFindings = approvedFindingCounts(database.Queries())
	}

	serverOpts := server.Options{
		Address:           cfg.Listen.Address,
		ReadHeaderTimeout: cfg.Listen.ReadHeaderTimeout.Duration(),
		ShutdownTimeout:   cfg.Listen.ShutdownTimeout.Duration(),
		Database:          database,
		Blobs:             blobs,
		API:               apiHandler,
		OCI:               ociHandler,
		PyPI:              pypiHandler,
		NPM:               npmHandler,
		HuggingFace:       hfHandler,
		Auth:              sessions,
		// Read-only, GET and HEAD only, every page authorized (ADR 21).
		UI:          auth.GuardUI(chain, uiHandler, signIn, cfg.UI.DocsURL),
		Logger:      logger,
		Metrics:     metricsReg,
		QueueCounts: jobs.Counts,
		// Nil with scanning off, so the gauge has no series then.
		ApprovedFindings: approvedFindings,
		Instances:        liveInstanceGroups(database.Queries()),
	}
	if bo.Mode == serveWorker {
		// A worker-only process serves no protocol: only the operational
		// routes server.New always mounts remain, which need no
		// authorization and expose no repository data.
		serverOpts.API, serverOpts.OCI, serverOpts.PyPI = nil, nil, nil
		serverOpts.NPM, serverOpts.HuggingFace, serverOpts.Auth, serverOpts.UI = nil, nil, nil, nil
	}
	srv, err := server.New(serverOpts)
	if err != nil {
		decisionLog.Close()
		database.Close()
		return nil, nil, err
	}

	fpKey, err := loadFingerprintKey(ctx, database)
	if err != nil {
		decisionLog.Close()
		database.Close()
		return nil, nil, err
	}
	fingerprint, err := config.Fingerprint(cfg, fpKey)
	if err != nil {
		decisionLog.Close()
		database.Close()
		return nil, nil, fmt.Errorf("fingerprinting the configuration: %w", err)
	}

	a := &app{
		logger:      logger,
		db:          database,
		reg:         reg,
		reconciler:  reconciler,
		credentials: creds,
		auth:        chain,
		server:      srv,
		blobs:       blobs,
		cas:         casStore,
		queue:       jobs,
		collector:   collector,
		scanner:     scanner,
		scanMetrics: scanMx,

		notifier:       notifier,
		deliverer:      deliverer,
		webhookMetrics: webhookMx,

		mode:       bo.Mode,
		instanceID: instanceID(),

		fingerprintKey: fpKey,
	}
	a.configHash.Store(&fingerprint)
	return a, func() {
		// After the server stopped (serve returned) and before the pool closes:
		// the last upstream failure records are written through it.
		remoteClient.Shutdown()
		decisionLog.Close()
		database.Close()
	}, nil
}

// reconcileFile converges the database onto the desired state of a
// sindri.yaml. It never prunes: removing a repository from the file marks it as
// orphaned, and an administrator may then delete it through the API. A file with
// no desired state left orphans everything it declared before.
func (a *app) reconcileFile(ctx context.Context, cfg *config.Config) error {
	if cfg.Desired == nil {
		orphaned, err := a.reconciler.OrphanFileRepositories(ctx)
		if err != nil {
			return fmt.Errorf("reconciling configuration: %w", err)
		}
		a.warnOrphaned(ctx, orphaned)
		return nil
	}
	res, err := a.reconciler.Reconcile(ctx, cfg.Desired, reconcile.Options{
		Source: model.SourceFile,
		Scope:  reconcile.Scope{Global: true},
	})
	if err != nil {
		return fmt.Errorf("reconciling configuration: %w", err)
	}
	ch := res.Repositories
	updated := make([]string, 0, len(ch.Updated))
	for _, u := range ch.Updated {
		updated = append(updated, u.Name)
	}
	a.logger.InfoContext(ctx, "reconciled configuration",
		"created", strings.Join(ch.Created, ","),
		"updated", strings.Join(updated, ","),
		"unchanged", len(ch.Unchanged),
		"stages_changed", res.Stages != nil,
	)
	a.warnOrphaned(ctx, ch.Orphaned)
	return nil
}

func (a *app) warnOrphaned(ctx context.Context, names []string) {
	if len(names) == 0 {
		return
	}
	a.logger.WarnContext(ctx, "repositories are no longer in the configuration file; they stay on the server with their packages until an administrator deletes them with DELETE /api/v1/repositories/{name}",
		"orphaned", strings.Join(names, ","))
}

// buildScanner is the one place the scanning configuration meets the scan
// package. It prepares Trivy's cache directory, which fails startup when
// someone else could write the vulnerability database there.
func buildScanner(ctx context.Context, sc config.Scanning, logger *slog.Logger, store *cas.Store, placement *db.Queries, ev *evidence.Service, reg prometheus.Registerer) (*scan.Scanner, *scanMetrics, error) {
	cacheDir, err := sc.ResolvedCacheDir()
	if err != nil {
		return nil, nil, err
	}
	if err := scan.PrepareCacheDir(cacheDir); err != nil {
		return nil, nil, fmt.Errorf("scanning.cacheDir: %w", err)
	}
	sweepStaging(ctx, logger, filepath.Join(cacheDir, "sindri-staging"), sc.JobTimeout.Duration())
	mx, err := newScanMetrics(reg)
	if err != nil {
		return nil, nil, err
	}
	if _, err := exec.LookPath(sc.Trivy); err != nil {
		// Not fatal: scan jobs fail and retry until Trivy appears, and the
		// operator may be about to mount it.
		logger.WarnContext(ctx, "the configured scanning.trivy executable was not found; scan jobs will fail until it is installed",
			"trivy", sc.Trivy, "error", err)
	}
	logger.InfoContext(ctx, "scanning enabled",
		"trivy", sc.Trivy,
		"cache_dir", cacheDir,
		"db_mirror", sc.DBRepository != "", // the values may carry credentials
		"java_db_mirror", sc.JavaDBRepository != "",
		"skip_db_update", sc.SkipDBUpdate,
		"offline_scan", sc.OfflineScan)
	return scan.New(store, ev, placement, scan.Options{
		Trivy:            sc.Trivy,
		DBRepository:     sc.DBRepository,
		JavaDBRepository: sc.JavaDBRepository,
		CacheDir:         cacheDir,
		TempDir:          filepath.Join(cacheDir, "sindri-staging"),
		Timeout:          sc.Timeout.Duration(),
		JobTimeout:       sc.JobTimeout.Duration(),
		SkipDBUpdate:     sc.SkipDBUpdate,
		OfflineScan:      sc.OfflineScan,
		MaxUnpackedBytes: sc.MaxUnpackedBytes,
	}, logger), mx, nil
}

// stagingSweepMargin keeps clock and mtime coarseness from ever making a
// live job's staging directory look stale.
const stagingSweepMargin = 10 * time.Minute

// sweepStaging removes staging directories a killed process left behind. The
// job deadline bounds a live job, so anything older than it plus a margin is
// abandoned. With no deadline configured nothing can be proven stale, so it
// does nothing. A failure is logged and never stops startup.
func sweepStaging(ctx context.Context, logger *slog.Logger, dir string, jobTimeout time.Duration) {
	if jobTimeout <= 0 || logger == nil {
		return
	}
	res, err := scan.SweepStaging(dir, jobTimeout+stagingSweepMargin)
	if err != nil {
		logger.WarnContext(ctx, "sweeping stale scan staging directories failed; continuing", "dir", dir, "error", err)
	}
	if res.Removed > 0 {
		logger.InfoContext(ctx, "removed stale scan staging directories", "count", res.Removed, "bytes", res.Bytes)
	}
}

// approvedFindingCounts reads sindri_approved_findings: the approved subjects
// whose newest Sindri scan has a finding, by severity (ADR 31).
func approvedFindingCounts(q *db.Queries) func(context.Context) (map[string]int64, error) {
	return func(ctx context.Context) (map[string]int64, error) {
		rows, err := q.CountApprovedSubjectsBySeverity(ctx)
		if err != nil {
			return nil, fmt.Errorf("counting approved subjects by severity: %w", err)
		}
		counts := make(map[string]int64, len(rows))
		for _, r := range rows {
			counts[r.Severity] = r.Subjects
		}
		return counts, nil
	}
}

// liveInstanceGroups reads the live serve processes for sindri_instances and
// sindri_instances_mismatched. Every replica reads the same table, so every
// replica reports the same numbers.
func liveInstanceGroups(q *db.Queries) func(context.Context) ([]server.InstanceGroup, error) {
	return func(ctx context.Context) ([]server.InstanceGroup, error) {
		rows, err := q.CountLiveInstances(ctx)
		if err != nil {
			return nil, fmt.Errorf("counting live instances: %w", err)
		}
		groups := make([]server.InstanceGroup, 0, len(rows))
		for _, r := range rows {
			groups = append(groups, server.InstanceGroup{Mode: r.Mode, Version: r.Version, ConfigHash: r.ConfigHash, Count: r.Instances})
		}
		return groups, nil
	}
}

// warnUpstreamCredentials logs one warning per proxy repository whose stored
// upstream URL carries credentials. Such a row predates their refusal
// (SIN-116): it keeps working, and only the repository's name is logged.
func warnUpstreamCredentials(ctx context.Context, reg *registry.Registry, logger *slog.Logger) {
	names, err := reg.ProxiesWithUpstreamCredentials(ctx)
	if err != nil {
		logger.WarnContext(ctx, "could not check proxy upstream URLs for credentials", "error", err)
		return
	}
	for _, name := range names {
		logger.WarnContext(ctx, "proxy repository's upstream URL carries credentials; move them to the credentials section and recreate the repository",
			"repository", name)
	}
}
