//go:build integration

package ui

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
)

// flakyProxy is a PyPI proxy whose upstream the test switches between failing
// and answering, read through a real remote client.
type flakyProxy struct {
	e      *env
	client *remote.Client
	ok     atomic.Bool
	host   string
}

func newFlakyProxy(t *testing.T, e *env) *flakyProxy {
	t.Helper()
	f := &flakyProxy{e: e}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if f.ok.Load() {
			w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
			_, _ = w.Write([]byte(`{"meta":{"api-version":"1.0"},"name":"left-pad","files":[]}`))
			return
		}
		http.Error(w, "body-secret-xyz", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.host = u.Host
	if _, err := e.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "flaky", Type: model.RepoTypeProxy, Protocol: model.ProtocolPyPI, UpstreamURL: srv.URL, TTLSeconds: 60,
		Access: model.Access{Read: []string{auth.Authenticated}},
	}); err != nil {
		t.Fatal(err)
	}
	f.client = remote.New(remote.Options{Registry: e.reg, Timeout: 2 * time.Second})
	return f
}

func (f *flakyProxy) read(t *testing.T) error {
	t.Helper()
	_, err := f.client.FetchPyPIIndex(t.Context(), "flaky", "left-pad")
	f.client.Drain()
	return err
}

func TestUI_ProxyPageShowsTheLastUpstreamError(t *testing.T) {
	e := newEnv(t)
	f := newFlakyProxy(t, e)

	if body := e.get("bob", "/ui/r/flaky").body; strings.Contains(body, "Last upstream error") {
		t.Fatalf("a proxy that never failed shows an error:\n%s", body)
	}
	if err := f.read(t); err == nil {
		t.Fatal("the failing upstream answered")
	}
	body := e.get("bob", "/ui/r/flaky").body
	for _, want := range []string{"Last upstream error", "just now", "503 from " + f.host} {
		if !strings.Contains(body, want) {
			t.Errorf("proxy page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "body-secret-xyz") {
		t.Error("the upstream's response body reached the page")
	}
}

func TestUI_ALaterSuccessfulFetchHidesTheUpstreamError(t *testing.T) {
	e := newEnv(t)
	f := newFlakyProxy(t, e)
	if err := f.read(t); err == nil {
		t.Fatal("the failing upstream answered")
	}
	f.ok.Store(true)
	time.Sleep(20 * time.Millisecond) // the success must be later than the failure
	if err := f.read(t); err != nil {
		t.Fatalf("read after recovery: %v", err)
	}
	if body := e.get("bob", "/ui/r/flaky").body; strings.Contains(body, "Last upstream error") {
		t.Errorf("a fetch that succeeded after the failure did not hide it:\n%s", body)
	}
}

func TestUI_UpstreamErrorNeverShowsUpstreamCredentials(t *testing.T) {
	e := newEnv(t)
	f := newFlakyProxy(t, e)
	// A URL stored before credentials were refused (SIN-116) carries a token.
	if _, err := e.pool.Exec(t.Context(),
		`UPDATE remotes SET upstream_url = replace(upstream_url, '://', '://s3cr3t-token:p4ssw0rd@') WHERE upstream_url LIKE $1`, "%"+f.host+"%"); err != nil {
		t.Fatal(err)
	}
	if err := f.read(t); err == nil {
		t.Fatal("the failing upstream answered")
	}
	var row string
	if err := e.pool.QueryRow(t.Context(), `SELECT e::text FROM proxy_upstream_errors e`).Scan(&row); err != nil {
		t.Fatalf("no failure stored: %v", err)
	}
	body := e.get("bob", "/ui/r/flaky").body
	if !strings.Contains(body, "503 from "+f.host) {
		t.Fatalf("the page lacks the error:\n%s", body)
	}
	for _, secret := range []string{"s3cr3t-token", "p4ssw0rd"} {
		if strings.Contains(row, secret) || strings.Contains(body, secret) {
			t.Errorf("credential %q reached the stored row or the page", secret)
		}
	}
}
