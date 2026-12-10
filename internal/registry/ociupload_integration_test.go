//go:build integration

package registry_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/storage"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/storage/s3store"
	"github.com/spj/sindri/internal/testsupport"
)

const (
	uploadRepo  = "sessions/app"
	uploadActor = "user:alice"
)

type uploadFixture struct {
	t       *testing.T
	db      *db.DB
	reg     *registry.Registry
	storage *memstore.Store
}

func newUploadFixture(t *testing.T) *uploadFixture {
	t.Helper()
	database := testsupport.MigratedDB(t)
	blobs := memstore.New()
	store := cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, "memory")))
	reg := registry.New(database, store, "memory")
	if _, err := reg.EnsureOCIRepository(t.Context(), uploadRepo); err != nil {
		t.Fatalf("EnsureOCIRepository: %v", err)
	}
	return &uploadFixture{t: t, db: database, reg: reg, storage: blobs}
}

func (f *uploadFixture) start() storage.UploadID {
	f.t.Helper()
	id, err := f.reg.StartBlobUpload(f.t.Context(), uploadRepo, uploadActor)
	if err != nil {
		f.t.Fatalf("StartBlobUpload: %v", err)
	}
	return id
}

func (f *uploadFixture) append(id storage.UploadID, data string) int64 {
	f.t.Helper()
	size, err := f.reg.AppendBlobUpload(f.t.Context(), uploadRepo, uploadActor, id, nil, bytes.NewReader([]byte(data)))
	if err != nil {
		f.t.Fatalf("AppendBlobUpload: %v", err)
	}
	return size
}

func (f *uploadFixture) sessions() int {
	f.t.Helper()
	var n int
	if err := f.db.Pool().QueryRow(f.t.Context(), "SELECT count(*) FROM upload_sessions").Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// gate is a body that yields first, then holds the request open until released.
type gate struct {
	first   []byte
	reached chan struct{}
	release chan struct{}
	rest    []byte
	stage   int
	onHold  func()
}

func newGate(first, rest string) *gate {
	return &gate{first: []byte(first), rest: []byte(rest), reached: make(chan struct{}), release: make(chan struct{})}
}

func (g *gate) Read(p []byte) (int, error) {
	switch g.stage {
	case 0:
		g.stage = 1
		return copy(p, g.first), nil
	case 1:
		g.stage = 2
		close(g.reached)
		if g.onHold != nil {
			g.onHold()
		}
		<-g.release
		return copy(p, g.rest), nil
	default:
		return 0, io.EOF
	}
}

func TestOCIUpload_ChunksAcrossRegistriesCommitAndPlace(t *testing.T) {
	f := newUploadFixture(t)
	// A second registry over the same database and blobs: another replica.
	other := registry.New(f.db, cas.New(f.storage.Peer(), cas.WithReserver(db.NewBlobReserver(f.db, "memory"))), "memory")
	payload := []byte("pushed in three chunks, each on a different registry")
	want := sha256Digest(payload)

	id := f.start()
	regs := []*registry.Registry{f.reg, other, f.reg}
	var offset int64
	for i, part := range [][]byte{payload[:10], payload[10:30], payload[30:]} {
		start := offset
		size, err := regs[i].AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, &start, bytes.NewReader(part))
		if err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
		offset += int64(len(part))
		if size != offset {
			t.Fatalf("size after chunk %d = %d, want %d", i, size, offset)
		}
	}
	info, err := other.CommitBlobUploadSession(t.Context(), uploadRepo, uploadActor, id, want, nil)
	if err != nil {
		t.Fatalf("CommitBlobUploadSession: %v", err)
	}
	if info.Digest != want || info.Size != int64(len(payload)) {
		t.Fatalf("committed %s (%d bytes), want %s (%d)", info.Digest, info.Size, want, len(payload))
	}
	if f.sessions() != 0 {
		t.Fatal("the session row outlived its commit")
	}
	if _, rc, err := f.reg.GetBlob(t.Context(), uploadRepo, want); err != nil {
		t.Fatalf("GetBlob: %v", err)
	} else {
		_ = rc.Close()
	}
}

func TestOCIUpload_CommitWithAWrongDigestEndsTheSession(t *testing.T) {
	f := newUploadFixture(t)
	id := f.start()
	f.append(id, "some bytes")
	wrong := sha256Digest([]byte("other bytes"))

	_, err := f.reg.CommitBlobUploadSession(t.Context(), uploadRepo, uploadActor, id, wrong, nil)
	if !errors.Is(err, cas.ErrDigestMismatch) {
		t.Fatalf("commit with a wrong digest = %v, want ErrDigestMismatch", err)
	}
	if f.sessions() != 0 || f.storage.Uploads() != 0 {
		t.Fatalf("a rejected upload left %d sessions and %d staged uploads", f.sessions(), f.storage.Uploads())
	}
	if _, err := f.reg.BlobUploadStatus(t.Context(), uploadRepo, uploadActor, id); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("status after a rejected commit = %v, want not found", err)
	}
}

func TestOCIUpload_ASecondRequestWhileOneIsRunningIsBusyAndSeesTheSize(t *testing.T) {
	f := newUploadFixture(t)
	id := f.start()
	f.append(id, "0123456789")

	g := newGate("abc", "def")
	done := make(chan error, 1)
	go func() {
		_, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, g)
		done <- err
	}()
	<-g.reached

	size, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, bytes.NewReader([]byte("x")))
	if !errors.Is(err, registry.ErrUploadBusy) || size != 10 {
		t.Fatalf("append while another runs = (%d, %v), want (10, ErrUploadBusy)", size, err)
	}
	if _, err := f.reg.CommitBlobUploadSession(t.Context(), uploadRepo, uploadActor, id, model.Digest{}, nil); !errors.Is(err, registry.ErrUploadBusy) {
		t.Fatalf("commit while another runs = %v, want ErrUploadBusy", err)
	}
	if err := f.reg.AbortBlobUpload(t.Context(), uploadRepo, uploadActor, id); !errors.Is(err, registry.ErrUploadBusy) {
		t.Fatalf("abort while another runs = %v, want ErrUploadBusy", err)
	}
	// Status needs no lease: it reports what was saved.
	if got, err := f.reg.BlobUploadStatus(t.Context(), uploadRepo, uploadActor, id); err != nil || got != 10 {
		t.Fatalf("status while another runs = (%d, %v), want (10, nil)", got, err)
	}

	close(g.release)
	if err := <-done; err != nil {
		t.Fatalf("the running append: %v", err)
	}
	if got := f.append(id, "!"); got != 17 {
		t.Fatalf("size after the lease was released = %d, want 17", got)
	}
}

func TestOCIUpload_ALongAppendKeepsItsLease(t *testing.T) {
	f := newUploadFixture(t)
	f.reg.SetUploadLeaseTiming(time.Second, 150*time.Millisecond)
	id := f.start()

	g := newGate("abc", "def")
	done := make(chan error, 1)
	go func() {
		_, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, g)
		done <- err
	}()
	<-g.reached
	// Three leases pass while the body is held open: only renewal keeps it.
	time.Sleep(3 * time.Second)
	if _, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, bytes.NewReader([]byte("x"))); !errors.Is(err, registry.ErrUploadBusy) {
		t.Fatalf("append after the lease's lifetime = %v, want ErrUploadBusy: the lease was not renewed", err)
	}
	close(g.release)
	if err := <-done; err != nil {
		t.Fatalf("the long append: %v", err)
	}
	if got, _ := f.reg.BlobUploadStatus(t.Context(), uploadRepo, uploadActor, id); got != 6 {
		t.Fatalf("size = %d, want 6", got)
	}
}

func TestOCIUpload_ALostLeaseFailsTheSaveAndTheNextRequestResumesFromTheSavedSize(t *testing.T) {
	f := newUploadFixture(t)
	f.reg.SetUploadLeaseTiming(time.Second, 150*time.Millisecond)
	id := f.start()
	f.append(id, "0123456789")

	g := newGate("abc", "def")
	g.onHold = func() {
		// Another replica takes the session over: the token changes under us.
		if _, err := f.db.Pool().Exec(t.Context(), "UPDATE upload_sessions SET lease_token = gen_random_uuid() WHERE id = $1", string(id)); err != nil {
			t.Error(err)
		}
		time.Sleep(600 * time.Millisecond) // a renewal finds the lease gone
	}
	close(g.release)
	_, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, g)
	if !errors.Is(err, registry.ErrUploadBusy) {
		t.Fatalf("append that lost its lease = %v, want ErrUploadBusy", err)
	}

	// The takeover's lease runs out; the session is still at the saved size and
	// what the failed request staged is not part of it.
	time.Sleep(1200 * time.Millisecond)
	if got := f.append(id, "XY"); got != 12 {
		t.Fatalf("size after resuming = %d, want 12", got)
	}
	want := sha256Digest([]byte("0123456789XY"))
	if _, err := f.reg.CommitBlobUploadSession(t.Context(), uploadRepo, uploadActor, id, want, nil); err != nil {
		t.Fatalf("commit after a lost lease: %v", err)
	}
}

func TestOCIUpload_AnotherRepositoryOrActorFindsNothing(t *testing.T) {
	f := newUploadFixture(t)
	if _, err := f.reg.EnsureOCIRepository(t.Context(), "sessions/other"); err != nil {
		t.Fatal(err)
	}
	id := f.start()
	f.append(id, "0123456789")

	tests := []struct {
		name, repo, actor string
	}{
		{"AnotherRepository", "sessions/other", uploadActor},
		{"AnotherActor", uploadRepo, "user:mallory"},
		{"AnUnknownRepository", "sessions/none", uploadActor},
	}
	ctx := t.Context()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := map[string]func() error{
				"Status": func() error { _, err := f.reg.BlobUploadStatus(ctx, tc.repo, tc.actor, id); return err },
				"Append": func() error {
					_, err := f.reg.AppendBlobUpload(ctx, tc.repo, tc.actor, id, nil, bytes.NewReader([]byte("x")))
					return err
				},
				"Commit": func() error {
					_, err := f.reg.CommitBlobUploadSession(ctx, tc.repo, tc.actor, id, model.Digest{}, nil)
					return err
				},
				"Abort": func() error { return f.reg.AbortBlobUpload(ctx, tc.repo, tc.actor, id) },
			}
			for name, call := range calls {
				if err := call(); !errors.Is(err, storage.ErrUploadNotFound) {
					t.Errorf("%s = %v, want the upload to be unknown", name, err)
				}
			}
		})
	}

	// None of it touched the owner's session.
	if got, err := f.reg.BlobUploadStatus(ctx, uploadRepo, uploadActor, id); err != nil || got != 10 {
		t.Fatalf("the owner's session = (%d, %v), want it intact at 10", got, err)
	}
	if got := f.append(id, "!"); got != 11 {
		t.Fatalf("the owner could not continue: size %d", got)
	}
}

func TestOCIUpload_AbortRemovesTheSessionAndItsStagedBytes(t *testing.T) {
	f := newUploadFixture(t)
	id := f.start()
	f.append(id, "bytes")
	if err := f.reg.AbortBlobUpload(t.Context(), uploadRepo, uploadActor, id); err != nil {
		t.Fatalf("AbortBlobUpload: %v", err)
	}
	if f.sessions() != 0 || f.storage.Uploads() != 0 {
		t.Fatalf("abort left %d sessions and %d staged uploads", f.sessions(), f.storage.Uploads())
	}
	if _, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, bytes.NewReader([]byte("x"))); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("append after abort = %v, want not found", err)
	}
}

func TestOCIUpload_ExpirySkipsLeasedSessionsAndAbortsIdleOnes(t *testing.T) {
	f := newUploadFixture(t)
	idle, busy, recent := f.start(), f.start(), f.start()
	f.append(idle, "idle")
	f.append(busy, "busy")
	f.append(recent, "recent")
	if _, err := f.db.Pool().Exec(t.Context(),
		"UPDATE upload_sessions SET last_active_at = now() - interval '2 hours' WHERE id = ANY($1)", []string{string(idle), string(busy)}); err != nil {
		t.Fatal(err)
	}

	g := newGate("x", "y")
	done := make(chan error, 1)
	go func() {
		_, err := f.reg.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, busy, nil, g)
		done <- err
	}()
	<-g.reached

	n, err := f.reg.ExpireUploadSessions(t.Context(), time.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("ExpireUploadSessions = (%d, %v), want (1, nil): only the idle unleased session", n, err)
	}
	if _, err := f.reg.BlobUploadStatus(t.Context(), uploadRepo, uploadActor, idle); !errors.Is(err, storage.ErrUploadNotFound) {
		t.Fatalf("the expired session is still there: %v", err)
	}
	for name, id := range map[string]storage.UploadID{"leased": busy, "recent": recent} {
		if _, err := f.reg.BlobUploadStatus(t.Context(), uploadRepo, uploadActor, id); err != nil {
			t.Fatalf("the %s session was expired: %v", name, err)
		}
	}
	if f.storage.Uploads() != 2 {
		t.Fatalf("staged uploads = %d, want the 2 that were kept", f.storage.Uploads())
	}

	close(g.release)
	if err := <-done; err != nil {
		t.Fatalf("the leased append: %v", err)
	}
}

// Another replica's session is live, however old S3 says its multipart upload
// is. The purge that found it by age alone aborted it.
func TestPurgeUploads_KeepsAnotherReplicasLiveSession(t *testing.T) {
	minio := testsupport.StartMinIO(t)
	database := testsupport.MigratedDB(t)
	replica := func() *registry.Registry {
		blobs, err := s3store.New(t.Context(), minio.Config("purge"))
		if err != nil {
			t.Fatal(err)
		}
		store := cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, "s3")))
		return registry.New(database, store, "s3")
	}
	a, b := replica(), replica()
	if _, err := a.EnsureOCIRepository(t.Context(), uploadRepo); err != nil {
		t.Fatal(err)
	}
	blobs, err := s3store.New(t.Context(), minio.Config("purge"))
	if err != nil {
		t.Fatal(err)
	}

	// A is part way through a push that has opened a multipart upload.
	data := bytes.Repeat([]byte("0123456789abcdef"), 1<<19) // 8 MiB
	id, err := a.StartBlobUpload(t.Context(), uploadRepo, uploadActor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}

	// B's purge runs long after the upload began, as far as S3 can tell.
	future := time.Now().Add(48 * time.Hour)
	live, err := b.LiveUploadIDs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := blobs.PurgeUploads(t.Context(), future, live); err != nil || n != 0 {
		t.Fatalf("PurgeUploads = (%d, %v), want it to leave the live session alone", n, err)
	}
	want := sha256Digest(append(append([]byte(nil), data...), "tail"...))
	if _, err := b.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, id, nil, bytes.NewReader([]byte("tail"))); err != nil {
		t.Fatalf("another replica could not continue the session after the purge: %v", err)
	}
	if _, err := a.CommitBlobUploadSession(t.Context(), uploadRepo, uploadActor, id, want, nil); err != nil {
		t.Fatalf("commit after the purge: %v", err)
	}

	// Once the session is gone from the table, the same purge removes its debris.
	orphan, err := a.StartBlobUpload(t.Context(), uploadRepo, uploadActor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AppendBlobUpload(t.Context(), uploadRepo, uploadActor, orphan, nil, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Pool().Exec(t.Context(), "DELETE FROM upload_sessions"); err != nil {
		t.Fatal(err)
	}
	live, err = b.LiveUploadIDs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := blobs.PurgeUploads(t.Context(), future, live); err != nil || n == 0 {
		t.Fatalf("PurgeUploads = (%d, %v), want it to remove the staged state of a session that no longer exists", n, err)
	}
}

// failingAbort is a store whose aborts of chosen uploads fail.
type failingAbort struct {
	*memstore.Store
	mu   sync.Mutex
	fail map[storage.UploadID]bool
	hits map[storage.UploadID]int
}

func (f *failingAbort) AbortUpload(ctx context.Context, id storage.UploadID) error {
	f.mu.Lock()
	broken := f.fail[id]
	if broken {
		f.hits[id]++
	}
	f.mu.Unlock()
	if broken {
		return errors.New("simulated storage failure")
	}
	return f.Store.AbortUpload(ctx, id)
}

// A session whose abort keeps failing must not stall the expiry of the rest:
// it was once released after a failure, so every pass claimed it first again.
func TestOCIUpload_ExpiryIsNotStalledByASessionThatCannotBeAborted(t *testing.T) {
	database := testsupport.MigratedDB(t)
	blobs := &failingAbort{Store: memstore.New(), fail: map[storage.UploadID]bool{}, hits: map[storage.UploadID]int{}}
	reg := registry.New(database, cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, "memory"))), "memory")
	if _, err := reg.EnsureOCIRepository(t.Context(), uploadRepo); err != nil {
		t.Fatal(err)
	}
	var ids []storage.UploadID
	for range 3 {
		id, err := reg.StartBlobUpload(t.Context(), uploadRepo, uploadActor)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	broken := ids[0]
	blobs.fail[broken] = true
	// The broken one is the longest idle, so it is claimed first.
	if _, err := database.Pool().Exec(t.Context(),
		"UPDATE upload_sessions SET last_active_at = now() - interval '3 hours' WHERE id = $1", string(broken)); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Pool().Exec(t.Context(),
		"UPDATE upload_sessions SET last_active_at = now() - interval '2 hours' WHERE id <> $1", string(broken)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var n int
	var err error
	go func() {
		n, err = reg.ExpireUploadSessions(t.Context(), time.Now().Add(-time.Hour))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("ExpireUploadSessions did not return: it keeps claiming the broken session")
	}
	if err == nil {
		t.Fatal("ExpireUploadSessions reported no error for a session it could not abort")
	}
	if n != 2 {
		t.Fatalf("expired %d sessions, want the 2 that could be aborted", n)
	}
	blobs.mu.Lock()
	defer blobs.mu.Unlock()
	if blobs.hits[broken] != 1 {
		t.Fatalf("the broken session was attempted %d times in one pass, want 1", blobs.hits[broken])
	}
}
