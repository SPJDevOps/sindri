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
	"sync"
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

// Large bodies are read one lane at a time, because a reader that waits for more
// budget while holding some can deadlock against others doing the same. With room
// for one large read, a second large fetch waits for the first to finish reading
// and does not buffer alongside it (SIN-74).
func TestFetchPackument_LargeBodiesAreReadThroughALimitedLane(t *testing.T) {
	release := make(chan struct{})
	reading := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		doc := `{"name":"` + name + `","dist-tags":{},"versions":{},"filler":"` + strings.Repeat("x", 3<<20) + `"}`
		half := len(doc) / 2
		_, _ = w.Write([]byte(doc[:half]))
		w.(http.Flusher).Flush()
		if name == "first" {
			reading <- struct{}{}
			<-release // the first read stalls mid-body
		}
		_, _ = w.Write([]byte(doc[half:]))
	}))
	t.Cleanup(upstream.Close)
	var unblock sync.Once
	releaseAll := func() { unblock.Do(func() { close(release) }) }
	t.Cleanup(releaseAll) // runs before upstream.Close, which waits for the stalled handler
	f := newFixture(t, testPublicURL)
	f.createRepo(registry.CreateRepositoryParams{Name: "up", Type: model.RepoTypeProxy, UpstreamURL: upstream.URL, TTLSeconds: 3600})
	// One lane: the budget holds one maximum-size body, so one place.
	client := remote.New(remote.Options{Registry: f.reg, MaxNPMPackumentBytes: 8 << 20, NPMPackumentBudgetBytes: 12 << 20})

	firstDone := make(chan error, 1)
	go func() {
		doc, err := client.FetchNPMPackument(t.Context(), "up", "first")
		doc.Release()
		firstDone <- err
	}()
	<-reading
	secondDone := make(chan error, 1)
	go func() {
		doc, err := client.FetchNPMPackument(t.Context(), "up", "second")
		doc.Release()
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("second large fetch finished (%v) while the first was still reading: no lane", err)
	case <-time.After(500 * time.Millisecond):
	}
	releaseAll()
	for _, done := range []chan error{firstDone, secondDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("fetch did not finish after the stalled read was released")
		}
	}
}

// A client that stops reading is cut off at the write deadline and does not keep
// the encoded buffer for as long as it likes (SIN-74).
func TestPackument_ClientThatNeverReadsIsCutOffAtTheWriteDeadline(t *testing.T) {
	oldFloor, oldRate := packumentWriteFloor, packumentWriteRate
	packumentWriteFloor, packumentWriteRate = 300*time.Millisecond, 1<<40
	t.Cleanup(func() { packumentWriteFloor, packumentWriteRate = oldFloor, oldRate })

	const docBytes = 24 << 20 // beyond what the sockets can buffer
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		_, _ = w.Write([]byte(`{"name":"` + name + `","dist-tags":{},"versions":{},"filler":"` + strings.Repeat("x", docBytes) + `"}`))
	}))
	t.Cleanup(upstream.Close)
	f := newFixture(t, testPublicURL)
	f.createRepo(registry.CreateRepositoryParams{Name: "up", Type: model.RepoTypeProxy, UpstreamURL: upstream.URL, TTLSeconds: 3600})

	res, err := f.ts.Client().Do(mustRequest(t, f.ts.URL+"/npm/up/stuck"))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	time.Sleep(2 * time.Second) // reads nothing, well past the deadline

	n, err := io.Copy(io.Discard, res.Body)
	if err == nil {
		t.Fatalf("read the whole %d bytes of a response that should have been cut off", n)
	}
}
