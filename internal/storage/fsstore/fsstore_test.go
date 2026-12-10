package fsstore_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
	"github.com/spj/sindri/internal/storage/fsstore"
	"github.com/spj/sindri/internal/storage/storagetest"
)

// The filesystem backend runs the shared conformance suite without Docker, so
// every `make test` exercises it. The S3 backend runs the same suite under the
// integration tag. See internal/storage/conformance_integration_test.go.
func TestFSStore_Conformance(t *testing.T) {
	storagetest.RunSuite(t, func(t *testing.T) storage.BlobStore {
		return newStore(t)
	}, storagetest.WithReopen(reopenFS), storagetest.WithPeers(peersFS))
}

// reopenFS is a second store over the same root, as a restarted process sees it.
func reopenFS(t *testing.T) (storage.BlobStore, func() storage.BlobStore) {
	root := t.TempDir()
	open := func() storage.BlobStore {
		s, err := fsstore.New(root)
		if err != nil {
			t.Fatalf("fsstore.New: %v", err)
		}
		return s
	}
	return open(), open
}

// peersFS is two stores over one root, as two replicas on a shared volume are.
func peersFS(t *testing.T) (storage.BlobStore, storage.BlobStore) {
	root := t.TempDir()
	open := func() storage.BlobStore {
		s, err := fsstore.New(root)
		if err != nil {
			t.Fatalf("fsstore.New: %v", err)
		}
		return s
	}
	return open(), open()
}

func TestNew_RejectsAnEmptyRoot(t *testing.T) {
	if _, err := fsstore.New("  "); err == nil {
		t.Fatal("New(\"  \") succeeded, want an error")
	}
}

func TestFSStore_FansOutByDigestPrefix(t *testing.T) {
	s := newStore(t)
	payload := []byte("fanned out")
	digest := digestOf(payload)

	if err := s.Put(t.Context(), digest, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Put: %v", err)
	}

	h := digest.Hex()
	want := filepath.Join(s.Root(), "blobs", "sha256", h[0:2], h[2:4], h)
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("blob is not at the fanned-out path %s: %v", want, err)
	}
}

func TestFSStore_PutRejectsASizeMismatch(t *testing.T) {
	s := newStore(t)
	payload := []byte("claimed longer than it is")
	digest := digestOf(payload)

	err := s.Put(t.Context(), digest, bytes.NewReader(payload), int64(len(payload))+10)
	if err == nil {
		t.Fatal("Put with a wrong size succeeded")
	}
	if _, err := s.Stat(t.Context(), digest); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a short write reached the content addressed key: %v", err)
	}
}

// A rejected write must not leave anything behind in staging either, or a
// pathological client could fill the disk one failed upload at a time.
func TestFSStore_FailedPutLeavesNoStagingFile(t *testing.T) {
	s := newStore(t)
	payload := []byte("discarded")

	if err := s.Put(t.Context(), digestOf(payload), bytes.NewReader(payload), 99); err == nil {
		t.Fatal("Put with a wrong size succeeded")
	}

	entries, err := os.ReadDir(filepath.Join(s.Root(), "staging"))
	if err != nil {
		t.Fatalf("reading staging: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("staging holds %d leftover entries", len(entries))
	}
}

func TestFSStore_ProbeReportsAReadOnlyRoot(t *testing.T) {
	s := newStore(t)

	if err := s.Probe(t.Context()); err != nil {
		t.Fatalf("Probe on a writable root: %v", err)
	}

	staging := filepath.Join(s.Root(), "staging")
	if err := os.Chmod(staging, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(staging, 0o750) })

	if os.Geteuid() == 0 {
		t.Skip("running as root, which ignores directory permissions")
	}
	if err := s.Probe(t.Context()); err == nil {
		t.Fatal("Probe on a read-only staging directory succeeded")
	}
}

func TestFSStore_RejectsAMalformedUploadID(t *testing.T) {
	s := newStore(t)

	if _, err := s.Append(t.Context(), storage.UploadID("../../etc/passwd"), bytes.NewReader(nil)); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("Append with a traversal id = %v, want ErrUploadNotFound", err)
	}
}

func newStore(t *testing.T) *fsstore.Store {
	t.Helper()

	s, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("fsstore.New: %v", err)
	}
	return s
}

func digestOf(payload []byte) model.Digest {
	d := model.NewDigester(model.AlgorithmSHA256)
	_, _ = d.Write(payload)
	return d.Digest()
}

// holdOpen is an Append body that has delivered some bytes and then waits, so
// the append is in flight, holding its file, until released.
type holdOpen struct {
	started chan struct{}
	release chan struct{}
	stage   int
}

func newHoldOpen() *holdOpen {
	return &holdOpen{started: make(chan struct{}), release: make(chan struct{})}
}

func (h *holdOpen) Read(p []byte) (int, error) {
	switch h.stage {
	case 0:
		h.stage = 1
		return copy(p, "late"), nil
	case 1:
		h.stage = 2
		close(h.started)
		<-h.release
		return 0, io.EOF
	}
	return 0, io.EOF
}

// A request that lost its lease can still be writing when another resumes the
// upload. The resume must not truncate under it, and must give up when its own
// context ends rather than wait for ever.
func TestFSStore_ResumeWaitsForAnAppendStillWriting(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader([]byte("kept"))); err != nil {
		t.Fatal(err)
	}
	state, err := s.SuspendUpload(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	stale := newHoldOpen()
	done := make(chan error, 1)
	go func() { _, err := s.Append(ctx, id, stale); done <- err }()
	<-stale.started

	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := s.ResumeUpload(short, id, state); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ResumeUpload while an append is writing = %v, want it to wait and give up with its context", err)
	}
	close(stale.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Once the append has ended, the resume cuts the file back to the saved length.
	if err := s.ResumeUpload(ctx, id, state); err != nil {
		t.Fatalf("ResumeUpload after the append ended: %v", err)
	}
	if size, _ := s.StagedSize(ctx, id); size != int64(len("kept")) {
		t.Fatalf("staged size after the resume = %d, want %d", size, len("kept"))
	}
}

// A commit renames the staging file, which keeps its inode: a handle still open
// on it would go on writing into the committed blob. The commit therefore waits
// for any append in this process to end, and a late append finds nothing.
func TestFSStore_CommitNeverRacesAnAppendStillWriting(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	id, err := s.CreateUpload(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader([]byte("verified"))); err != nil {
		t.Fatal(err)
	}

	stale := newHoldOpen()
	done := make(chan error, 1)
	go func() { _, err := s.Append(ctx, id, stale); done <- err }()
	<-stale.started

	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := s.CommitUpload(short, id, digestOf([]byte("verified"))); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CommitUpload while an append is writing = %v, want it to give up with its context", err)
	}
	if _, err := s.Stat(ctx, digestOf([]byte("verified"))); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("a blob was committed under an append still writing: %v", err)
	}
	close(stale.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if err := s.CommitUpload(ctx, id, digestOf([]byte("verifiedlate"))); err != nil {
		t.Fatalf("CommitUpload after the append ended: %v", err)
	}
	if _, err := s.Append(ctx, id, bytes.NewReader([]byte("too late"))); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("Append after the commit = %v, want ErrUploadNotFound", err)
	}
}
