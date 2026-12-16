package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/spf13/cobra"

	"github.com/spj/sindri/internal/admission"
	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/server"
)

// certCheckInterval is how often the served certificate's files are looked at.
const certCheckInterval = 10 * time.Second

func newAdmissionCmd() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "admission",
		Short: "Run the Kubernetes admission webhook",
		Long: `Run the Kubernetes admission webhook (SIN-40).

Reads the admission section of one configuration file. Serves /mutate, which pins
image tags from Sindri to digests, and /validate, which refuses a pod whose images
Sindri has not approved for its namespace's environment, over TLS on
admission.listen. Serves /metrics over plain HTTP on admission.metricsListen.
The certificate is read again when either file changes.

Every failure to reach Sindri or the Kubernetes API denies the pod.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if configPath == "" {
				return errors.New("--config is required: the path to the file with the admission section")
			}
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			if err := cfg.Admission.Require(); err != nil {
				return err
			}
			ns, err := admission.NewInClusterNamespaces(admission.ServiceAccountTokenPath, admission.ServiceAccountCAPath,
				net.JoinHostPort(os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")))
			if err != nil {
				return err
			}
			return runAdmission(cmd.Context(), cfg, admissionHooks{namespaces: ns})
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "path to the configuration file holding the admission section")
	return cmd
}

// admissionHooks are what a test substitutes for the cluster.
type admissionHooks struct {
	// namespaces reads namespace labels; production passes the in-cluster reader.
	namespaces admission.NamespaceLabeler
	// listening is told the bound TLS and metrics addresses.
	listening func(tlsAddr, metricsAddr string)
	// certCheck is how often the certificate files are looked at; 0 means ten seconds.
	certCheck time.Duration
}

func runAdmission(parent context.Context, cfg *config.Config, hooks admissionHooks) error {
	a := cfg.Admission
	logger, err := server.NewLogger(os.Stderr, server.LogOptions{Level: cfg.Log.Level, Format: cfg.Log.Format})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	sindriURL, err := url.Parse(a.SindriURL)
	if err != nil {
		return errors.New("admission.sindriUrl: is not a URL")
	}
	reg := prometheus.NewRegistry()
	interval := hooks.certCheck
	if interval <= 0 {
		interval = certCheckInterval
	}
	var authenticate func(*http.Request) error
	if a.TLS.ClientCAFile != "" {
		cas, err := newCAReloader(a.TLS.ClientCAFile, interval, logger)
		if err != nil {
			return err
		}
		authenticate = (&clientVerifier{cas: cas, names: a.TLS.ClientNames}).Authenticate
	}
	webhook, err := admission.New(admission.Options{
		SindriURL:        sindriURL,
		Registries:       a.Registries,
		TokenFile:        a.TokenFile,
		Cluster:          a.Cluster,
		EnvironmentLabel: a.EnvironmentLabel,
		// HTTPClient is left nil: New builds one that treats a redirect as an
		// answer and gives up after five seconds.
		Namespaces:   hooks.namespaces,
		Authenticate: authenticate,
		Metrics:      admission.NewMetrics(reg),
		Logger:       logger,
	})
	if err != nil {
		return err
	}

	certs, err := newCertReloader(a.TLS.CertFile, a.TLS.KeyFile, interval)
	if err != nil {
		return err
	}

	var lc net.ListenConfig
	tlsListener, err := lc.Listen(ctx, "tcp", a.Listen)
	if err != nil {
		return fmt.Errorf("listening on admission.listen %s: %w", a.Listen, err)
	}
	metricsListener, err := lc.Listen(ctx, "tcp", a.MetricsListen)
	if err != nil {
		_ = tlsListener.Close()
		return fmt.Errorf("listening on admission.metricsListen %s: %w", a.MetricsListen, err)
	}

	tlsConfig := &tls.Config{GetCertificate: certs.GetCertificate, MinVersion: tls.VersionTLS12}
	if authenticate != nil {
		// The certificate is asked for, not verified, here. The handler
		// verifies it on every request against the current pool, because
		// kubelet probes of /healthz present no certificate (so the TLS layer
		// cannot require one), a CA that is removed must stop open keep-alive
		// connections and resumed sessions too (so a handshake-time check is
		// not enough), and a wrong certificate should get a readable 403 and
		// a metric instead of a TLS alert. The handshake still proves the
		// caller holds the key of the certificate it presents.
		tlsConfig.ClientAuth = tls.RequestClientCert
	}
	tlsServer := &http.Server{
		Handler:           webhook.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         tlsConfig,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	metricsServer := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	logger.InfoContext(ctx, "admission webhook listening", "tls", tlsListener.Addr().String(), "metrics", metricsListener.Addr().String(),
		"clientAuthentication", authenticate != nil)
	if hooks.listening != nil {
		hooks.listening(tlsListener.Addr().String(), metricsListener.Addr().String())
	}

	errs := make(chan error, 2)
	var serving sync.WaitGroup
	serving.Go(func() { errs <- tlsServer.ServeTLS(tlsListener, "", "") })
	serving.Go(func() { errs <- metricsServer.Serve(metricsListener) })

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errs:
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = tlsServer.Shutdown(shutdownCtx)
	_ = metricsServer.Shutdown(shutdownCtx)
	serving.Wait()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return fmt.Errorf("serving: %w", serveErr)
	}
	return nil
}

// certReloader serves a key pair from two files and reads them again when
// either one's modification time changes, looking at most once per interval.
// A pair that fails to load leaves the previous one in place: a half-written
// rotation must not take the webhook down, and an expired certificate is
// the operator's alert to raise, not a reason to stop answering.
type certReloader struct {
	certPath, keyPath string
	interval          time.Duration
	now               func() time.Time

	mu        sync.Mutex
	pair      *tls.Certificate
	checkedAt time.Time
	certMod   time.Time
	keyMod    time.Time
}

func newCertReloader(certPath, keyPath string, interval time.Duration) (*certReloader, error) {
	r := &certReloader{certPath: certPath, keyPath: keyPath, interval: interval, now: time.Now}
	if _, err := r.load(); err != nil {
		return nil, err
	}
	r.checkedAt = r.now()
	return r, nil
}

// load reads the pair and records the times it read.
func (r *certReloader) load() (*tls.Certificate, error) {
	certMod, keyMod, err := r.modTimes()
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		return nil, fmt.Errorf("loading the admission.tls certificate and key: %w", err)
	}
	r.pair, r.certMod, r.keyMod = &pair, certMod, keyMod
	return &pair, nil
}

func (r *certReloader) modTimes() (cert, key time.Time, err error) {
	c, err := os.Stat(r.certPath)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("reading admission.tls.certFile: %w", err)
	}
	k, err := os.Stat(r.keyPath)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("reading admission.tls.keyFile: %w", err)
	}
	return c.ModTime(), k.ModTime(), nil
}

// GetCertificate is the tls.Config callback.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := r.now(); now.Sub(r.checkedAt) >= r.interval {
		r.checkedAt = now
		if certMod, keyMod, err := r.modTimes(); err == nil && (!certMod.Equal(r.certMod) || !keyMod.Equal(r.keyMod)) {
			// A failure keeps the old pair, and the times stay as they were so
			// the next check tries again.
			_, _ = r.load()
		}
	}
	return r.pair, nil
}
