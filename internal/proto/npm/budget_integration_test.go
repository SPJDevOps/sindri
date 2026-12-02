//go:build integration

package npm

import (
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
	"github.com/spj/sindri/internal/storage/memstore"
)

// A real registry gzips its answer, Go's transport decompresses it, and the length
// is then unknown. The share of the packument budget has to come from the bytes
// read, not from the bound on a document, or every fetch would claim the whole
// budget and run alone (SIN-74).
func TestFetchPackument_UnknownLengthIsChargedByBytesReadNotByTheBound(t *testing.T) {
	f := newFixture(t, testPublicURL)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		defer func() { _ = zw.Close() }()
		_, _ = zw.Write([]byte(`{"name":"` + name + `","dist-tags":{},"versions":{},"filler":"` + strings.Repeat("x", 100<<10) + `"}`))
	}))
	t.Cleanup(upstream.Close)
	f.createRepo(registry.CreateRepositoryParams{Name: "up", Type: model.RepoTypeProxy, UpstreamURL: upstream.URL, TTLSeconds: 3600})

	// 4 MiB of budget admits a few 100 KiB documents at once, and no more than
	// one if each were charged for the 128 MiB bound.
	client := remote.New(remote.Options{Registry: f.reg, NPMPackumentBudgetBytes: 4 << 20})

	first, err := client.FetchNPMPackument(t.Context(), "up", "aaa")
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	defer first.Release()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	second, err := client.FetchNPMPackument(ctx, "up", "bbb")
	if err != nil {
		t.Fatalf("second fetch while the first is held: %v", err)
	}
	second.Release()
}

// A client that reads slowly must not hold any of the budget while it does, or a
// few of them could starve every other reader (SIN-74).
func TestPackument_SlowClientHoldsNoBudgetWhileItReads(t *testing.T) {
	const docBytes = 8 << 20
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		_, _ = w.Write([]byte(`{"name":"` + name + `","dist-tags":{},"versions":{},"filler":"` + strings.Repeat("x", docBytes) + `"}`))
	}))
	t.Cleanup(upstream.Close)
	// Room for one document's parse (8x) and a little more: not for a second
	// parse while the first response's buffer is still charged.
	f := newFixtureRemote(t, testPublicURL, slog.New(slog.NewTextHandler(io.Discard, nil)),
		remote.Options{NPMPackumentBudgetBytes: 9 * docBytes}, memstore.New())
	f.createRepo(registry.CreateRepositoryParams{Name: "up", Type: model.RepoTypeProxy, UpstreamURL: upstream.URL, TTLSeconds: 3600})

	slow, err := f.ts.Client().Do(mustRequest(t, f.ts.URL+"/npm/up/slow"))
	if err != nil {
		t.Fatalf("slow client: %v", err)
	}
	defer func() { _ = slow.Body.Close() }() // its body is never read

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := f.ts.Client().Do(mustRequest(t, f.ts.URL+"/npm/up/other").WithContext(ctx))
	if err != nil {
		t.Fatalf("a second reader waited on the slow one: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("second reader = %d, want 200", res.StatusCode)
	}
}
