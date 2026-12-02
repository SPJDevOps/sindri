//go:build integration

package remote_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/testsupport"
)

type failEnv struct {
	reg      *registry.Registry
	client   *remote.Client
	database *db.DB
	host     string // host:port of the upstream
	status   atomic.Int32
}

func newFailEnv(t *testing.T, opts ...func(*remote.Options)) *failEnv {
	t.Helper()
	database := testsupport.MigratedDB(t)
	store := cas.New(memstore.New(), cas.WithReserver(db.NewBlobReserver(database, "memory")))
	e := &failEnv{reg: registry.New(database, store, "memory"), database: database}
	e.status.Store(http.StatusServiceUnavailable)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Echo", "secret-header")
		http.Error(w, "body with secret-body-token", int(e.status.Load()))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	e.host = u.Host
	if _, err := e.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "pypi", Type: model.RepoTypeProxy, Protocol: model.ProtocolPyPI, UpstreamURL: srv.URL, TTLSeconds: 60,
	}); err != nil {
		t.Fatal(err)
	}
	o := remote.Options{Registry: e.reg, Timeout: 2 * time.Second}
	for _, f := range opts {
		f(&o)
	}
	e.client = remote.New(o)
	return e
}

// fetch makes one failing read and waits for the best-effort write to finish.
func (e *failEnv) fetch(t *testing.T) {
	t.Helper()
	if _, err := e.client.FetchPyPIIndex(t.Context(), "pypi", "left-pad"); !errors.Is(err, remote.ErrUpstreamUnavailable) {
		t.Fatalf("FetchPyPIIndex = %v, want an unavailable upstream", err)
	}
	e.client.Drain()
}

func TestUpstreamError_FailingUpstreamIsRecordedWithStatusAndHost(t *testing.T) {
	e := newFailEnv(t)
	e.fetch(t)
	got, err := e.reg.LastUpstreamError(t.Context(), "pypi")
	if err != nil {
		t.Fatalf("LastUpstreamError: %v", err)
	}
	if got.Kind != registry.UpstreamErrorStatus || got.Status != http.StatusServiceUnavailable || got.Host != e.host {
		t.Errorf("recorded %+v, want status 503 from %s", got, e.host)
	}
	if time.Since(got.OccurredAt) > time.Minute {
		t.Errorf("OccurredAt %v is not recent", got.OccurredAt)
	}
}

func TestUpstreamError_NoCredentialOrBodyIsStored(t *testing.T) {
	e := newFailEnv(t)
	// A URL stored before credentials were refused (SIN-116) carries a token.
	if _, err := e.database.Pool().Exec(t.Context(),
		`UPDATE remotes SET upstream_url = replace(upstream_url, '://', '://s3cr3t-token:p4ssw0rd@')`); err != nil {
		t.Fatal(err)
	}
	e.fetch(t)
	var row string
	if err := e.database.Pool().QueryRow(t.Context(), `SELECT e::text FROM proxy_upstream_errors e`).Scan(&row); err != nil {
		t.Fatalf("no row stored: %v", err)
	}
	for _, secret := range []string{"s3cr3t-token", "p4ssw0rd", "secret-header", "secret-body-token", "http://"} {
		if strings.Contains(row, secret) {
			t.Errorf("stored row %q contains %q", row, secret)
		}
	}
	if !strings.Contains(row, e.host) {
		t.Errorf("stored row %q lacks the host %s", row, e.host)
	}
}

func TestUpstreamError_ABurstOfFailuresIsOneWritePerWindow(t *testing.T) {
	clock := &fakeClock{now: time.Now()}
	e := newFailEnv(t, func(o *remote.Options) { o.Now = clock.Now })
	e.fetch(t) // 503 is the one written
	e.status.Store(http.StatusBadGateway)
	for range 10 {
		e.fetch(t)
	}
	got, err := e.reg.LastUpstreamError(t.Context(), "pypi")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != http.StatusServiceUnavailable {
		t.Errorf("a burst rewrote the row: status %d, want the first failure's 503", got.Status)
	}

	// Past the window the next failure replaces it, in this process and in the database.
	clock.advance(61 * time.Second)
	e.fetch(t)
	got, err = e.reg.LastUpstreamError(t.Context(), "pypi")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != http.StatusBadGateway {
		t.Errorf("status %d after the window, want 502", got.Status)
	}
}

func TestUpstreamError_DatabaseThrottleHoldsAcrossProcesses(t *testing.T) {
	now := time.Now()
	e := newFailEnv(t)
	for i, tc := range []struct {
		offset time.Duration
		status int
		wrote  bool
	}{
		{0, 503, true},
		{30 * time.Second, 502, false},
		{61 * time.Second, 504, true},
	} {
		wrote, err := e.reg.RecordUpstreamError(t.Context(), "pypi", registry.UpstreamError{
			OccurredAt: now.Add(tc.offset), Kind: registry.UpstreamErrorStatus, Status: tc.status, Host: "h",
		})
		if err != nil || wrote != tc.wrote {
			t.Errorf("write %d: wrote=%v err=%v, want wrote=%v", i, wrote, err, tc.wrote)
		}
	}
	got, _ := e.reg.LastUpstreamError(t.Context(), "pypi")
	if got.Status != 504 {
		t.Errorf("status %d, want 504", got.Status)
	}
}

func TestUpstreamError_UnreachableUpstreamIsANetworkError(t *testing.T) {
	e := newFailEnv(t)
	if _, err := e.database.Pool().Exec(t.Context(), `UPDATE remotes SET upstream_url = 'http://127.0.0.1:1'`); err != nil {
		t.Fatal(err)
	}
	e.fetch(t)
	got, err := e.reg.LastUpstreamError(t.Context(), "pypi")
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != registry.UpstreamErrorNetwork || got.Host != "127.0.0.1:1" {
		t.Errorf("recorded %+v, want a network error from 127.0.0.1:1", got)
	}
}

func TestUpstreamError_ANotFoundIsNotAFailure(t *testing.T) {
	e := newFailEnv(t)
	e.status.Store(http.StatusNotFound)
	if _, err := e.client.FetchPyPIIndex(t.Context(), "pypi", "left-pad"); !errors.Is(err, remote.ErrUpstreamNotFound) {
		t.Fatalf("FetchPyPIIndex = %v, want not found", err)
	}
	e.client.Drain()
	if _, err := e.reg.LastUpstreamError(t.Context(), "pypi"); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("LastUpstreamError = %v, want ErrNotFound: a 404 is an answer", err)
	}
}

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }
