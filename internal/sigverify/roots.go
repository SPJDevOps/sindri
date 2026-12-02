package sigverify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
)

// rootSource supplies the Sigstore trust root. Verification asks for it only
// when a bundle needs it, so a server whose root is unreachable still starts
// and still verifies key-signed bundles (ADR 36).
type rootSource interface {
	TrustedMaterial(ctx context.Context) (root.TrustedMaterial, error)
}

// RootConfig says where the trust root comes from.
type RootConfig struct {
	// Path is a local trusted_root.json. Set, it is the only source and nothing
	// is fetched.
	Path string
	// CacheDir resolves the directory the TUF client keeps its metadata in,
	// when Path is empty. It is a function so that an unknown user cache
	// directory is an error at the first fetch, not at startup.
	CacheDir func() (string, error)
}

const (
	// refetchAfter is how long a root fetched through TUF is used before the
	// TUF client is asked again. A failed refresh keeps the older root for up
	// to maxStale.
	refetchAfter = 12 * time.Hour
	// maxStale is how long after its last successful fetch a root is still
	// used when refreshing it fails. Beyond it, verification that needs the
	// root fails closed.
	maxStale = 7 * 24 * time.Hour
	// retryAfter is how long a failed first fetch is not retried, so an
	// unreachable mirror costs one attempt per window rather than one per
	// promotion.
	retryAfter = 30 * time.Second
	// fetchTimeout bounds one TUF fetch.
	fetchTimeout = 30 * time.Second
)

// Roots is the rootSource the server uses. It is safe for concurrent use.
type Roots struct {
	cfg   RootConfig
	now   func() time.Time
	fetch func(ctx context.Context, cacheDir string) (root.TrustedMaterial, error)

	mu        sync.Mutex
	cached    root.TrustedMaterial
	fetchedAt time.Time
	failedAt  time.Time
	lastErr   error
}

// NewRoots builds a Roots. It reads nothing: a missing or malformed file, or an
// unreachable TUF mirror, surfaces on the first promotion that needs the root,
// as a violation naming the cause.
func NewRoots(cfg RootConfig) *Roots {
	return &Roots{cfg: cfg, now: time.Now, fetch: fetchTUF}
}

// TrustedMaterial returns the trust root, loading it on first use.
func (r *Roots) TrustedMaterial(ctx context.Context) (root.TrustedMaterial, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cfg.Path != "" {
		if r.cached != nil {
			return r.cached, nil
		}
		tr, err := root.NewTrustedRootFromPath(r.cfg.Path)
		if err != nil {
			return nil, fmt.Errorf("reading signatures.trustedRoot: %w", err)
		}
		r.cached = tr
		return tr, nil
	}

	now := r.now()
	if r.cached != nil && now.Sub(r.fetchedAt) < refetchAfter {
		return r.cached, nil
	}
	if r.lastErr != nil && now.Sub(r.failedAt) < retryAfter {
		return r.fallback(now, r.lastErr)
	}
	dir, err := r.cacheDir()
	if err == nil {
		var tm root.TrustedMaterial
		tm, err = r.fetch(ctx, dir)
		if err == nil {
			r.cached, r.fetchedAt, r.lastErr = tm, now, nil
			return tm, nil
		}
	}
	r.failedAt, r.lastErr = now, err
	return r.fallback(now, err)
}

// fallback answers after a failed fetch. A root that verified recently beats
// refusing every promotion because the mirror is down today, but only for
// maxStale since the last successful fetch: TUF's freeze protection is that a
// client refuses metadata it cannot refresh, and keeping a root forever would
// defeat it (ADR 36).
func (r *Roots) fallback(now time.Time, err error) (root.TrustedMaterial, error) {
	if r.cached == nil {
		return nil, err
	}
	if age := now.Sub(r.fetchedAt); age >= maxStale {
		return nil, fmt.Errorf("the trust root was last fetched %s ago, beyond the %s Sindri keeps it, and refreshing it failed: %w",
			age.Round(time.Hour), maxStale, err)
	}
	slog.Warn("refreshing the Sigstore trust root failed; keeping the previous one", "error", err, "fetched_at", r.fetchedAt)
	return r.cached, nil
}

func (r *Roots) cacheDir() (string, error) {
	if r.cfg.CacheDir == nil {
		return "", errors.New("no TUF cache directory configured")
	}
	return r.cfg.CacheDir()
}

// fetchTUF reads the Sigstore public-good trust root through the TUF client.
// The client is not context-aware, so the call runs in its own goroutine and is
// abandoned on timeout or cancellation.
func fetchTUF(ctx context.Context, cacheDir string) (root.TrustedMaterial, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	type result struct {
		tr  *root.TrustedRoot
		err error
	}
	done := make(chan result, 1)
	go func() {
		tr, err := root.FetchTrustedRootWithOptions(tuf.DefaultOptions().WithCachePath(cacheDir))
		done <- result{tr, err}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			return nil, fmt.Errorf("fetching the Sigstore trust root through TUF (cache %s): %w", cacheDir, res.err)
		}
		return res.tr, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("fetching the Sigstore trust root through TUF: %w", ctx.Err())
	}
}
