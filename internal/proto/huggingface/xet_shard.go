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
	"os"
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
	// maxXorbsPerActor and maxShardsPerActor cap one actor's uploads in one
	// repository, so a writer that trickles bodies cannot take every global slot.
	maxXorbsPerActor  = 4
	maxShardsPerActor = 1
	// bodyStallTimeout is how long a CAS body may go without a byte, and the
	// grace before the average rate is held to minBodyRate (64 KiB/s).
	bodyStallTimeout = 30 * time.Second
	minBodyRate      = 64 << 10
	// xorbLease is how long a shard holds its xorbs: the rebuild's timeout and an
	// hour for the verification before it, so a slow verification cannot let the
	// rebuild outlast its lease.
	xorbLease = completionTimeout + time.Hour
	// shardHeartbeat is how often a v2 stream repeats its last event while a
	// rebuild runs, so the client's read timeout never fires.
	shardHeartbeat = 10 * time.Second
	// actorSlotWait is how long a shard waits for its actor's slot before it
	// answers 503: a retry of a shard still running waits for the first attempt
	// instead of being refused, since hf_xet gives up after five refusals.
	actorSlotWait = 2 * time.Minute
	// maxShardXorbs and maxShardIndexChunks cap the work a shard may lease before
	// any index is read: the distinct xorbs its terms name, and the chunks they
	// hold, which is what the leased indexes' memory is made of.
	maxShardXorbs       = 1 << 14
	maxShardIndexChunks = 1 << 21
	// maxShardKnownTerms caps the distinct terms of known xorbs one shard may
	// carry. The knowledge read runs a lookup per term, so this bounds its
	// round of lookups; the rows it returns are at most the sum of the terms'
	// validated spans, which maxShardIndexChunks bounds.
	maxShardKnownTerms = 1 << 16
	// leaseTimeout bounds leasing and releasing, which run detached from the
	// request so a client that gave up cannot leave a lease behind.
	leaseTimeout = 30 * time.Second
	// consumeTimeout bounds ConsumeHFStaged after a commit, which runs detached
	// from the request because it keeps the repository's knowledge.
	consumeTimeout = 30 * time.Second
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

// errBodyStalled marks a request body that stopped or crawled. It is the
// client's fault, a 408, and never a storage fault.
var errBodyStalled = errors.New("request body stalled")

// actorKey names the uploads one actor makes of one kind in one repository.
type actorKey struct {
	repo, actor string
	shard       bool
}

// actorSlots counts uploads in flight per actorKey. Entries leave when no
// upload holds or waits for one, so the map is as large as the uploads in
// flight.
type actorSlots struct {
	mu sync.Mutex
	n  map[actorKey]*actorSem
}

// actorSem is the slots of one key. users counts holders and waiters.
type actorSem struct {
	slots chan struct{}
	users int
}

// take gets one of limit slots of k. With wait zero it never blocks and refuses
// at once when the actor is at its cap; otherwise it waits for a slot, bounded
// by ctx and by wait.
func (a *actorSlots) take(ctx context.Context, k actorKey, limit int, wait time.Duration) (release func(), ok bool) {
	a.mu.Lock()
	if a.n == nil {
		a.n = map[actorKey]*actorSem{}
	}
	sem := a.n[k]
	if sem == nil {
		sem = &actorSem{slots: make(chan struct{}, limit)}
		a.n[k] = sem
	}
	sem.users++
	a.mu.Unlock()
	leave := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if sem.users--; sem.users <= 0 {
			delete(a.n, k)
		}
	}
	select {
	case sem.slots <- struct{}{}:
		return func() { <-sem.slots; leave() }, true
	default:
	}
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case sem.slots <- struct{}{}:
			return func() { <-sem.slots; leave() }, true
		case <-t.C:
		case <-ctx.Done():
		}
	}
	leave()
	return nil, false
}

func (h *handler) busy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeAPIError(w, hubError{http.StatusServiceUnavailable, "", "the server is busy: retry"})
}

// takeSlots takes the actor's slot and then a global slot, waiting for the
// global one under the request context. A shard (wait > 0) waits for its
// actor's slot too, holding no global slot meanwhile, and is told 503 only when
// the wait ends; a xorb (wait 0) is refused at once when the actor is at its cap.
func (h *handler) takeSlots(w http.ResponseWriter, r *http.Request, sem chan struct{}, k actorKey, limit int, wait time.Duration) (release func(), ok bool) {
	releaseActor, ok := h.actors.take(r.Context(), k, limit, wait)
	if !ok {
		h.busy(w)
		return nil, false
	}
	releaseGlobal, ok := h.acquire(w, r, sem)
	if !ok {
		releaseActor()
		return nil, false
	}
	return func() { releaseGlobal(); releaseActor() }, true
}

// deadlineSetter is the body's SetReadDeadline for w. A writer that cannot set
// one (http.ErrNotSupported) leaves the stall rule to the rate check alone;
// that is logged once, at debug level.
func (h *handler) deadlineSetter(w http.ResponseWriter) func(time.Time) error {
	rc := http.NewResponseController(w)
	return func(t time.Time) error {
		err := rc.SetReadDeadline(t)
		if errors.Is(err, http.ErrNotSupported) {
			h.noDeadline.Do(func() {
				h.log.Debug("hugging face upload: the response writer cannot set a read deadline, so a body that stops is not cut until the server's own timeouts")
			})
		}
		return err
	}
}

// stallReader enforces a minimum transfer rate on a request body. Each Read
// pushes the connection's read deadline stall ahead, so a body that stops
// fails its read. After the first stall of reading, an average below minRate
// bytes a second is refused as well. Both surface as errBodyStalled.
type stallReader struct {
	r           io.Reader
	setDeadline func(time.Time) error
	stall       time.Duration
	minRate     int64
	now         func() time.Time
	start       time.Time
	n           int64
	aborted     bool
	// short is set when the body ended before its Content-Length: the
	// client's fault, however the reader that saw it wrapped the error.
	short bool
}

func newStallReader(r io.Reader, setDeadline func(time.Time) error, stall time.Duration, minRate int64) *stallReader {
	return &stallReader{r: r, setDeadline: setDeadline, stall: stall, minRate: minRate, now: time.Now}
}

func (s *stallReader) Read(p []byte) (int, error) {
	now := s.now()
	if s.start.IsZero() {
		s.start = now
	}
	if el := now.Sub(s.start); el >= s.stall && float64(s.n) < float64(s.minRate)*el.Seconds() {
		s.abort()
		return 0, fmt.Errorf("%w: %d bytes in %s", errBodyStalled, s.n, el.Round(time.Millisecond))
	}
	_ = s.setDeadline(now.Add(s.stall))
	n, err := s.r.Read(p)
	s.n += int64(n)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = fmt.Errorf("%w: no bytes for %s", errBodyStalled, s.stall)
	}
	switch {
	case errors.Is(err, io.EOF):
		s.finish()
	case err != nil:
		s.short = s.short || errors.Is(err, io.ErrUnexpectedEOF)
		s.abort()
	}
	return n, err
}

// endedShort reports whether the client's body ended before its declared
// length. Read it only after every reader of the body has returned.
func (s *stallReader) endedShort() bool { return s.short }

// finish clears the read deadline once the body is done. A deadline left
// behind would fire on the server's background read long after, and cut the
// connection under a stream that is still running. After an abort it does
// nothing.
func (s *stallReader) finish() {
	if !s.aborted {
		_ = s.setDeadline(time.Time{})
	}
}

// abort expires the deadline. The server drains what is left of an unread body
// before it answers; with the deadline past, that drain fails at once and the
// connection closes after the answer, where a cleared deadline would make the
// answer wait for a client that has stopped sending.
func (s *stallReader) abort() {
	s.aborted = true
	_ = s.setDeadline(s.now())
}

// shardXorbs are the staged xorbs a shard may use: what this actor staged in
// this repository, unexpired, and now leased to this request.
type shardXorbs struct {
	// staged holds every xorb a term may name: the leased ones, and the known
	// ones with the synthetic layout knownXorbs builds.
	staged map[xet.Hash]xet.StagedXorb
	blobs  map[xet.Hash]model.Digest
	// known holds, for a xorb a commit consumed, where its chunks sit in files
	// placed in this repository. A xorb is in blobs or in known, never both.
	known map[xet.Hash]knownXorb
	// bad holds the ranges whose placed bytes failed a re-hash in this request:
	// no later read of the request tries them again.
	bad map[registry.HFPlacedRange]bool
}

// newShardXorbs returns an empty set with every map made, so no builder can hit
// a nil-map write, in abandon (bad) or when adding a known xorb.
func newShardXorbs(n int) shardXorbs {
	return shardXorbs{
		staged: make(map[xet.Hash]xet.StagedXorb, n),
		blobs:  make(map[xet.Hash]model.Digest, n),
		known:  map[xet.Hash]knownXorb{},
		bad:    map[registry.HFPlacedRange]bool{},
	}
}

// knownXorb is a consumed xorb the repository still knows: ranges of placed
// files hold its chunks as plaintext, and prefix[i] is the plaintext size of
// chunks [0, i).
type knownXorb struct {
	ranges []registry.HFPlacedRange
	prefix []int64
}

// errKnowledgeCorrupt means bytes placed in this repository disagree with what
// the repository kept of the xorb they came from. Sindri's data is wrong, so
// it is a logged 500, never the client's fault.
var errKnowledgeCorrupt = errors.New("placed bytes disagree with the kept xorb knowledge")

// errChunkMismatch marks, inside errKnowledgeCorrupt, bytes that read fully and
// did not hash, as opposed to a span that ended early.
var errChunkMismatch = errors.New("chunk does not hash")

// addKnown decodes the knowledge of unstaged xorbs and adds each as a staged
// xorb with a synthetic stored layout (every chunk stored, scheme none), which
// is what PlanFile needs and CheckLayout can verify. Its offsets mean nothing
// for reads: those go to the placed ranges. Ranges outside the chunk list are
// dropped, and a xorb left with none is not known. The chunks of every staged
// and known xorb are re-summed against maxChunks, because the counts the work
// cap used were read before the lists were fetched and a concurrent writer may
// have changed what the repository keeps in between.
func (x *shardXorbs) addKnown(known map[string]registry.HFKnownXorb, maxChunks int64) error {
	for name, k := range known {
		hash, err := xet.ParseHash(name)
		if err != nil {
			return fmt.Errorf("known xorb name %q: %w", name, err)
		}
		if _, ok := x.staged[hash]; ok {
			continue // one source per xorb: the staged copy wins
		}
		chunks, err := xet.DecodeIndex(k.ChunkIndex)
		if err != nil {
			return fmt.Errorf("reading the kept chunk list of xorb %s: %w", name, err)
		}
		kx := knownXorb{prefix: make([]int64, len(chunks)+1)}
		var stored int64
		for i := range chunks {
			size := int64(chunks[i].UncompressedSize)
			chunks[i].Offset = stored
			chunks[i].CompressedSize = chunks[i].UncompressedSize
			chunks[i].Scheme = 0
			stored += xet.ChunkHeaderSize + size
			kx.prefix[i+1] = kx.prefix[i] + size
		}
		for _, r := range k.Ranges {
			if r.ChunkStart < r.ChunkEnd && int64(r.ChunkEnd) <= int64(len(chunks)) && r.FileOffset >= 0 {
				kx.ranges = append(kx.ranges, r)
			}
		}
		if len(kx.ranges) == 0 {
			continue
		}
		sx := xet.StagedXorb{Hash: hash, Size: stored, Chunks: chunks}
		if err := sx.CheckLayout(); err != nil {
			return err
		}
		x.staged[hash] = sx
		x.known[hash] = kx
	}
	var total int64
	for _, sx := range x.staged {
		total += int64(len(sx.Chunks))
	}
	if total > maxChunks {
		return fmt.Errorf("%w: the shard's xorbs hold %d chunks, more than %d", xet.ErrLimit, total, maxChunks)
	}
	return nil
}

// cover returns the placed range that covers chunk pos and reaches furthest,
// so a term one range holds is read in one span. Ranges in bad are skipped.
func (k knownXorb) cover(pos uint32, bad map[registry.HFPlacedRange]bool) (registry.HFPlacedRange, bool) {
	var best registry.HFPlacedRange
	found := false
	for _, r := range k.ranges {
		if !bad[r] && r.ChunkStart <= pos && pos < r.ChunkEnd && (!found || r.ChunkEnd > best.ChunkEnd) {
			best, found = r, true
		}
	}
	return best, found
}

// covers reports whether placed ranges hold every chunk of [start, end).
func (k knownXorb) covers(start, end uint32) bool {
	for pos := start; pos < end; {
		r, ok := k.cover(pos, nil)
		if !ok {
			return false
		}
		pos = r.ChunkEnd
	}
	return true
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
	release, ok := h.takeSlots(w, r, h.shardSem, actorKey{rt.repo, g.actor, true}, maxShardsPerActor, h.actorWait)
	if !ok {
		return
	}
	defer release()

	body := newStallReader(r.Body, h.deadlineSetter(w), h.bodyStall, h.minBodyRate)
	shard, err := xet.ParseShard(body)
	body.finish()
	if err != nil {
		if !errors.Is(err, xet.ErrLimit) && !errors.Is(err, xet.ErrMalformedShard) && !errors.Is(err, errBodyStalled) {
			// The body ended or failed before the declared length: the client's fault.
			err = fmt.Errorf("%w: %w", xet.ErrMalformedShard, err)
		}
		h.writeShardFault(w, r, err)
		return
	}

	// Cap the work before any index is read: the distinct xorbs its terms name,
	// and the chunks they hold. Only term xorbs are read, so only they are
	// leased; a xorb named by CAS info alone is never used.
	names := shardTermXorbNames(shard)
	if err := h.checkShardWork(r.Context(), rt.repo, g.actor, names, shardTerms(shard, names)); err != nil {
		h.writeShardFault(w, r, err)
		return
	}

	// Lease them, detached so that a request that ends mid-call cannot leave a
	// lease nobody releases.
	leaseCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), leaseTimeout)
	leaseID, leased, err := h.reg.LeaseHFXorbs(leaseCtx, rt.repo, g.actor, names, h.now().Add(xorbLease))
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
	// A xorb that is not staged may be one a commit consumed, which the
	// repository still knows through files placed in it.
	var unstaged []string
	for _, n := range names {
		if hash, err := xet.ParseHash(n); err == nil {
			if _, ok := xorbs.staged[hash]; !ok {
				unstaged = append(unstaged, n)
			}
		}
	}
	if len(unstaged) > 0 {
		// Refuse terms the kept chunk lists cannot hold before the query, so what it
		// is given is already inside each list.
		terms, err := h.validKnownTerms(r.Context(), rt.repo, shardTerms(shard, unstaged), unstaged)
		if errors.Is(err, errBadKnownTerm) {
			writeAPIError(w, hubError{http.StatusBadRequest, "", errUnstagedXorb})
			return
		}
		var known map[string]registry.HFKnownXorb
		if err == nil {
			known, err = h.reg.HFXorbKnowledge(r.Context(), rt.repo, terms)
		}
		if err == nil {
			err = xorbs.addKnown(known, h.maxIndexChunks)
		}
		if err != nil {
			h.writeShardFault(w, r, err)
			return
		}
	}
	for _, f := range shard.Files {
		for _, t := range f.Terms {
			if _, ok := xorbs.staged[t.XorbHash]; !ok {
				writeAPIError(w, hubError{http.StatusBadRequest, "", errUnstagedXorb})
				return
			}
			// Every chunk of a known xorb's term must be held by a placed range.
			// A range outside the chunk list is left for PlanFile to refuse.
			if k, ok := xorbs.known[t.XorbHash]; ok && t.ChunkStart < t.ChunkEnd &&
				int(t.ChunkEnd) < len(k.prefix) && !k.covers(t.ChunkStart, t.ChunkEnd) {
				writeAPIError(w, hubError{http.StatusBadRequest, "", errUnstagedXorb})
				return
			}
		}
	}

	if rt.version == 2 {
		h.streamShard(w, r, rt, g, shard, xorbs, releaseLease)
		return
	}
	plans, err := verifyShard(r.Context(), shard, xorbs, h.chunkBudget, nil)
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
	plans, err := verifyShard(r.Context(), shard, xorbs, h.chunkBudget, func(done, total int) {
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

// errUnstagedXorb is the 400 for a term naming a xorb this actor did not stage
// here. A client that reused a local xorb cache can send one.
const errUnstagedXorb = "a referenced xorb was not uploaded to this repository by this user; " +
	"if the client reused a local cache, clear HF_XET_CACHE and upload again"

// shardTerms lists the terms of the shard that name one of these xorbs, so the
// knowledge read can fetch the ranges each term needs.
func shardTerms(s xet.Shard, names []string) []registry.HFXorbTerm {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	var out []registry.HFXorbTerm
	for _, f := range s.Files {
		for _, t := range f.Terms {
			if x := t.XorbHash.String(); want[x] {
				out = append(out, registry.HFXorbTerm{Xorb: x, ChunkStart: t.ChunkStart, ChunkEnd: t.ChunkEnd})
			}
		}
	}
	return out
}

// errBadKnownTerm marks a term over a xorb whose kept chunk list is missing, or
// whose chunks are not inside it.
var errBadKnownTerm = errors.New("a term the kept chunk list cannot hold")

// validKnownTerms checks every term of a known xorb against the kept chunk
// count: the xorb must have a list, and the term must be a non-empty range
// inside it. A term outside would be refused by PlanFile anyway.
func (h *handler) validKnownTerms(ctx context.Context, repo string, terms []registry.HFXorbTerm, unstaged []string) ([]registry.HFXorbTerm, error) {
	counts, err := h.reg.HFXorbKnowledgeCounts(ctx, repo, unstaged)
	if err != nil {
		return nil, err
	}
	for _, t := range terms {
		n, ok := counts[t.Xorb]
		if !ok || t.ChunkStart >= t.ChunkEnd || int64(t.ChunkEnd) > n {
			return nil, errBadKnownTerm
		}
	}
	return terms, nil
}

// shardTermXorbNames lists the xorbs a shard's terms name, once each. Only these
// are ever read, so only these are leased.
func shardTermXorbNames(s xet.Shard) []string {
	seen := map[xet.Hash]bool{}
	var names []string
	for _, f := range s.Files {
		for _, t := range f.Terms {
			if !seen[t.XorbHash] {
				seen[t.XorbHash] = true
				names = append(names, t.XorbHash.String())
			}
		}
	}
	return names
}

// checkShardWork refuses a shard that names too many xorbs, or whose staged
// xorbs hold too many chunks, before their indexes are fetched. terms are the
// shard's terms, which bound the knowledge read.
func (h *handler) checkShardWork(ctx context.Context, repo, actor string, names []string, terms []registry.HFXorbTerm) error {
	if len(names) > h.maxXorbs {
		return fmt.Errorf("%w: the shard's terms name %d xorbs, more than %d", xet.ErrLimit, len(names), h.maxXorbs)
	}
	counts, err := h.reg.HFXorbChunkCounts(ctx, repo, actor, names)
	if err != nil {
		return err
	}
	var total int64
	for _, n := range counts {
		total += n
	}
	// Xorbs that are not staged count through what the repository kept of them,
	// so that reusing a cache costs the same as uploading it.
	var unstaged []string
	for _, n := range names {
		if _, ok := counts[n]; !ok {
			unstaged = append(unstaged, n)
		}
	}
	kcounts, err := h.reg.HFXorbKnowledgeCounts(ctx, repo, unstaged)
	if err != nil {
		return err
	}
	for _, n := range kcounts {
		total += n
	}
	// The per-term read returns up to one row per chunk a term spans, so the
	// chunks the distinct terms of known xorbs span are bounded the same way.
	seen := map[registry.HFXorbTerm]bool{}
	var span int64
	for _, t := range terms {
		n, ok := kcounts[t.Xorb]
		if !ok || t.ChunkStart >= t.ChunkEnd || seen[t] {
			continue
		}
		seen[t] = true
		span += min(int64(t.ChunkEnd), n) - min(int64(t.ChunkStart), n)
	}
	if len(seen) > h.maxKnownTerms {
		return fmt.Errorf("%w: the shard has %d distinct terms of known xorbs, more than %d", xet.ErrLimit, len(seen), h.maxKnownTerms)
	}
	if span > h.maxIndexChunks {
		return fmt.Errorf("%w: the shard's terms of known xorbs span %d chunks, more than %d", xet.ErrLimit, span, h.maxIndexChunks)
	}
	if total > h.maxIndexChunks {
		return fmt.Errorf("%w: the shard's xorbs hold %d chunks, more than %d", xet.ErrLimit, total, h.maxIndexChunks)
	}
	return nil
}

// stagedXorbs decodes the leased rows. Sindri wrote these indexes, so one that
// does not decode is an internal fault, not a bad request.
func stagedXorbs(leased map[string]registry.HFStagedXorb) (shardXorbs, error) {
	out := newShardXorbs(len(leased))
	for name, row := range leased {
		hash, err := xet.ParseHash(name)
		if err != nil {
			return shardXorbs{}, fmt.Errorf("staged xorb name %q: %w", name, err)
		}
		chunks, err := xet.DecodeIndex(row.Index)
		if err != nil {
			return shardXorbs{}, fmt.Errorf("reading the index of staged xorb %s: %w", name, err)
		}
		sx := xet.StagedXorb{Hash: hash, Size: row.Size, Chunks: chunks}
		if err := sx.CheckLayout(); err != nil {
			return shardXorbs{}, err
		}
		out.staged[hash] = sx
		out.blobs[hash] = row.BlobDigest
	}
	return out, nil
}

// verifyShard checks every CAS-info entry for a staged xorb and plans every
// file, which recomputes its verification and file hashes. It writes nothing.
// progress, when set, hears of each planned file. A CAS-info entry for a xorb
// that is not a term xorb is ignored: only term xorbs are leased, and the rest
// are never read. ctx is checked between files and inside each plan, so a
// cancelled request stops the work.
func verifyShard(ctx context.Context, shard xet.Shard, xorbs shardXorbs, budget int64, progress func(done, total int)) ([]xet.FilePlan, error) {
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
		if steps > budget {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("verifying the shard: %w", err)
		}
		p, err := xet.PlanFileContext(ctx, f, xorbs.staged, maxObjectBytes)
		if err != nil {
			return nil, err
		}
		steps += p.Chunks
		plans = append(plans, p)
		if progress != nil && steps <= budget {
			progress(i+1, len(shard.Files))
		}
	}
	if steps > budget {
		return nil, fmt.Errorf("%w: the shard follows more than %d chunks", xet.ErrLimit, budget)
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
	ranges := planFileRanges(plan, xorbs)
	var want model.Digest
	if f.SHA256 != nil {
		want = model.NewDigest(model.AlgorithmSHA256, f.SHA256[:])
		// A retry: the file is already staged, so only the links are missing. The
		// link rests on the sha256 claim alone, which is safe: it joins this
		// caller's own staged blob to this caller's own leased xorbs, in rows
		// scoped to the caller. It places nothing and reveals nothing. It records
		// no ranges: the staged bytes were never checked against these terms, and
		// a range is repository knowledge once the file is placed. Only a rebuild
		// that Sindri produced from the terms may say where they landed.
		size, staged, err := h.reg.HFBlobStaged(ctx, repo, actor, want)
		if err != nil {
			return err
		}
		if staged && size == plan.Size {
			err := h.reg.LinkHFBlobXorbs(ctx, repo, actor, want, names, h.now().Add(registry.HFStagedBlobTTL))
			if err == nil || !errors.Is(err, registry.ErrHFNotStaged) {
				return err
			}
		}
	}
	rd := newRebuildReader(ctx, plan, xorbs, h.reg.OpenHFBlobRange)
	rd.drop = func(ctx context.Context, xorb xet.Hash, rng registry.HFPlacedRange) {
		if err := h.reg.DeleteHFXorbRange(ctx, repo, xorb.String(), rng); err != nil {
			h.log.ErrorContext(ctx, "hugging face shard: dropping a bad xorb range", slog.String("error", err.Error()))
			return
		}
		h.log.WarnContext(ctx, "hugging face shard: dropped a xorb range whose placed bytes do not hash",
			slog.String("xorb", xorb.String()), slog.String("blob", rng.Blob.String()))
	}
	defer rd.stop()
	_, err := h.reg.StageHFRebuilt(ctx, registry.StageHFRebuiltParams{
		Repo: repo, Actor: actor, Size: plan.Size, Want: want, Body: rd, XorbHashes: names, Ranges: ranges,
		Expires: h.now().Add(registry.HFStagedBlobTTL),
	})
	return err
}

// planFileRanges says where each term of a planned file lands in it: the
// running sum of the terms' sizes. A commit that places the file keeps them as
// the repository's knowledge of those xorbs.
func planFileRanges(p xet.FilePlan, xorbs shardXorbs) []registry.HFFileRange {
	out := make([]registry.HFFileRange, 0, len(p.Terms))
	var off int64
	for _, t := range p.Terms {
		out = append(out, registry.HFFileRange{XorbHash: t.Xorb.String(), ChunkStart: t.Start, ChunkEnd: t.End, FileOffset: off})
		for _, c := range xorbs.staged[t.Xorb].Chunks[t.Start:t.End] {
			off += int64(c.UncompressedSize)
		}
	}
	return out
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

// rebuildReader yields a file's bytes by walking its plan. A term on a staged
// xorb is one bounded range read of the xorb blob, its chunks decoded and
// re-hashed in turn. A term on a known xorb is read as plaintext from the
// placed files that hold its chunks, one bounded span per covering range, split
// by the known sizes and re-hashed against the plan. Each reader is closed
// before the next opens, and it holds at most one chunk.
type rebuildReader struct {
	ctx   context.Context
	next  func() (xet.TermReads, bool)
	halt  func()
	xorbs shardXorbs
	open  openRange
	term  xet.TermReads
	// i is the next chunk of the term; segLeft the chunks left in the open span.
	i       int
	segLeft int
	rc      io.ReadCloser
	// cur is the placed range the open span of a known xorb is read from.
	cur registry.HFPlacedRange
	// drop, when set, removes a range whose bytes fail the re-hash twice.
	drop func(ctx context.Context, xorb xet.Hash, rng registry.HFPlacedRange)
	buf  []byte
	err  error
}

func newRebuildReader(ctx context.Context, plan xet.FilePlan, xorbs shardXorbs, open openRange) *rebuildReader {
	next, halt := iter.Pull(iter.Seq[xet.TermReads](plan.TermReads))
	return &rebuildReader{ctx: ctx, next: next, halt: halt, xorbs: xorbs, open: open}
}

// stop ends the walk and closes the term's reader still open.
func (r *rebuildReader) stop() {
	r.halt()
	_ = r.closeTerm()
}

func (r *rebuildReader) closeTerm() error {
	if r.rc == nil {
		return nil
	}
	err := r.rc.Close()
	r.rc = nil
	if err != nil {
		return fmt.Errorf("closing the read of xorb %s: %w", r.term.At(0).Xorb, err)
	}
	return nil
}

func (r *rebuildReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		r.buf, r.err = r.chunk()
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// advance closes the open span and opens the next: the rest of the term, or the
// next term's first.
func (r *rebuildReader) advance() error {
	if err := r.closeTerm(); err != nil {
		return err
	}
	if r.i >= r.term.Len() {
		t, ok := r.next()
		if !ok {
			return io.EOF
		}
		r.term, r.i = t, 0
	}
	xorb := r.term.Term.Xorb
	if k, ok := r.xorbs.known[xorb]; ok {
		return r.openKnown(xorb, k)
	}
	blob, ok := r.xorbs.blobs[xorb]
	if !ok {
		return fmt.Errorf("xorb %s has no staged blob", xorb)
	}
	rc, err := r.open(r.ctx, blob, r.term.Offset, r.term.Length)
	if err != nil {
		return err
	}
	r.rc, r.segLeft = rc, r.term.Len()
	return nil
}

// openKnown opens the span of placed plaintext that holds the term's chunks
// from the next one on, as far as one range reaches.
func (r *rebuildReader) openKnown(xorb xet.Hash, k knownXorb) error {
	pos := r.term.Term.Start + uint32(r.i) //nolint:gosec // G115: i is below the term's chunk count, a uint32 range
	rng, ok := k.cover(pos, r.xorbs.bad)
	if !ok {
		return fmt.Errorf("%w: no placed range holds chunk %d of xorb %s", errKnowledgeCorrupt, pos, xorb)
	}
	end := min(rng.ChunkEnd, r.term.Term.End)
	off := rng.FileOffset + k.prefix[pos] - k.prefix[rng.ChunkStart]
	rc, err := r.open(r.ctx, rng.Blob, off, k.prefix[end]-k.prefix[pos])
	if err != nil {
		return err
	}
	r.rc, r.segLeft, r.cur = rc, int(end-pos), rng
	return nil
}

// chunk yields the next chunk, moving to the next span when this one is done.
// A chunk of placed plaintext that fails its re-hash, or whose span ends early,
// sends the read to another range that covers it; only when none is left is
// the knowledge corrupt. Chunks already yielded were each verified.
func (r *rebuildReader) chunk() ([]byte, error) {
	for {
		if r.rc == nil || r.segLeft == 0 {
			if err := r.advance(); err != nil {
				return nil, err
			}
		}
		cr := r.term.At(r.i)
		if _, known := r.xorbs.known[cr.Xorb]; !known {
			data, err := xet.DecodeChunkAt(r.rc, cr)
			r.i++
			r.segLeft--
			if err != nil {
				// Nothing reads on after a failure, so the term's reader goes now.
				_ = r.closeTerm()
			}
			return data, err
		}
		data, err := readKnownChunk(r.rc, cr)
		if err == nil {
			r.i++
			r.segLeft--
			return data, nil
		}
		if !errors.Is(err, errKnowledgeCorrupt) {
			_ = r.closeTerm()
			return nil, err
		}
		r.abandon(cr, err)
	}
}

// abandon gives up the range the failed chunk was read from for the rest of the
// request. A range that fails a hash is dropped from the repository's knowledge
// only if reading the same chunk again gives the same bytes, so a transient
// read fault cannot delete good knowledge.
func (r *rebuildReader) abandon(cr xet.ChunkRead, cause error) {
	bad := r.cur
	_ = r.closeTerm()
	r.segLeft = 0
	r.xorbs.bad[bad] = true
	if r.drop != nil && errors.Is(cause, errChunkMismatch) && r.stillMismatches(cr, bad) {
		r.drop(r.ctx, cr.Xorb, bad)
	}
}

// stillMismatches re-reads the failed chunk from its range and reports whether
// it fails the hash again. A read that fails is not a mismatch.
func (r *rebuildReader) stillMismatches(cr xet.ChunkRead, rng registry.HFPlacedRange) bool {
	k := r.xorbs.known[cr.Xorb]
	pos := r.term.Term.Start + uint32(r.i) //nolint:gosec // G115: i is below the term's chunk count
	off := rng.FileOffset + k.prefix[pos] - k.prefix[rng.ChunkStart]
	rc, err := r.open(r.ctx, rng.Blob, off, int64(cr.UncompressedSize))
	if err != nil {
		return false
	}
	defer func() { _ = rc.Close() }()
	data := make([]byte, cr.UncompressedSize)
	if _, err := io.ReadFull(rc, data); err != nil {
		return false
	}
	return xet.ChunkHash(data) != cr.Hash
}

// readKnownChunk reads one chunk of placed plaintext and checks it against the
// hash the plan holds. Placed bytes that do not hash are Sindri's own data
// gone wrong, errKnowledgeCorrupt, not a bad request.
func readKnownChunk(rc io.Reader, cr xet.ChunkRead) ([]byte, error) {
	data := make([]byte, cr.UncompressedSize)
	if _, err := io.ReadFull(rc, data); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: placed bytes of xorb %s end early: %w", errKnowledgeCorrupt, cr.Xorb, err)
		}
		return nil, fmt.Errorf("reading placed bytes of xorb %s: %w", cr.Xorb, err)
	}
	if xet.ChunkHash(data) != cr.Hash {
		return nil, fmt.Errorf("%w: a chunk of xorb %s does not hash to its kept entry: %w", errKnowledgeCorrupt, cr.Xorb, errChunkMismatch)
	}
	return data, nil
}

// shardAnswer maps what a shard's verification and rebuild refuse to the answer
// the client reads, and whether retrying the same shard could succeed: true
// only for faults on Sindri's side, which it logs.
func (h *handler) shardAnswer(r *http.Request, err error) (hubError, bool) {
	var e hubError
	switch {
	case errors.Is(err, errBodyStalled):
		e = hubError{http.StatusRequestTimeout, "", "the request body arrived too slowly"}
	case r.Context().Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		// The client's own request ended during verification: nobody reads the
		// answer, and the lease is released on the way out. A context error from
		// anything else (a storage or database deadline inside the detached
		// rebuild, the lease timeout) is Sindri's fault and falls through to a
		// logged, retryable 500.
		return hubError{http.StatusServiceUnavailable, "", "the request ended"}, false
	case errors.Is(err, registry.ErrStagingStorage), errors.Is(err, cas.ErrSizeMismatch), errors.Is(err, errKnowledgeCorrupt):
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
	// A reverse proxy that buffers the stream would hold every event, and the
	// heartbeat, until the end.
	s.w.Header().Set("X-Accel-Buffering", "no")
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
