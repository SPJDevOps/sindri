package sigverify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// tufRoots is a Roots whose fetch is scripted and whose clock is ours.
func tufRoots(t *testing.T, clk *clock, fetch func() (root.TrustedMaterial, error)) (*Roots, *int) {
	t.Helper()
	calls := 0
	r := NewRoots(RootConfig{CacheDir: func() (string, error) { return t.TempDir(), nil }})
	r.now = clk.now
	r.fetch = func(context.Context, string) (root.TrustedMaterial, error) {
		calls++
		return fetch()
	}
	return r, &calls
}

func TestRoots_AStaleRootIsKeptOnlyForAWhenTheRefreshFails(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	down := false
	clk := &clock{t: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	r, calls := tufRoots(t, clk, func() (root.TrustedMaterial, error) {
		if down {
			return nil, errors.New("mirror unreachable")
		}
		return vs, nil
	})
	ctx := context.Background()
	if _, err := r.TrustedMaterial(ctx); err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	down = true

	clk.advance(refetchAfter + time.Minute)
	if _, err := r.TrustedMaterial(ctx); err != nil {
		t.Errorf("a failed refresh one day in: %v, want the previous root", err)
	}
	// The failed refresh is not retried on every promotion.
	before := *calls
	if _, err := r.TrustedMaterial(ctx); err != nil || *calls != before {
		t.Errorf("second call: err=%v, fetches %d -> %d, want the cached root without a fetch", err, before, *calls)
	}

	// The root is refreshed again once the throttle passes, and recovery resets the age.
	clk.advance(24 * time.Hour * 6)
	if _, err := r.TrustedMaterial(ctx); err != nil {
		t.Errorf("six days on, last success under seven: %v, want the previous root", err)
	}
	clk.advance(24 * time.Hour * 2)
	if _, err := r.TrustedMaterial(ctx); err == nil {
		t.Error("eight days since the last successful fetch: got a root, want it refused (TUF freeze protection)")
	}
	down = false
	clk.advance(retryAfter + time.Second)
	if _, err := r.TrustedMaterial(ctx); err != nil {
		t.Errorf("after the mirror came back: %v, want a fresh root", err)
	}
}
