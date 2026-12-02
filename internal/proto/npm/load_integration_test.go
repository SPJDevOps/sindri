//go:build integration

package npm

// Memory under concurrent packument reads through a proxy (SIN-74). It is a
// measurement, not a regression gate, so it is skipped unless SINDRI_LOAD=1:
//
//	SINDRI_LOAD=1 go test -tags integration -run TestLoad_PackumentReadsThroughAProxy -v -count=1 ./internal/proto/npm/
//
// It serves synthetic documents shaped like real packuments (thousands of
// versions with dependencies, scripts, maintainers and signatures) from an
// httptest upstream, then has N clients read N different packages at once, first
// cold (each read fetches, parses and caches) and then warm (each read loads the
// cached blob). The peak is HeapInuse above what the process held before the
// phase, sampled every few milliseconds.
//
// SINDRI_LOAD_CLIENTS overrides the client counts, for example "1,8,32".
// SINDRI_LOAD_BUDGET_MIB sets the packument memory budget (default: the
// server's); "off" makes it too large to ever wait, which is how the unbounded
// behaviour is measured.
//
// Blobs go to a directory, not to the in-memory store the other tests use: a
// store that holds every cached document on the heap would raise the garbage
// collector's target and bury what a read itself costs. The "kept" column is what
// the heap still held after the phase.

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
	"github.com/spj/sindri/internal/storage/fsstore"
)

// syntheticPackument returns the part of a document after its "name" field: with
// versions entries, shaped like npm's full document, and the dist-tags.
func syntheticPackument(versions int) []byte {
	var b strings.Builder
	b.WriteString(`"dist-tags":{"latest":"1.0.` + strconv.Itoa(versions-1) + `"},"versions":{`)
	for i := range versions {
		if i > 0 {
			b.WriteByte(',')
		}
		v := "1.0." + strconv.Itoa(i)
		fmt.Fprintf(&b, `%q:{"name":"pkg","version":%q,"description":"A synthetic package used to size packuments, release %d.",`+
			`"main":"./dist/index.js","types":"./dist/index.d.ts","license":"Apache-2.0",`+
			`"keywords":["synthetic","registry","load","measurement","packument"],`+
			`"repository":{"type":"git","url":"git+https://github.com/example/pkg.git"},`+
			`"bugs":{"url":"https://github.com/example/pkg/issues"},"homepage":"https://github.com/example/pkg#readme",`+
			`"scripts":{"build":"tsc -p .","test":"jest --runInBand","lint":"eslint . --ext .ts","prepublishOnly":"npm run build","clean":"rimraf dist"},`+
			`"dependencies":{"alpha":"^%d.1.0","beta":"~%d.2.3","gamma":">=1.%d.0 <3","delta":"^4.0.%d","epsilon":"1.%d.x"},`+
			`"devDependencies":{"typescript":"^5.%d.0","jest":"^29.%d.1","eslint":"^8.%d.0","rimraf":"^5.0.%d","@types/node":"^20.%d.0","prettier":"^3.%d.2"},`+
			`"engines":{"node":">=%d"},"gitHead":"%040x","_id":"pkg@%s","_nodeVersion":"20.%d.0","_npmVersion":"10.%d.1",`+
			`"dist":{"integrity":"sha512-%086d==","shasum":"%040x","tarball":"https://registry.npmjs.org/pkg/-/pkg-%s.tgz","fileCount":%d,"unpackedSize":%d,`+
			`"signatures":[{"keyid":"SHA256:jl3bwswu80PjjokCgh0o2w5c2U4LhQAE57gj9cz1kzA","sig":"MEUCIQ%080d=="}],"npm-signature":"-----BEGIN PGP SIGNATURE-----\r\nVersion: OpenPGP.js v4.10.10\r\nComment: https://openpgpjs.org\r\n\r\nwsFcBAEBCAAQBQJ%03d\r\n-----END PGP SIGNATURE-----\r\n"},`+
			`"maintainers":[{"name":"alice","email":"alice@example.com"},{"name":"bob","email":"bob@example.com"}],`+
			`"_npmUser":{"name":"alice","email":"alice@example.com"},"directories":{},"_hasShrinkwrap":false}`,
			v, v, i, i%9, i%7, i%11, i%13, i%5, i%17, i%19, i%23, i%29, i%31, i%37, 12+i%8, i*7919, v, i%20, i%10,
			i, i*104729, v, 10+i%400, 20000+i*13, i, i%1000)
	}
	b.WriteString(`},"time":{"created":"2020-01-01T00:00:00.000Z","modified":"2026-01-01T00:00:00.000Z"`)
	for i := range versions {
		fmt.Fprintf(&b, `,"1.0.%d":"2021-%02d-%02dT10:11:12.000Z"`, i, 1+i%12, 1+i%28)
	}
	b.WriteString(`},"maintainers":[{"name":"alice","email":"alice@example.com"}],"readmeFilename":"README.md","license":"Apache-2.0"}`)
	return []byte(b.String())
}

// heapSampler records the highest HeapInuse seen while it runs.
type heapSampler struct {
	stop chan struct{}
	done chan struct{}
	peak uint64
}

func startHeapSampler() *heapSampler {
	s := &heapSampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			s.peak = max(s.peak, ms.HeapInuse)
			select {
			case <-s.stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	return s
}

func (s *heapSampler) finish() uint64 {
	close(s.stop)
	<-s.done
	return s.peak
}

func TestLoad_PackumentReadsThroughAProxy(t *testing.T) {
	if os.Getenv("SINDRI_LOAD") != "1" {
		t.Skip("set SINDRI_LOAD=1 to run the packument memory measurement")
	}
	clients := []int{1, 8, 32, 64}
	if env := os.Getenv("SINDRI_LOAD_CLIENTS"); env != "" {
		clients = nil
		for _, f := range strings.Split(env, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil || n < 1 {
				t.Fatalf("SINDRI_LOAD_CLIENTS: bad count %q", f)
			}
			clients = append(clients, n)
		}
	}

	// Two shapes, after typescript (about 16 MiB) and next (about 32 MiB), mixed
	// across clients the way a lockfile install mixes large and small packages.
	shapes := [][]byte{syntheticPackument(9000), syntheticPackument(17000)}
	for i, s := range shapes {
		t.Logf("shape %d: %.1f MiB", i, float64(len(s))/(1<<20))
	}
	// Like a real registry, upstream gzips its answer and states no length, so the
	// proxy's transport decompresses it and sees an unknown Content-Length. A gzip
	// stream may be several members, so each shape is compressed once and the small
	// head that carries the name is compressed per request.
	compressed := make([][]byte, len(shapes))
	for i, rest := range shapes {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(rest)
		_ = zw.Close()
		compressed[i] = buf.Bytes()
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		head := `{"_id":"` + name + `","name":"` + name + `",`
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, head)
		_ = zw.Close()
		_, _ = w.Write(compressed[len(name)%len(compressed)]) // the name's length picks the shape
	}))
	t.Cleanup(upstream.Close)

	blobs, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("fsstore.New: %v", err)
	}
	f := newFixtureRemote(t, testPublicURL, slog.New(slog.NewTextHandler(io.Discard, nil)), loadRemoteOptions(), blobs)
	f.createRepo(registry.CreateRepositoryParams{Name: "up", Type: model.RepoTypeProxy, UpstreamURL: upstream.URL, TTLSeconds: 3600})

	var rows []string
	for _, n := range clients {
		// Names differ in length so both shapes are used; a fresh set per N keeps
		// the cold phase cold.
		names := make([]string, n)
		for i := range names {
			names[i] = "load" + strconv.Itoa(n) + "x" + strconv.Itoa(i) + strings.Repeat("z", i%2)
		}
		for _, phase := range []string{"cold", "warm"} {
			rows = append(rows, loadPhase(t, f, phase, n, names))
		}
	}
	t.Logf("\n%-5s %7s %9s %10s %10s %11s %10s\n%s", "phase", "clients", "doc MiB", "peak MiB", "kept MiB", "peak/total", "wall",
		strings.Join(rows, "\n"))
}

// loadPhase reads every name once, all at the same time, and reports one table row.
func loadPhase(t *testing.T, f *npmFixture, phase string, n int, names []string) string {
	t.Helper()
	debug.FreeOSMemory()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	sampler := startHeapSampler()
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	var total int64
	var mu sync.Mutex
	for _, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := f.ts.Client().Do(mustRequest(t, f.ts.URL+"/npm/up/"+name))
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = res.Body.Close() }()
			size, err := io.Copy(io.Discard, res.Body)
			if err != nil {
				errs <- fmt.Errorf("reading GET %s: %w", name, err)
				return
			}
			if res.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("GET %s = %d", name, res.StatusCode)
				return
			}
			mu.Lock()
			total += size
			mu.Unlock()
		}()
	}
	wg.Wait()
	wall := time.Since(start)
	peak := sampler.finish()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	delta := float64(int64(peak)-int64(before.HeapInuse)) / (1 << 20)
	avgDoc := float64(total) / float64(n) / (1 << 20)
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	kept := float64(int64(after.HeapInuse)-int64(before.HeapInuse)) / (1 << 20)
	return fmt.Sprintf("%-5s %7d %9.1f %10.0f %10.0f %11.1f %10s", phase, n, avgDoc, delta, kept, delta/(avgDoc*float64(n)), wall.Round(time.Millisecond))
}

func mustRequest(t *testing.T, url string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)
	return req
}

// loadRemoteOptions is the proxy client's configuration for the run.
func loadRemoteOptions() remote.Options {
	switch env := os.Getenv("SINDRI_LOAD_BUDGET_MIB"); env {
	case "":
		return remote.Options{}
	case "off":
		return remote.Options{NPMPackumentBudgetBytes: 1 << 50}
	default:
		mib, err := strconv.Atoi(env)
		if err != nil || mib < 1 {
			panic("SINDRI_LOAD_BUDGET_MIB: want a number of MiB or off")
		}
		return remote.Options{NPMPackumentBudgetBytes: int64(mib) << 20}
	}
}
