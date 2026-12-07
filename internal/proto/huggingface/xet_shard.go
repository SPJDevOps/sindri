package huggingface

// The Xet shard routes, cas/v1/shards and cas/v2/shards. A shard lists files as
// terms over xorbs this actor already staged. Sindri parses it, leases the
// xorbs it names, recomputes every verification hash and file hash, rebuilds
// each file through the CAS to check its sha256, and records the result as a
// staged blob linked to its xorbs. It places nothing: an authorized commit
// naming the file by that sha256 places it, and consuming the staged blob
// releases the xorbs (ADR 37). No hash the client sends is trusted.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/proto/huggingface/xet"
	"github.com/spj/sindri/internal/registry"
)

const (
	// maxConcurrentXorbs and maxConcurrentShards bound the Xet uploads in flight.
	// A shard holds its parsed form and decoded indexes, and a rebuild streams a
	// whole file, so shards get the smaller bound.
	maxConcurrentXorbs  = 16
	maxConcurrentShards = 4
	// xorbLease is how long a shard holds its xorbs: as long as a rebuild may run.
	xorbLease = completionTimeout
	// shardHeartbeat is how often a v2 stream repeats its last event while a
	// rebuild runs, so the client's read timeout never fires.
	shardHeartbeat = 10 * time.Second
	// leaseTimeout bounds leasing and releasing, which run detached from the
	// request so a client that gave up cannot leave a lease behind.
	leaseTimeout = 30 * time.Second
)

// acquire takes a slot of sem, waiting under the request context. A request
// whose context ends while it waits is told to retry. The returned func gives
// the slot back.
func (h *handler) acquire(w http.ResponseWriter, r *http.Request, sem chan struct{}) (release func(), ok bool) {
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	case <-r.Context().Done():
		w.Header().Set("Retry-After", "1")
		writeAPIError(w, hubError{http.StatusServiceUnavailable, "", "the server is busy: retry"})
		return nil, false
	}
}

// shardXorbs are the staged xorbs a shard may use: what this actor staged in
// this repository, unexpired, and now leased to this request.
type shardXorbs struct {
	staged map[xet.Hash]xet.StagedXorb
	blobs  map[xet.Hash]model.Digest
}

func (h *handler) handleCASShard(w http.ResponseWriter, r *http.Request, rt route, g grant) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	if r.ContentLength <= 0 || r.ContentLength > xet.MaxShardSize {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "a shard needs a Content-Length between 1 and the shard size limit"})
		return
	}
	release, ok := h.acquire(w, r, h.shardSem)
	if !ok {
		return
	}
	defer release()

	shard, err := xet.ParseShard(r.Body)
	if err != nil {
		if !errors.Is(err, xet.ErrLimit) && !errors.Is(err, xet.ErrMalformedShard) {
			// The body ended or failed before the declared length: the client's fault.
			err = fmt.Errorf("%w: %w", xet.ErrMalformedShard, err)
		}
		h.writeShardFault(w, r, err)
		return
	}

	// Lease every xorb the shard names, detached so that a request that ends
	// mid-call cannot leave a lease nobody releases.
	leaseCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), leaseTimeout)
	leaseID, leased, err := h.reg.LeaseHFXorbs(leaseCtx, rt.repo, g.actor, shardXorbNames(shard), h.now().Add(xorbLease))
	cancel()
	if err != nil {
		h.writeShardFault(w, r, err)
		return
	}
	released := false
	releaseLease := func() {
		if released || leaseID == uuid.Nil {
			return
		}
		released = true
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), leaseTimeout)
		defer cancel()
		if err := h.reg.ReleaseHFXorbs(ctx, rt.repo, g.actor, leaseID); err != nil {
			h.log.ErrorContext(ctx, "hugging face shard lease release", slog.String("request_id", h.requestID(r.Context())),
				slog.String("error", err.Error()))
		}
	}
	defer releaseLease()

	xorbs, err := stagedXorbs(leased)
	if err != nil {
		h.writeShardFault(w, r, err)
		return
	}
	for _, f := range shard.Files {
		for _, t := range f.Terms {
			if _, ok := xorbs.staged[t.XorbHash]; !ok {
				writeAPIError(w, hubError{http.StatusBadRequest, "", "a referenced xorb was not uploaded"})
				return
			}
		}
	}

	if rt.version == 2 {
		h.streamShard(w, r, rt, g, shard, xorbs, releaseLease)
		return
	}
	plans, err := verifyShard(shard, xorbs, nil)
	if err == nil {
		err = h.rebuildShard(r.Context(), rt.repo, g.actor, shard, plans, xorbs)
	}
	releaseLease()
	if err != nil {
		h.writeShardFault(w, r, err)
		return
	}
	// shard_hash is left out, which the spec allows.
	writeJSON(w, http.StatusOK, map[string]int{"result": 1})
}

// streamShard answers v2: the stream starts here, after the body is read, the
// shard parsed and its xorbs leased, so those errors kept their status codes.
// From now on the terminal event carries success or failure.
func (h *handler) streamShard(w http.ResponseWriter, r *http.Request, rt route, g grant, shard xet.Shard, xorbs shardXorbs, releaseLease func()) {
	s := newEventStream(w)
	s.start()
	plans, err := verifyShard(shard, xorbs, func(done, total int) {
		s.send(map[string]any{"type": "validating", "verified": done, "total": total})
	})
	if err == nil {
		s.send(map[string]string{"type": "committing", "stage": "uploading"})
		s.whileRunning(h.heartbeat, func() {
			err = h.rebuildShard(r.Context(), rt.repo, g.actor, shard, plans, xorbs)
		})
	}
	// The lease ends before the terminal event, so a commit the client sends on
	// seeing it finds the xorbs free to consume.
	releaseLease()
	if err != nil {
		e, retryable := h.shardAnswer(r, err)
		s.send(map[string]any{"type": "error", "message": e.message, "retryable": retryable})
		return
	}
	s.send(map[string]string{"type": "result"})
}

// shardXorbNames lists every xorb a shard names, in terms and CAS info, once.
func shardXorbNames(s xet.Shard) []string {
	seen := map[xet.Hash]bool{}
	var names []string
	add := func(h xet.Hash) {
		if !seen[h] {
			seen[h] = true
			names = append(names, h.String())
		}
	}
	for _, f := range s.Files {
		for _, t := range f.Terms {
			add(t.XorbHash)
		}
	}
	for _, c := range s.Xorbs {
		add(c.Hash)
	}
	return names
}

// stagedXorbs decodes the leased rows. Sindri wrote these indexes, so one that
// does not decode is an internal fault, not a bad request.
func stagedXorbs(leased map[string]registry.HFStagedXorb) (shardXorbs, error) {
	out := shardXorbs{
		staged: make(map[xet.Hash]xet.StagedXorb, len(leased)),
		blobs:  make(map[xet.Hash]model.Digest, len(leased)),
	}
	for name, row := range leased {
		hash, err := xet.ParseHash(name)
		if err != nil {
			return shardXorbs{}, fmt.Errorf("staged xorb name %q: %w", name, err)
		}
		chunks, err := xet.DecodeIndex(row.Index)
		if err != nil {
			return shardXorbs{}, fmt.Errorf("reading the index of staged xorb %s: %w", name, err)
		}
		out.staged[hash] = xet.StagedXorb{Hash: hash, Size: row.Size, Chunks: chunks}
		out.blobs[hash] = row.BlobDigest
	}
	return out, nil
}

// verifyShard checks every CAS-info entry for a staged xorb and plans every
// file, which recomputes its verification and file hashes. It writes nothing.
// progress, when set, hears of each planned file. A CAS-info entry for a xorb
// that is not staged is ignored: it lists a new xorb, and only a staged one can
// be a term.
func verifyShard(shard xet.Shard, xorbs shardXorbs, progress func(done, total int)) ([]xet.FilePlan, error) {
	for _, c := range shard.Xorbs {
		if sx, ok := xorbs.staged[c.Hash]; ok {
			if err := xet.CheckCASInfo(c, sx); err != nil {
				return nil, err
			}
		}
	}
	plans := make([]xet.FilePlan, 0, len(shard.Files))
	var steps int64
	for i, f := range shard.Files {
		if steps > xet.MaxShardChunks {
			break
		}
		p, err := xet.PlanFile(f, xorbs.staged, maxObjectBytes)
		if err != nil {
			return nil, err
		}
		steps += p.Chunks
		plans = append(plans, p)
		if progress != nil && steps <= xet.MaxShardChunks {
			progress(i+1, len(shard.Files))
		}
	}
	if steps > xet.MaxShardChunks {
		return nil, fmt.Errorf("%w: the shard follows more than %d chunks", xet.ErrLimit, int64(xet.MaxShardChunks))
	}
	return plans, nil
}

// rebuildShard stages every file of the shard. It runs on a context detached
// from the request, bounded by completionTimeout like an LFS completion, so a
// client that gave up leaves the work done for its retry to find.
func (h *handler) rebuildShard(ctx context.Context, repo, actor string, shard xet.Shard, plans []xet.FilePlan, xorbs shardXorbs) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), completionTimeout)
	defer cancel()
	for i, f := range shard.Files {
		if err := h.rebuildFile(ctx, repo, actor, f, plans[i], xorbs); err != nil {
			return err
		}
	}
	return nil
}

func (h *handler) rebuildFile(ctx context.Context, repo, actor string, f xet.FileInfo, plan xet.FilePlan, xorbs shardXorbs) error {
	names := planXorbNames(plan)
	var want model.Digest
	if f.SHA256 != nil {
		want = model.NewDigest(model.AlgorithmSHA256, f.SHA256[:])
		// A retry: the file is already staged, so only the links are missing.
		size, staged, err := h.reg.HFBlobStaged(ctx, repo, actor, want)
		if err != nil {
			return err
		}
		if staged && size == plan.Size {
			err := h.reg.LinkHFBlobXorbs(ctx, repo, actor, want, names)
			if err == nil || !errors.Is(err, registry.ErrHFNotStaged) {
				return err
			}
		}
	}
	rd := newRebuildReader(ctx, plan, xorbs.blobs, h.reg.OpenHFBlobRange)
	defer rd.stop()
	_, err := h.reg.StageHFRebuilt(ctx, registry.StageHFRebuiltParams{
		Repo: repo, Actor: actor, Size: plan.Size, Want: want, Body: rd, XorbHashes: names,
		Expires: h.now().Add(registry.HFStagedBlobTTL),
	})
	return err
}

// planXorbNames lists the xorbs a plan reads, once each.
func planXorbNames(p xet.FilePlan) []string {
	seen := map[xet.Hash]bool{}
	var names []string
	for _, t := range p.Terms {
		if !seen[t.Xorb] {
			seen[t.Xorb] = true
			names = append(names, t.Xorb.String())
		}
	}
	return names
}

// openRange opens n bytes of a blob from off.
type openRange func(ctx context.Context, d model.Digest, off, n int64) (io.ReadCloser, error)

// rebuildReader yields a file's bytes by walking its plan: one bounded range
// read per chunk, each closed before the next opens, each decoded and
// re-hashed. It holds at most one chunk.
type rebuildReader struct {
	ctx   context.Context
	next  func() (xet.ChunkRead, bool)
	stop  func()
	blobs map[xet.Hash]model.Digest
	open  openRange
	buf   []byte
	err   error
}

func newRebuildReader(ctx context.Context, plan xet.FilePlan, blobs map[xet.Hash]model.Digest, open openRange) *rebuildReader {
	next, stop := iter.Pull(iter.Seq[xet.ChunkRead](plan.Reads))
	return &rebuildReader{ctx: ctx, next: next, stop: stop, blobs: blobs, open: open}
}

func (r *rebuildReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		cr, ok := r.next()
		if !ok {
			r.err = io.EOF
			return 0, io.EOF
		}
		r.buf, r.err = r.chunk(cr)
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *rebuildReader) chunk(cr xet.ChunkRead) ([]byte, error) {
	blob, ok := r.blobs[cr.Xorb]
	if !ok {
		return nil, fmt.Errorf("xorb %s has no staged blob", cr.Xorb)
	}
	rc, err := r.open(r.ctx, blob, cr.Offset, xet.ChunkHeaderSize+int64(cr.CompressedSize))
	if err != nil {
		return nil, err
	}
	data, err := xet.DecodeChunkAt(rc, cr)
	if cerr := rc.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("closing the read of xorb %s: %w", cr.Xorb, cerr)
	}
	return data, err
}

// shardAnswer maps what a shard's verification and rebuild refuse to the answer
// the client reads, and whether retrying the same shard could succeed: true
// only for faults on Sindri's side, which it logs.
func (h *handler) shardAnswer(r *http.Request, err error) (hubError, bool) {
	var e hubError
	switch {
	case errors.Is(err, registry.ErrStagingStorage), errors.Is(err, cas.ErrSizeMismatch):
		// The store failed, or the staged bytes disagree with the plan that
		// checked them: Sindri's fault whatever the client sent.
		e = hubError{http.StatusInternalServerError, "", "internal error"}
	case errors.Is(err, xet.ErrLimit):
		e = hubError{http.StatusRequestEntityTooLarge, "", "the shard exceeds a protocol limit"}
	case errors.Is(err, xet.ErrMalformedShard):
		e = hubError{http.StatusBadRequest, "", "the body is not a valid shard"}
	case errors.Is(err, xet.ErrBadReconstruction):
		e = hubError{http.StatusBadRequest, "", shorten(err.Error(), 300)}
	case errors.Is(err, cas.ErrDigestMismatch):
		e = hubError{http.StatusBadRequest, "", "a rebuilt file is not the sha256 its shard names"}
	default:
		e = uploadError(err, "")
	}
	retryable := e.status >= http.StatusInternalServerError
	if retryable {
		h.log.ErrorContext(r.Context(), "hugging face shard", slog.String("request_id", h.requestID(r.Context())),
			slog.String("path", r.URL.Path), slog.String("error", err.Error()))
	}
	return e, retryable
}

func (h *handler) writeShardFault(w http.ResponseWriter, r *http.Request, err error) {
	e, _ := h.shardAnswer(r, err)
	writeAPIError(w, e)
}

// eventStream writes the v2 ndjson stream, one flushed line per event.
type eventStream struct {
	mu   sync.Mutex
	w    http.ResponseWriter
	rc   *http.ResponseController
	last []byte
}

func newEventStream(w http.ResponseWriter) *eventStream {
	return &eventStream{w: w, rc: http.NewResponseController(w)}
}

func (s *eventStream) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w.Header().Set("Content-Type", "application/x-ndjson")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
	_ = s.rc.Flush()
}

// send writes one event and remembers it for the heartbeat. A client that has
// gone makes the write fail; the work goes on regardless.
func (s *eventStream) send(event any) {
	line, err := json.Marshal(event)
	if err != nil {
		return // the events are maps of strings and numbers
	}
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = line
	s.write(line)
}

func (s *eventStream) repeat() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.last) > 0 {
		s.write(bytes.Clone(s.last))
	}
}

func (s *eventStream) write(line []byte) {
	_, _ = s.w.Write(line)
	_ = s.rc.Flush()
}

// whileRunning runs fn and, until it returns, repeats the last event every
// interval. The heartbeat goroutine has ended when it returns.
func (s *eventStream) whileRunning(interval time.Duration, fn func()) {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				s.repeat()
			case <-stop:
				return
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	fn()
}
