package huggingface

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/proto/huggingface/xet"
	"github.com/spj/sindri/internal/registry"
)

// chunkOf is n deterministic bytes that differ by seed.
func chunkOf(n int, seed byte) []byte {
	b := make([]byte, n)
	x := uint32(seed) + 1
	for i := range b {
		x = x*1664525 + 1013904223
		b[i] = byte(x >> 24)
	}
	return b
}

func TestShardWriter_RoundTripsThroughParseShard(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1), chunkOf(200, 2), chunkOf(300, 3))
	b := newTestXorb(t, chunkOf(50, 4), chunkOf(60, 5))
	f1, _ := newTestFile(span{a, 0, 3}, span{b, 0, 1})
	f2, _ := newTestFile(span{b, 1, 2}, span{b, 1, 2})
	got, err := xet.ParseShard(bytes.NewReader(writeShard([]xet.FileInfo{f1, f2}, []xet.CASInfo{casInfoOf(a), casInfoOf(b)})))
	if err != nil {
		t.Fatalf("ParseShard: %v", err)
	}
	if len(got.Files) != 2 || len(got.Xorbs) != 2 {
		t.Fatalf("parsed %d files and %d xorbs, want 2 and 2", len(got.Files), len(got.Xorbs))
	}
	for i, want := range []xet.FileInfo{f1, f2} {
		g := got.Files[i]
		if g.Hash != want.Hash || len(g.Terms) != len(want.Terms) || *g.SHA256 != *want.SHA256 {
			t.Errorf("file %d = %+v, want %+v", i, g, want)
		}
		for j := range want.Terms {
			if g.Terms[j] != want.Terms[j] || g.Verification[j] != want.Verification[j] {
				t.Errorf("file %d term %d differs", i, j)
			}
		}
	}
	if got.Xorbs[0].Hash != a.hash() || len(got.Xorbs[0].Chunks) != 3 || got.Xorbs[0].NumBytesInXorb != 600 {
		t.Errorf("xorb 0 = %+v", got.Xorbs[0])
	}
}

// stagedFor is what the registry would give back for xorbs: the plan's view,
// with each xorb's blob named by its own hash.
func stagedFor(xs ...testXorb) shardXorbs {
	out := shardXorbs{staged: map[xet.Hash]xet.StagedXorb{}, blobs: map[xet.Hash]model.Digest{}}
	for _, x := range xs {
		out.staged[x.hash()] = xet.StagedXorb{Hash: x.hash(), Size: x.parsed.Size, Chunks: x.parsed.Chunks}
	}
	return out
}

func TestVerifyShard_PlansEveryFileAndReportsProgress(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1), chunkOf(200, 2))
	f1, _ := newTestFile(span{a, 0, 2})
	f2, _ := newTestFile(span{a, 1, 2}, span{a, 1, 2}, span{a, 0, 1})
	shard := xet.Shard{Files: []xet.FileInfo{f1, f2}, Xorbs: []xet.CASInfo{casInfoOf(a)}}
	var seen [][2]int
	plans, err := verifyShard(t.Context(), shard, stagedFor(a), xet.MaxShardChunks, func(done, total int) { seen = append(seen, [2]int{done, total}) })
	if err != nil {
		t.Fatalf("verifyShard: %v", err)
	}
	if len(plans) != 2 || plans[0].Size != 300 || plans[1].Size != 500 {
		t.Errorf("plans = %+v", plans)
	}
	if len(seen) != 2 || seen[0] != [2]int{1, 2} || seen[1] != [2]int{2, 2} {
		t.Errorf("progress = %v", seen)
	}
}

func TestVerifyShard_IgnoresCASInfoForAnUnstagedXorbButChecksAStagedOne(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1))
	other := newTestXorb(t, chunkOf(70, 9))
	f, _ := newTestFile(span{a, 0, 1})
	bad := casInfoOf(a)
	bad.NumBytesInXorb++
	tests := []struct {
		name    string
		xorbs   []xet.CASInfo
		wantErr bool
	}{
		{"UnstagedXorbIsIgnored", []xet.CASInfo{casInfoOf(other)}, false},
		{"UnstagedXorbWithGarbageIsIgnored", []xet.CASInfo{{Hash: other.hash(), NumBytesInXorb: 5}}, false},
		{"StagedXorbContradictingItsIndexIsRefused", []xet.CASInfo{bad}, true},
		{"NoCASInfoAtAll", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifyShard(t.Context(), xet.Shard{Files: []xet.FileInfo{f}, Xorbs: tc.xorbs}, stagedFor(a), xet.MaxShardChunks, nil)
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, xet.ErrBadReconstruction)) {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyShard_RefusesWhatDoesNotVerify(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1), chunkOf(200, 2))
	good, _ := newTestFile(span{a, 0, 2})
	tests := []struct {
		name   string
		mutate func(f *xet.FileInfo)
	}{
		{"TamperedVerificationHash", func(f *xet.FileInfo) { f.Verification[0][0] ^= 1 }},
		{"TamperedFileHash", func(f *xet.FileInfo) { f.Hash[0] ^= 1 }},
		{"NoVerificationEntries", func(f *xet.FileInfo) { f.Verification = nil }},
		{"TermPastTheEndOfTheXorb", func(f *xet.FileInfo) { f.Terms[0].ChunkEnd = 3 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := good
			f.Terms = append([]xet.Term(nil), good.Terms...)
			f.Verification = append([]xet.Hash(nil), good.Verification...)
			tc.mutate(&f)
			_, err := verifyShard(t.Context(), xet.Shard{Files: []xet.FileInfo{f}}, stagedFor(a), xet.MaxShardChunks, nil)
			if !errors.Is(err, xet.ErrBadReconstruction) {
				t.Fatalf("err = %v, want ErrBadReconstruction", err)
			}
		})
	}
}

// openerFor serves ranges of the xorbs' raw bytes and records how the reader
// uses them: how many are open at once, and every range.
type openerFor struct {
	mu      sync.Mutex
	blobs   map[model.Digest][]byte
	open    int
	maxOpen int
	ranges  [][2]int64
}

func (o *openerFor) openRange(_ context.Context, d model.Digest, off, n int64) (io.ReadCloser, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.open++
	o.maxOpen = max(o.maxOpen, o.open)
	o.ranges = append(o.ranges, [2]int64{off, n})
	raw := o.blobs[d]
	return &closeCounter{Reader: bytes.NewReader(raw[off : off+n]), o: o}, nil
}

type closeCounter struct {
	io.Reader
	o *openerFor
}

func (c *closeCounter) Close() error {
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	c.o.open--
	return nil
}

func TestRebuildReader_YieldsTheFileWithOneBoundedRangePerTerm(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1), chunkOf(200, 2), chunkOf(300, 3))
	f, content := newTestFile(span{a, 0, 3}, span{a, 1, 2}, span{a, 1, 2})
	xs := stagedFor(a)
	digest := model.NewDigest(model.AlgorithmSHA256, make([]byte, 32))
	xs.blobs[a.hash()] = digest
	plan, err := xet.PlanFile(f, xs.staged, maxObjectBytes)
	if err != nil {
		t.Fatal(err)
	}
	o := &openerFor{blobs: map[model.Digest][]byte{digest: a.raw}}
	rd := newRebuildReader(t.Context(), plan, xs.blobs, o.openRange)
	defer rd.stop()
	// Small reads force the reader to hold a chunk across calls.
	var got bytes.Buffer
	if _, err := io.CopyBuffer(&got, struct{ io.Reader }{rd}, make([]byte, 37)); err != nil {
		t.Fatalf("reading: %v", err)
	}
	if !bytes.Equal(got.Bytes(), content) {
		t.Errorf("rebuilt %d bytes, want %d, and they differ", got.Len(), len(content))
	}
	if o.maxOpen != 1 {
		t.Errorf("up to %d ranges were open at once, want 1", o.maxOpen)
	}
	if o.open != 0 {
		t.Errorf("%d ranges left open", o.open)
	}
	// One range per term, not per chunk: chunks 0-2 are 108+208+308 bytes, then
	// chunk 1 alone twice.
	if len(o.ranges) != 3 || o.ranges[0] != [2]int64{0, 624} || o.ranges[1] != [2]int64{108, 208} || o.ranges[2] != [2]int64{108, 208} {
		t.Errorf("ranges = %v", o.ranges)
	}
}

func TestRebuildReader_RefusesChunkBytesThatAreNotTheIndexed(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1))
	f, _ := newTestFile(span{a, 0, 1})
	xs := stagedFor(a)
	digest := model.NewDigest(model.AlgorithmSHA256, make([]byte, 32))
	xs.blobs[a.hash()] = digest
	plan, err := xet.PlanFile(f, xs.staged, maxObjectBytes)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Clone(a.raw)
	corrupt[20] ^= 1
	o := &openerFor{blobs: map[model.Digest][]byte{digest: corrupt}}
	rd := newRebuildReader(t.Context(), plan, xs.blobs, o.openRange)
	defer rd.stop()
	if _, err := io.ReadAll(rd); !errors.Is(err, xet.ErrBadReconstruction) {
		t.Fatalf("err = %v, want ErrBadReconstruction", err)
	}
	if o.open != 0 {
		t.Errorf("%d ranges left open after a failure", o.open)
	}
}

// syncRecorder is a ResponseWriter whose body can be read while it is written.
type syncRecorder struct {
	mu     sync.Mutex
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *syncRecorder) Header() http.Header { return r.header }
func (r *syncRecorder) WriteHeader(s int)   { r.status = s }
func (r *syncRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.Write(p)
}
func (r *syncRecorder) Flush() {}
func (r *syncRecorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String()
}

func TestEventStream_RepeatsTheLastEventWhileRunningAndStopsAfter(t *testing.T) {
	rec := &syncRecorder{header: http.Header{}}
	s := newEventStream(rec)
	s.start()
	s.send(map[string]string{"type": "committing", "stage": "uploading"})
	s.whileRunning(5*time.Millisecond, func() { time.Sleep(80 * time.Millisecond) })
	after := rec.text()
	lines := strings.Split(strings.TrimSpace(after), "\n")
	if len(lines) < 3 {
		t.Fatalf("got %d lines in 80ms at a 5ms heartbeat: %q", len(lines), after)
	}
	for _, l := range lines {
		if l != `{"stage":"uploading","type":"committing"}` {
			t.Errorf("line %q is not the repeated event", l)
		}
	}
	if rec.header.Get("Content-Type") != "application/x-ndjson" || rec.header.Get("Cache-Control") != "no-cache" || rec.status != http.StatusOK {
		t.Errorf("headers = %v status %d", rec.header, rec.status)
	}
	time.Sleep(30 * time.Millisecond)
	if rec.text() != after {
		t.Errorf("the heartbeat kept writing after whileRunning returned")
	}
}

func TestEventStream_WorksOnARealResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	s := newEventStream(rec)
	s.start()
	s.send(map[string]string{"type": "result"})
	if rec.Body.String() != "{\"type\":\"result\"}\n" || !rec.Flushed {
		t.Errorf("body %q flushed %v", rec.Body.String(), rec.Flushed)
	}
}

func TestAcquire_AnswersBusyWhenTheRequestEndsWhileWaiting(t *testing.T) {
	h := &handler{}
	sem := make(chan struct{}, 1)
	sem <- struct{}{} // full
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
	if release, ok := h.acquire(rec, r, sem); ok || release != nil {
		t.Fatal("acquired a full semaphore")
	}
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Errorf("= %d, Retry-After %q, want 503 and 1", rec.Code, rec.Header().Get("Retry-After"))
	}
	<-sem
	release, ok := h.acquire(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil), sem)
	if !ok {
		t.Fatal("did not acquire a free semaphore")
	}
	if len(sem) != 1 {
		t.Errorf("slot not held: %d", len(sem))
	}
	release()
	if len(sem) != 0 {
		t.Errorf("slot not given back: %d", len(sem))
	}
}

type fakeBody struct {
	now  *time.Time
	step time.Duration // time that passes per Read
	n    int           // bytes per Read
	err  error
}

func (b *fakeBody) Read(p []byte) (int, error) {
	*b.now = b.now.Add(b.step)
	if b.err != nil {
		return 0, b.err
	}
	return min(b.n, len(p)), nil
}

func TestStallReader_RefusesASlowBodyAndAStalledOne(t *testing.T) {
	tests := []struct {
		name    string
		step    time.Duration
		n       int
		err     error
		reads   int
		wantErr bool
	}{
		{"FastBodyIsAccepted", time.Second, 1 << 20, nil, 60, false},
		{"CrawlingBodyIsRefusedAfterTheGrace", time.Second, 1 << 10, nil, 60, true},
		{"CrawlingBodyWithinTheGraceIsAccepted", time.Second, 1 << 10, nil, 20, false},
		{"DeadlineErrorIsAStall", time.Second, 0, os.ErrDeadlineExceeded, 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			var deadlines []time.Time
			body := &fakeBody{now: &now, step: tc.step, n: tc.n, err: tc.err}
			r := newStallReader(body, func(d time.Time) error { deadlines = append(deadlines, d); return nil }, 30*time.Second, 64<<10)
			r.now = func() time.Time { return now }
			var err error
			for range tc.reads {
				if _, err = r.Read(make([]byte, 1<<20)); err != nil {
					break
				}
			}
			if got := errors.Is(err, errBodyStalled); got != tc.wantErr {
				t.Fatalf("err = %v, stalled %v, want %v", err, got, tc.wantErr)
			}
			if len(deadlines) == 0 || deadlines[0].Sub(time.Unix(1000, 0)) != 30*time.Second {
				t.Errorf("first deadline = %v, want 30s ahead", deadlines)
			}
			if last := deadlines[len(deadlines)-1]; tc.wantErr && last.After(now) {
				t.Errorf("the deadline %v is still ahead after a failure", last)
			}
		})
	}
}

func TestActorSlots_CapPerKeyAndLeaveNothingBehind(t *testing.T) {
	var a actorSlots
	k1, k2 := actorKey{"r", "alice", false}, actorKey{"r", "alice", true}
	var releases []func()
	for range 2 {
		rel, ok := a.take(t.Context(), k1, 2, 0)
		if !ok {
			t.Fatal("refused under the cap")
		}
		releases = append(releases, rel)
	}
	if _, ok := a.take(t.Context(), k1, 2, 0); ok {
		t.Error("took a slot over the cap")
	}
	if rel, ok := a.take(t.Context(), k2, 1, 0); !ok {
		t.Error("another kind shares the cap")
	} else {
		releases = append(releases, rel)
	}
	for _, rel := range releases {
		rel()
	}
	if len(a.n) != 0 {
		t.Errorf("entries remain: %v", a.n)
	}
}

func TestActorSlots_AWaiterTakesTheSlotWhenItIsReleasedAndGivesUpAtTheBound(t *testing.T) {
	var a actorSlots
	k := actorKey{"r", "alice", true}
	first, ok := a.take(t.Context(), k, 1, 0)
	if !ok {
		t.Fatal("first take refused")
	}
	got := make(chan bool, 1)
	go func() {
		rel, ok := a.take(t.Context(), k, 1, time.Minute)
		if ok {
			rel()
		}
		got <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-got:
		t.Fatal("the waiter did not wait")
	default:
	}
	first()
	if ok := <-got; !ok {
		t.Error("the waiter was refused after the slot came free")
	}

	held, _ := a.take(t.Context(), k, 1, 0)
	if _, ok := a.take(t.Context(), k, 1, 20*time.Millisecond); ok {
		t.Error("a waiter took a slot that never came free")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, ok := a.take(ctx, k, 1, time.Minute); ok {
		t.Error("a waiter with an ended context took a slot")
	}
	held()
	if len(a.n) != 0 {
		t.Errorf("entries remain: %v", a.n)
	}
}

func TestVerifyShard_StopsWhenTheContextEnds(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1))
	f, _ := newTestFile(span{a, 0, 1})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := verifyShard(ctx, xet.Shard{Files: []xet.FileInfo{f, f}}, stagedFor(a), xet.MaxShardChunks, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestVerifyShard_RefusesAShardOverTheChunkBudget(t *testing.T) {
	a := newTestXorb(t, chunkOf(100, 1), chunkOf(200, 2), chunkOf(300, 3))
	f, _ := newTestFile(span{a, 0, 3}, span{a, 0, 3}, span{a, 0, 3}) // 9 steps a file
	shard := xet.Shard{Files: []xet.FileInfo{f, f}}
	tests := []struct {
		name    string
		budget  int64
		wantErr bool
	}{
		{"BudgetCoversBothFiles", 18, false},
		{"OneStepShort", 17, true},
		{"FirstFileAloneIsOver", 8, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifyShard(t.Context(), shard, stagedFor(a), tc.budget, nil)
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, xet.ErrLimit)) {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestDeadlineSetter_LogsOnceAtDebugWhenTheWriterCannotSetADeadline(t *testing.T) {
	var logs bytes.Buffer
	h := &handler{log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	set := h.deadlineSetter(httptest.NewRecorder())
	for range 3 {
		if err := set(time.Now()); !errors.Is(err, http.ErrNotSupported) {
			t.Fatalf("err = %v, want http.ErrNotSupported", err)
		}
	}
	if n := strings.Count(logs.String(), "level=DEBUG"); n != 1 {
		t.Errorf("%d debug lines, want 1: %q", n, logs.String())
	}
}

func TestShardAnswer_OnlyTheClientsOwnEndedRequestIsAQuiet503(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	storageTimeout := fmt.Errorf("%w: reading a xorb: %w", registry.ErrStagingStorage, context.DeadlineExceeded)
	tests := []struct {
		name          string
		ctx           context.Context
		err           error
		wantStatus    int
		wantRetryable bool
		wantLogged    bool
	}{
		{"ClientGoneDuringVerify", ended, fmt.Errorf("verifying: %w", context.Canceled), http.StatusServiceUnavailable, false, false},
		{"StorageDeadlineWhileClientWaits", context.Background(), storageTimeout, http.StatusInternalServerError, true, true},
		{"LeaseTimeoutWhileClientWaits", context.Background(), fmt.Errorf("leasing: %w", context.DeadlineExceeded), http.StatusInternalServerError, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := &handler{log: slog.New(slog.NewTextHandler(&logs, nil)), requestID: func(context.Context) string { return "" }}
			r := httptest.NewRequestWithContext(tc.ctx, http.MethodPost, "/huggingface/models/cas/v2/shards", nil)
			e, retryable := h.shardAnswer(r, tc.err)
			if e.status != tc.wantStatus || retryable != tc.wantRetryable {
				t.Errorf("status %d retryable %v, want %d %v", e.status, retryable, tc.wantStatus, tc.wantRetryable)
			}
			if logged := logs.Len() > 0; logged != tc.wantLogged {
				t.Errorf("logged = %v, want %v: %q", logged, tc.wantLogged, logs.String())
			}
		})
	}
}
