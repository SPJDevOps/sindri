package main

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"
)

// caReloader holds the CA certificates that may sign the API server's client
// certificate, from admission.tls.clientCAFile. Like certReloader it reads the
// file again when its modification time changes, looking at most once per
// interval. A file that is missing or unusable on a later look keeps the old
// pool and warns: the kept CA is still trusted, so the operator has to see it.
type caReloader struct {
	path     string
	interval time.Duration
	now      func() time.Time
	logger   *slog.Logger

	mu        sync.Mutex
	pool      *x509.CertPool
	checkedAt time.Time
	mod       time.Time
}

func newCAReloader(path string, interval time.Duration, logger *slog.Logger) (*caReloader, error) {
	r := &caReloader{path: path, interval: interval, now: time.Now, logger: logger}
	if err := r.load(); err != nil {
		return nil, err
	}
	r.checkedAt = r.now()
	return r, nil
}

// load reads the file and replaces the pool.
func (r *caReloader) load() error {
	info, err := os.Stat(r.path)
	if err != nil {
		return fmt.Errorf("reading admission.tls.clientCAFile: %w", err)
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		return fmt.Errorf("reading admission.tls.clientCAFile: %w", err)
	}
	pool, err := parseCAPool(data)
	if err != nil {
		return fmt.Errorf("admission.tls.clientCAFile %s: %w", r.path, err)
	}
	r.pool, r.mod = pool, info.ModTime()
	return nil
}

// parseCAPool is strict where x509.CertPool.AppendCertsFromPEM is not: it
// skips what it cannot read, and a CA file that trusts less or more than its
// author meant is not something to start with. Every block must be a
// certificate that parses, at least one must be there, and nothing but
// whitespace may follow. Comments before a certificate, as openssl writes
// them, are allowed.
func parseCAPool(data []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	// pem.Decode skips a damaged block when a good one follows it, so the
	// blocks it returns are counted against the ones the file begins.
	begun := bytes.Count(data, []byte("-----BEGIN"))
	count := 0
	for {
		block, rest := pem.Decode(data)
		if block == nil {
			if len(bytes.TrimSpace(data)) > 0 {
				return nil, errors.New("holds text that is not a PEM block after the last certificate")
			}
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("holds a %s block; only CERTIFICATE blocks are allowed", block.Type)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("holds a certificate that does not parse: %w", err)
		}
		pool.AddCert(cert)
		count++
		data = rest
	}
	if count == 0 {
		return nil, errors.New("holds no certificate")
	}
	if count != begun {
		return nil, fmt.Errorf("begins %d PEM blocks but only %d can be read", begun, count)
	}
	return pool, nil
}

// Pool returns the current pool, reading the file again first when it changed.
func (r *caReloader) Pool() *x509.CertPool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := r.now(); now.Sub(r.checkedAt) >= r.interval {
		r.checkedAt = now
		info, err := os.Stat(r.path)
		switch {
		case err != nil:
			r.logger.Warn("admission.tls.clientCAFile cannot be read; the previous CA is still trusted", "path", r.path, "error", err)
		case !info.ModTime().Equal(r.mod):
			// A failure keeps the old pool and the old time, so the next
			// check tries again.
			if err := r.load(); err != nil {
				r.logger.Warn("admission.tls.clientCAFile is unusable; the previous CA is still trusted", "path", r.path, "error", err)
			}
		}
	}
	return r.pool
}

// clientVerifier decides whether the caller of the webhook presented a
// certificate from the configured CA.
type clientVerifier struct {
	cas *caReloader
	// names are the accepted common names or DNS names. Empty accepts any
	// certificate of the CA.
	names []string
}

// Authenticate checks the certificate the caller presented in the handshake.
// It runs on every request, against the current pool, so a CA that was removed
// stops open connections as well as new ones. The handshake already proved the
// caller holds the key of the first certificate.
func (v *clientVerifier) Authenticate(r *http.Request) error {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return errors.New("no client certificate presented")
	}
	leaf := r.TLS.PeerCertificates[0]
	intermediates := x509.NewCertPool()
	for _, c := range r.TLS.PeerCertificates[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         v.cas.Pool(),
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return fmt.Errorf("client certificate %q is not valid for this webhook: %w", leaf.Subject.CommonName, err)
	}
	if len(v.names) == 0 {
		return nil
	}
	for _, want := range v.names {
		if leaf.Subject.CommonName == want {
			return nil
		}
		for _, dns := range leaf.DNSNames {
			if dns == want {
				return nil
			}
		}
	}
	return fmt.Errorf("client certificate %q has none of the accepted names", leaf.Subject.CommonName)
}
