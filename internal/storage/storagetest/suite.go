// Package storagetest holds the conformance suite that every BlobStore
// implementation must pass.
//
// There is one suite, run once per backend. Two suites that drifted apart would
// defeat the point: "choosing a backend is configuration, never a code path"
// (ARCHITECTURE.md section 6) is only true while one set of assertions holds
// for all of them.
package storagetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
)

// NewStoreFunc returns a store backed by state private to one test.
type NewStoreFunc func(t *testing.T) storage.BlobStore

// partSizeCrossing is larger than the S3 backend's multipart part size, so that
// the suite exercises the multipart path rather than only single puts.
const partSizeCrossing = 10 << 20

// ReopenFunc returns a store and a function that opens a second store over the
// same persistent state, as a restarted process would. It is how the suite
// checks that state a crashed process left behind can still be cleaned up.
type ReopenFunc func(t *testing.T) (first storage.BlobStore, reopen func() storage.BlobStore)

// Option adjusts RunSuite.
type Option func(*suiteOptions)

// PeersFunc returns two stores over the same backing state, as two replicas of
// the server are: an upload one suspends, the other resumes.
type PeersFunc func(t *testing.T) (a, b storage.BlobStore)

type suiteOptions struct {
	reopen ReopenFunc
	peers  PeersFunc
}

// WithPeers enables the cases that run an upload across two stores, which is
// what several replicas over one backing store do. Every backend takes it,
// test fakes included: a fake that cannot share an upload would let a test
// pass on behaviour the real backend lacks.
func WithPeers(f PeersFunc) Option {
	return func(o *suiteOptions) { o.peers = f }
}

// WithReopen enables the cases that need a second store over the same state.
// A backend whose state dies with the process, such as memstore, omits it.
func WithReopen(f ReopenFunc) Option {
	return func(o *suiteOptions) { o.reopen = f }
}

// RunSuite runs every conformance case against the store newStore returns.
func RunSuite(t *testing.T, newStore NewStoreFunc, opts ...Option) {
	t.Helper()
	var o suiteOptions
	for _, opt := range opts {
		opt(&o)
	}

	cases := []struct {
		name string
		run  func(t *testing.T, s storage.BlobStore)
	}{
		{"PutGetRoundTripsBytesIdentically", testPutGetRoundTrip},
		{"PutEmptyBlobRoundTrips", testPutEmptyBlob},
		{"PutIsIdempotentForTheSameDigest", testPutDedup},
		{"StatReportsSizeAndDigest", testStat},
		{"StatOnAbsentBlobIsErrNotFound", testStatNotFound},
		{"GetOnAbsentBlobIsErrNotFound", testGetNotFound},
		{"GetRangeReadsFromOffset", testGetRangeOffsets},
		{"GetRangeOutsideBlobIsErrInvalidRange", testGetRangeInvalid},
		{"DeleteRemovesBlobAndIsIdempotent", testDelete},
		{"StagedUploadCommitsUnderItsDigest", testStagedUploadCommit},
		{"AppendReturnsARunningOffset", testAppendOffsets},
		{"AppendWrapsTheSourceReaderError", testAppendWrapsReaderError},
		{"AbortedUploadLeavesNothingBehind", testAbortUpload},
		{"UnknownUploadIsErrUploadNotFound", testUnknownUpload},
		{"ConcurrentPutsOfOneDigestAllSucceed", testConcurrentPut},
		{"LargeBlobRoundTripsThroughStaging", testLargeStagedBlob},
		{"SizeHintsChangeOnlyHowBytesAreCutUp", testSizeHint},
		{"PurgeUploadsRemovesIdleSessions", testPurgeRemovesIdle},
		{"PurgeUploadsKeepsRecentSessions", testPurgeKeepsRecent},
		{"PurgeUploadsNeverTouchesCommittedBlobs", testPurgeKeepsBlobs},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, newStore(t))
		})
	}

	for _, tc := range peerCases {
		t.Run(tc.name, func(t *testing.T) {
			if o.peers == nil {
				t.Skip("this run supplies no pair of stores over one backing state")
			}
			a, b := o.peers(t)
			tc.run(t, a, b)
		})
	}

	t.Run("PurgeUploadsAfterReopenRemovesOrphans", func(t *testing.T) {
		if o.reopen == nil {
			t.Skip("this backend keeps no state across a restart")
		}
		testPurgeAfterReopen(t, o.reopen)
	})
}

func testPutGetRoundTrip(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("the bytes we actually received")
	digest := digestOf(payload)

	if err := s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}

	if got := mustGet(t, ctx, s, digest); !bytes.Equal(got, payload) {
		t.Fatalf("Get returned %q, want %q", got, payload)
	}
}

func testPutEmptyBlob(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	digest := digestOf(nil)

	if err := s.Put(ctx, digest, bytes.NewReader(nil), 0); err != nil {
		t.Fatalf("Put: %v", err)
	}

	if got := mustGet(t, ctx, s, digest); len(got) != 0 {
		t.Fatalf("Get returned %d bytes, want 0", len(got))
	}

	info, err := s.Stat(ctx, digest)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size != 0 {
		t.Fatalf("Stat size = %d, want 0", info.Size)
	}
}

func testPutDedup(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("stored exactly once per digest")
	digest := digestOf(payload)

	for i := range 3 {
		if err := s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}

	info, err := s.Stat(ctx, digest)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size != int64(len(payload)) {
		t.Fatalf("Stat size = %d, want %d", info.Size, len(payload))
	}
	if got := mustGet(t, ctx, s, digest); !bytes.Equal(got, payload) {
		t.Fatalf("Get after repeated Put returned %q", got)
	}
}

func testStat(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := bytes.Repeat([]byte("s"), 4096)
	digest := digestOf(payload)

	if err := s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}

	info, err := s.Stat(ctx, digest)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Digest != digest {
		t.Fatalf("Stat digest = %v, want %v", info.Digest, digest)
	}
	if info.Size != int64(len(payload)) {
		t.Fatalf("Stat size = %d, want %d", info.Size, len(payload))
	}
}

func testStatNotFound(t *testing.T, s storage.BlobStore) {
	_, err := s.Stat(t.Context(), digestOf([]byte("never stored")))
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat error = %v, want ErrNotFound", err)
	}
}

func testGetNotFound(t *testing.T, s storage.BlobStore) {
	rc, err := s.Get(t.Context(), digestOf([]byte("also never stored")))
	if err == nil {
		_ = rc.Close()
		t.Fatal("Get on an absent blob succeeded")
	}
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get error = %v, want ErrNotFound", err)
	}
}

func testGetRangeOffsets(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("0123456789abcdef")
	digest := digestOf(payload)

	if err := s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}

	tests := []struct {
		name   string
		off    int64
		length int64
		want   string
	}{
		{name: "FromStart", off: 0, length: 4, want: "0123"},
		{name: "MidBlob", off: 6, length: 4, want: "6789"},
		{name: "ToEndWithNegativeLength", off: 10, length: -1, want: "abcdef"},
		{name: "LengthPastEndIsTruncated", off: 12, length: 1000, want: "cdef"},
		{name: "WholeBlob", off: 0, length: int64(len(payload)), want: string(payload)},
		{name: "ZeroLength", off: 4, length: 0, want: ""},
		{name: "LastByte", off: int64(len(payload)) - 1, length: 1, want: "f"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mustGetRange(t, ctx, s, digest, tc.off, tc.length)
			if string(got) != tc.want {
				t.Fatalf("GetRange(%d, %d) = %q, want %q", tc.off, tc.length, got, tc.want)
			}
		})
	}
}

func testGetRangeInvalid(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("sixteen bytes!!!")
	digest := digestOf(payload)

	if err := s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}

	tests := []struct {
		name   string
		off    int64
		length int64
		absent bool
		want   error
	}{
		{name: "NegativeOffset", off: -1, length: 4, want: storage.ErrInvalidRange},
		{name: "OffsetAtEnd", off: int64(len(payload)), length: 1, want: storage.ErrInvalidRange},
		{name: "OffsetPastEnd", off: int64(len(payload)) + 10, length: 1, want: storage.ErrInvalidRange},
		{name: "AbsentBlob", off: 0, length: 1, absent: true, want: storage.ErrNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := digest
			if tc.absent {
				d = digestOf([]byte("absent"))
			}
			rc, err := s.GetRange(ctx, d, tc.off, tc.length)
			if err == nil {
				_ = rc.Close()
				t.Fatalf("GetRange(%d, %d) succeeded, want %v", tc.off, tc.length, tc.want)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("GetRange(%d, %d) error = %v, want %v", tc.off, tc.length, err, tc.want)
			}
		})
	}
}

func testDelete(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("deleted twice")
	digest := digestOf(payload)

	if err := s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Delete(ctx, digest); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Stat(ctx, digest); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat after Delete = %v, want ErrNotFound", err)
	}
	if err := s.Delete(ctx, digest); err != nil {
		t.Fatalf("second Delete: %v, want nil", err)
	}
}

func testStagedUploadCommit(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	chunks := [][]byte{[]byte("staged "), []byte("in three "), []byte("writes")}
	payload := bytes.Join(chunks, nil)
	digest := digestOf(payload)

	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	for i, chunk := range chunks {
		if _, err := s.Append(ctx, id, bytes.NewReader(chunk)); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}

	if _, err := s.Stat(ctx, digest); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("blob is readable before CommitUpload: %v", err)
	}

	if err := s.CommitUpload(ctx, id, digest); err != nil {
		t.Fatalf("CommitUpload: %v", err)
	}
	if got := mustGet(t, ctx, s, digest); !bytes.Equal(got, payload) {
		t.Fatalf("committed blob = %q, want %q", got, payload)
	}
	if err := s.AbortUpload(ctx, id); err != nil {
		t.Fatalf("AbortUpload after commit: %v, want nil", err)
	}
}

func testAppendOffsets(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()

	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	t.Cleanup(func() { _ = s.AbortUpload(context.WithoutCancel(ctx), id) })

	var want int64
	for _, chunk := range []string{"", "hello", " ", "world", ""} {
		want += int64(len(chunk))
		got, err := s.Append(ctx, id, bytes.NewReader([]byte(chunk)))
		if err != nil {
			t.Fatalf("Append(%q): %v", chunk, err)
		}
		if got != want {
			t.Fatalf("Append(%q) offset = %d, want %d", chunk, got, want)
		}
	}
}

// failingReader yields data and then fails with err.
type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// testAppendWrapsReaderError pins that a failing source reader surfaces as an
// error the caller can match with errors.Is: the Hugging Face adapter tells a
// client that stalled apart from a storage failure by it.
func testAppendWrapsReaderError(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	readerErr := errors.New("source reader failed")

	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	t.Cleanup(func() { _ = s.AbortUpload(context.WithoutCancel(ctx), id) })

	_, err = s.Append(ctx, id, &failingReader{data: []byte("partial"), err: readerErr})
	if !errors.Is(err, readerErr) {
		t.Fatalf("Append with a failing reader = %v, want an error wrapping the reader's", err)
	}
}

func testAbortUpload(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("never committed")
	digest := digestOf(payload)

	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.AbortUpload(ctx, id); err != nil {
		t.Fatalf("AbortUpload: %v", err)
	}

	if _, err := s.Stat(ctx, digest); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat after abort = %v, want ErrNotFound", err)
	}
	if err := s.AbortUpload(ctx, id); err != nil {
		t.Fatalf("second AbortUpload: %v, want nil", err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader(payload)); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("Append after abort = %v, want ErrUploadNotFound", err)
	}
}

func testUnknownUpload(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	const unknown = storage.UploadID("0123456789abcdef0123456789abcdef")

	if _, err := s.Append(ctx, unknown, bytes.NewReader([]byte("x"))); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("Append = %v, want ErrUploadNotFound", err)
	}
	if err := s.CommitUpload(ctx, unknown, digestOf([]byte("x"))); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("CommitUpload = %v, want ErrUploadNotFound", err)
	}
	if err := s.AbortUpload(ctx, unknown); err != nil {
		t.Fatalf("AbortUpload on an unknown id = %v, want nil", err)
	}
}

func testConcurrentPut(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := bytes.Repeat([]byte("concurrent"), 512)
	digest := digestOf(payload)

	const writers = 8
	errs := make([]error, writers)

	var wg sync.WaitGroup
	wg.Add(writers)
	for i := range writers {
		go func() {
			defer wg.Done()
			errs[i] = s.Put(ctx, digest, bytes.NewReader(payload), int64(len(payload)))
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent Put %d: %v", i, err)
		}
	}
	if got := mustGet(t, ctx, s, digest); !bytes.Equal(got, payload) {
		t.Fatalf("blob is corrupt after concurrent writes: %d bytes", len(got))
	}
}

func testLargeStagedBlob(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := pseudoRandom(partSizeCrossing)
	digest := digestOf(payload)

	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}

	// Two appends, the first past the multipart part size and the second far
	// below it, which is the shape S3 rejects if parts are flushed naively:
	// every part but the last must be at least 5 MiB.
	split := partSizeCrossing - 128
	if _, err := s.Append(ctx, id, bytes.NewReader(payload[:split])); err != nil {
		t.Fatalf("Append head: %v", err)
	}
	offset, err := s.Append(ctx, id, bytes.NewReader(payload[split:]))
	if err != nil {
		t.Fatalf("Append tail: %v", err)
	}
	if offset != int64(len(payload)) {
		t.Fatalf("offset = %d, want %d", offset, len(payload))
	}

	if err := s.CommitUpload(ctx, id, digest); err != nil {
		t.Fatalf("CommitUpload: %v", err)
	}

	info, err := s.Stat(ctx, digest)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size != int64(len(payload)) {
		t.Fatalf("Stat size = %d, want %d", info.Size, len(payload))
	}

	got := mustGetRange(t, ctx, s, digest, int64(split), -1)
	if !bytes.Equal(got, payload[split:]) {
		t.Fatalf("tail range is not byte identical: %d bytes", len(got))
	}
}

// testSizeHint stages the same payload with a correct hint, one far too small,
// one far too large (which makes the S3 backend cut parts of several MiB), and
// none. The hint is advisory: every one of them stores the same bytes.
func testSizeHint(t *testing.T, s storage.BlobStore) {
	payload := pseudoRandom(partSizeCrossing*2 + 12345)
	digest := digestOf(payload)
	for _, tc := range []struct {
		name string
		hint int64
	}{
		{"Exact", int64(len(payload))},
		{"FarTooSmall", 1},
		{"FarTooLarge", 100 << 30},
		{"None", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := storage.WithSizeHint(t.Context(), tc.hint)
			id, err := s.CreateUpload(ctx)
			if err != nil {
				t.Fatalf("CreateUpload: %v", err)
			}
			if _, err := s.Append(ctx, id, bytes.NewReader(payload)); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := s.CommitUpload(ctx, id, digest); err != nil {
				t.Fatalf("CommitUpload: %v", err)
			}
			if got := mustGet(t, ctx, s, digest); !bytes.Equal(got, payload) {
				t.Fatalf("stored %d bytes that differ from the %d staged", len(got), len(payload))
			}
			if err := s.Delete(ctx, digest); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		})
	}
}

func digestOf(payload []byte) model.Digest {
	d := model.NewDigester(model.AlgorithmSHA256)
	_, _ = d.Write(payload)
	return d.Digest()
}

func mustGet(t *testing.T, ctx context.Context, s storage.BlobStore, digest model.Digest) []byte {
	t.Helper()
	rc, err := s.Get(ctx, digest)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return readAll(t, rc)
}

func mustGetRange(t *testing.T, ctx context.Context, s storage.BlobStore, digest model.Digest, off, length int64) []byte {
	t.Helper()
	rc, err := s.GetRange(ctx, digest, off, length)
	if err != nil {
		t.Fatalf("GetRange(%d, %d): %v", off, length, err)
	}
	return readAll(t, rc)
}

func readAll(t *testing.T, rc io.ReadCloser) []byte {
	t.Helper()
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			t.Errorf("closing blob: %v", cerr)
		}
	}()

	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("reading blob: %v", err)
	}
	return b
}

// pseudoRandom builds incompressible but reproducible test data.
func pseudoRandom(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewSource(1)) //nolint:gosec // test fixture, not a secret
	_, _ = r.Read(b)
	return b
}

// purgeMargin keeps the purge cases clear of clock skew between this process
// and an object store whose timestamps come from its own clock.
const purgeMargin = time.Minute

func testPurgeRemovesIdle(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader([]byte("abandoned halfway"))); err != nil {
		t.Fatalf("Append: %v", err)
	}

	n, err := s.PurgeUploads(ctx, time.Now().Add(purgeMargin), nil)
	if err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if n < 1 {
		t.Fatalf("PurgeUploads removed %d uploads, want at least 1", n)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader([]byte("more"))); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("Append after purge = %v, want ErrUploadNotFound", err)
	}
	if err := s.CommitUpload(ctx, id, digestOf([]byte("abandoned halfway"))); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("CommitUpload after purge = %v, want ErrUploadNotFound", err)
	}
}

func testPurgeKeepsRecent(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("still being pushed")
	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader(payload)); err != nil {
		t.Fatalf("Append: %v", err)
	}

	n, err := s.PurgeUploads(ctx, time.Now().Add(-time.Hour), nil)
	if err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if n != 0 {
		t.Fatalf("PurgeUploads removed %d uploads active within the last hour", n)
	}
	if err := s.CommitUpload(ctx, id, digestOf(payload)); err != nil {
		t.Fatalf("CommitUpload after a purge that should have kept it: %v", err)
	}
	if got := mustGet(t, ctx, s, digestOf(payload)); !bytes.Equal(got, payload) {
		t.Fatalf("Get = %q, want %q", got, payload)
	}
}

func testPurgeKeepsBlobs(t *testing.T, s storage.BlobStore) {
	ctx := t.Context()
	put := []byte("committed with Put")
	if err := s.Put(ctx, digestOf(put), bytes.NewReader(put), int64(len(put))); err != nil {
		t.Fatalf("Put: %v", err)
	}
	staged := pseudoRandom(partSizeCrossing + 1)
	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader(staged)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := s.CommitUpload(ctx, id, digestOf(staged)); err != nil {
		t.Fatalf("CommitUpload: %v", err)
	}

	if _, err := s.PurgeUploads(ctx, time.Now().Add(purgeMargin), nil); err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if got := mustGet(t, ctx, s, digestOf(put)); !bytes.Equal(got, put) {
		t.Fatal("a purge changed a blob written with Put")
	}
	if got := mustGet(t, ctx, s, digestOf(staged)); !bytes.Equal(got, staged) {
		t.Fatal("a purge changed a blob committed from staging")
	}
}

// A process that crashed mid-upload leaves staging state no live session
// knows about. A restarted process must still be able to clean it up.
func testPurgeAfterReopen(t *testing.T, reopen ReopenFunc) {
	ctx := t.Context()
	first, again := reopen(t)
	id, err := first.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	// Past one part, so an object store has a real multipart upload open.
	if _, err := first.Append(ctx, id, bytes.NewReader(pseudoRandom(partSizeCrossing+1))); err != nil {
		t.Fatalf("Append: %v", err)
	}

	second := again()
	n, err := second.PurgeUploads(ctx, time.Now().Add(purgeMargin), nil)
	if err != nil {
		t.Fatalf("PurgeUploads after a restart: %v", err)
	}
	if n < 1 {
		t.Fatalf("PurgeUploads after a restart removed %d uploads, want the orphan", n)
	}
	n, err = second.PurgeUploads(ctx, time.Now().Add(purgeMargin), nil)
	if err != nil {
		t.Fatalf("second PurgeUploads: %v", err)
	}
	if n != 0 {
		t.Fatalf("a second purge found %d more uploads: the first left the orphan behind", n)
	}
}

// peerCases run an upload across two stores over one backing state.
var peerCases = []struct {
	name string
	run  func(t *testing.T, a, b storage.BlobStore)
}{
	{"SuspendedUploadResumesOnAnotherStore", testSuspendResumeAcrossStores},
	{"SmallChunksAcrossStoresCommitIntact", testSmallChunksAcrossStores},
	{"SmallUploadCommitsFromTailOnly", testCommitFromTailOnly},
	{"ResumeDiscardsBytesWrittenAfterTheSavedState", testResumeDiscardsLaterBytes},
	{"PurgeKeepsALiveSuspendedUpload", testPurgeKeepsLiveSuspended},
	{"PurgeRemovesASuspendedUploadThatIsNotLive", testPurgeRemovesDeadSuspended},
	{"ResumeAfterAbortIsNotFound", testResumeAfterAbort},
}

// extend resumes an upload on st (when it has a state), appends chunk and
// suspends it again, as one request does.
func extend(t *testing.T, st storage.BlobStore, id storage.UploadID, state storage.UploadState, chunk []byte) storage.UploadState {
	t.Helper()
	ctx := t.Context()
	if state != nil {
		if err := st.ResumeUpload(ctx, id, state); err != nil {
			t.Fatalf("ResumeUpload: %v", err)
		}
	}
	if _, err := st.Append(ctx, id, bytes.NewReader(chunk)); err != nil {
		t.Fatalf("Append: %v", err)
	}
	next, err := st.SuspendUpload(ctx, id)
	if err != nil {
		t.Fatalf("SuspendUpload: %v", err)
	}
	return next
}

func commitResumed(t *testing.T, st storage.BlobStore, id storage.UploadID, state storage.UploadState, want []byte) {
	t.Helper()
	ctx := t.Context()
	if err := st.ResumeUpload(ctx, id, state); err != nil {
		t.Fatalf("ResumeUpload before commit: %v", err)
	}
	if err := st.CommitUpload(ctx, id, digestOf(want)); err != nil {
		t.Fatalf("CommitUpload: %v", err)
	}
	if got := mustGet(t, ctx, st, digestOf(want)); !bytes.Equal(got, want) {
		t.Fatalf("committed blob differs from the bytes appended: got %d bytes, want %d", len(got), len(want))
	}
}

func testSuspendResumeAcrossStores(t *testing.T, a, b storage.BlobStore) {
	ctx := t.Context()
	id, err := a.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	state := extend(t, a, id, nil, []byte("first half, written on a; "))
	state = extend(t, b, id, state, []byte("second half, written on b"))
	commitResumed(t, a, id, state, []byte("first half, written on a; second half, written on b"))
}

func testSmallChunksAcrossStores(t *testing.T, a, b storage.BlobStore) {
	ctx := t.Context()
	data := pseudoRandom(partSizeCrossing + 123)
	id, err := a.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	var state storage.UploadState
	stores := []storage.BlobStore{a, b}
	// Chunks of an awkward size, each on the other store, crossing the size at
	// which an object store cuts a part.
	const chunk = 700<<10 + 17
	for i, off := 0, 0; off < len(data); i, off = i+1, off+chunk {
		state = extend(t, stores[i%2], id, state, data[off:min(off+chunk, len(data))])
	}
	commitResumed(t, stores[1], id, state, data)
}

func testCommitFromTailOnly(t *testing.T, a, b storage.BlobStore) {
	ctx := t.Context()
	payload := []byte("small enough never to become a part")
	id, err := a.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	state := extend(t, a, id, nil, payload)
	commitResumed(t, b, id, state, payload)

	empty, err := a.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	emptyState, err := a.SuspendUpload(ctx, empty)
	if err != nil {
		t.Fatalf("SuspendUpload of an empty upload: %v", err)
	}
	commitResumed(t, b, empty, emptyState, nil)
}

func testResumeDiscardsLaterBytes(t *testing.T, a, b storage.BlobStore) {
	tests := []struct {
		name string
		lost int
	}{
		{"ASmallRequestThatNeverSaved", 1 << 10},
		{"ARequestLargeEnoughToFlushAPart", partSizeCrossing},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			kept, lost, after := pseudoRandom(1<<20), pseudoRandom(tc.lost), []byte("continues from the saved length")
			id, err := a.CreateUpload(ctx)
			if err != nil {
				t.Fatalf("CreateUpload: %v", err)
			}
			saved := extend(t, a, id, nil, kept)

			// A request that appended and then lost its place: its bytes are in
			// the backing store, its state was never saved.
			_ = extend(t, a, id, saved, lost)

			state := extend(t, b, id, saved, after)
			commitResumed(t, a, id, state, append(append([]byte(nil), kept...), after...))
		})
	}
}

func testPurgeKeepsLiveSuspended(t *testing.T, a, b storage.BlobStore) {
	ctx := t.Context()
	payload := pseudoRandom(partSizeCrossing / 2)
	id, err := a.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	state := extend(t, a, id, nil, payload)

	n, err := b.PurgeUploads(ctx, time.Now().Add(purgeMargin), func(u storage.UploadID) bool { return u == id })
	if err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if n != 0 {
		t.Fatalf("PurgeUploads removed %d uploads while the session was live", n)
	}
	commitResumed(t, b, id, state, payload)
}

func testPurgeRemovesDeadSuspended(t *testing.T, a, b storage.BlobStore) {
	ctx := t.Context()
	id, err := a.CreateUpload(ctx)
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	state := extend(t, a, id, nil, pseudoRandom(partSizeCrossing+1))

	n, err := b.PurgeUploads(ctx, time.Now().Add(purgeMargin), func(storage.UploadID) bool { return false })
	if err != nil {
		t.Fatalf("PurgeUploads: %v", err)
	}
	if n < 1 {
		t.Fatalf("PurgeUploads removed %d uploads, want the suspended one", n)
	}
	if err := b.ResumeUpload(ctx, id, state); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("ResumeUpload after a purge = %v, want ErrUploadNotFound", err)
	}
}

func testResumeAfterAbort(t *testing.T, a, b storage.BlobStore) {
	tests := []struct {
		name  string
		bytes int
	}{
		{"AnEmptyUpload", 0},
		{"ASmallUpload", 1 << 10},
		{"AnUploadWithAFlushedPart", partSizeCrossing},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id, err := a.CreateUpload(ctx)
			if err != nil {
				t.Fatalf("CreateUpload: %v", err)
			}
			state := extend(t, a, id, nil, pseudoRandom(tc.bytes))
			if err := a.ResumeUpload(ctx, id, state); err != nil {
				t.Fatalf("ResumeUpload: %v", err)
			}
			if err := a.AbortUpload(ctx, id); err != nil {
				t.Fatalf("AbortUpload: %v", err)
			}
			if err := b.ResumeUpload(ctx, id, state); !errors.Is(err, storage.ErrUploadNotFound) {
				t.Fatalf("ResumeUpload after an abort = %v, want ErrUploadNotFound", err)
			}
		})
	}
}
