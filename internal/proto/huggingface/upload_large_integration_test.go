//go:build integration

package huggingface

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spj/sindri/internal/storage/s3store"
	"github.com/spj/sindri/internal/testsupport"
)

// synthetic is size bytes of data that is cheap to make and never repeats a
// block: a random megabyte with a counter written over its start.
type synthetic struct {
	size, off int64
	block     []byte
}

func newSynthetic(size int64) *synthetic {
	return &synthetic{size: size, block: randomBytes(1<<20, 31)}
}

func (s *synthetic) Read(p []byte) (int, error) {
	if s.off >= s.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), s.size-s.off, int64(len(s.block))-s.off%int64(len(s.block))))
	pos := s.off % int64(len(s.block))
	copy(p[:n], s.block[pos:pos+int64(n)])
	// The first eight bytes of each megabyte carry the megabyte's number.
	for i := 0; i < n && pos+int64(i) < 8; i++ {
		var ctr [8]byte
		binary.BigEndian.PutUint64(ctr[:], uint64(s.off/int64(len(s.block))))
		p[i] = ctr[pos+int64(i)]
	}
	s.off += int64(n)
	return n, nil
}

// peakRSS is the process's peak resident set in bytes. Maxrss is bytes on macOS
// and kilobytes on Linux.
func peakRSS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss
	}
	return ru.Maxrss * 1024
}

// TestHFUpload_ALargeFileStreamsThroughOneLFSPutIntoMinIOInBoundedMemory pushes a
// synthetic file of SINDRI_HF_LARGE_GIB gibibytes (5 is the figure SIN-131 asks
// for) through the single LFS PUT into MinIO, and reports the peak heap and
// resident set while it does. It is skipped unless the variable is set: it moves
// ten gibibytes through Docker. The server and this client share the process, and
// the client streams, so the numbers are the server's plus a constant.
func TestHFUpload_ALargeFileStreamsThroughOneLFSPutIntoMinIOInBoundedMemory(t *testing.T) {
	gib, _ := strconv.Atoi(os.Getenv("SINDRI_HF_LARGE_GIB"))
	if gib <= 0 {
		t.Skip("set SINDRI_HF_LARGE_GIB=5 to stream a file that large through MinIO")
	}
	size := int64(gib) << 30

	minio := testsupport.StartMinIO(t)
	blobs, err := s3store.New(t.Context(), minio.Config("hf-large"))
	if err != nil {
		t.Fatalf("s3store.New: %v", err)
	}
	f := newFixture(t, fixtureOptions{blobs: blobs})
	f.createID(writerToken, hostedRepo, "acme/big")

	start := time.Now()
	h := sha256.New()
	if _, err := io.Copy(h, newSynthetic(size)); err != nil {
		t.Fatal(err)
	}
	oid := hex.EncodeToString(h.Sum(nil))
	t.Logf("hashed %d GiB in %v", gib, time.Since(start).Round(time.Millisecond))

	br := f.postJSON(writerToken, "/huggingface/"+hostedRepo+"/acme/big.git/info/lfs/objects/batch", map[string]any{
		"operation": "upload", "transfers": []string{"basic"}, "hash_algo": "sha256",
		"objects": []map[string]any{{"oid": oid, "size": size}},
	})
	f.wantStatus(br, http.StatusOK)
	var ans batchAnswer
	br.json(t, &ans)
	up := ans.Objects[0].Actions["upload"]
	if up.Href == "" || up.Header["chunk_size"] != "" {
		t.Fatalf("batch = %s, want one single-PUT action", br.body)
	}

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	rssBefore := peakRSS()
	var peakHeap, peakSys uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peakHeap = max(peakHeap, m.HeapInuse)
			peakSys = max(peakSys, m.Sys)
		}
	})

	start = time.Now()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, up.Href, newSynthetic(size))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = size
	res, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	_ = res.Body.Close()
	putTime := time.Since(start)
	close(stop)
	wg.Wait()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("PUT = %d, want 200", res.StatusCode)
	}
	rssAfter := peakRSS()
	t.Logf("PUT of %d GiB in %v (%.0f MiB/s): peak heap in use %d MiB (base %d MiB), peak Sys %d MiB, peak RSS %d MiB (before %d MiB)",
		gib, putTime.Round(time.Millisecond), float64(size)/(1<<20)/putTime.Seconds(),
		peakHeap>>20, base.HeapInuse>>20, peakSys>>20, rssAfter>>20, rssBefore>>20)

	// Bounded: a part buffer, the copy buffers and the HTTP machinery, never the file.
	const budget = 512 << 20
	if peakHeap > budget {
		t.Errorf("peak heap in use %d MiB exceeds the %d MiB budget for a %d GiB file", peakHeap>>20, budget>>20, gib)
	}
	if grew := rssAfter - rssBefore; grew > budget {
		t.Errorf("peak RSS grew %d MiB, over the %d MiB budget", grew>>20, budget>>20)
	}

	verify, _ := json.Marshal(map[string]any{"oid": oid, "size": size})
	f.wantStatus(f.raw(http.MethodPost, ans.Objects[0].Actions["verify"].Href, writerToken, verify), http.StatusOK)

	f.wantCommit(f.do(writerToken, http.MethodPost, "/huggingface/"+hostedRepo+"/api/models/acme/big/commit/main",
		[]byte(fmt.Sprintf(`{"key":"header","value":{"summary":"big"}}`+"\n"+`{"key":"lfsFile","value":{"path":"big.bin","algo":"sha256","oid":%q,"size":%d}}`+"\n", oid, size)),
		"Content-Type", "application/x-ndjson"))

	// Read it back as a client would, streaming, and compare the hash.
	start = time.Now()
	get, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+"/huggingface/"+hostedRepo+"/acme/big/resolve/main/big.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Authorization", "Bearer "+adminToken)
	gres, err := f.ts.Client().Do(get)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = gres.Body.Close() }()
	hh := sha256.New()
	n, err := io.Copy(hh, gres.Body)
	if err != nil || n != size || hex.EncodeToString(hh.Sum(nil)) != oid {
		t.Fatalf("download: %d bytes, %v, sha256 %x, want %d bytes and %s", n, err, hh.Sum(nil), size, oid)
	}
	t.Logf("downloaded %d GiB in %v, hash equal", gib, time.Since(start).Round(time.Millisecond))
}
