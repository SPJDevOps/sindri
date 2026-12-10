package cas

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
)

// Upload is a blob being written. Bytes go to a staging key and are hashed on
// the way through, so that Commit can compare a digest computed here against
// the digest a client claimed.
//
// There is deliberately no io.Writer on this type. Appending is I/O against a
// remote object store, so it takes a context, and an OCI chunked push appends
// across several requests whose contexts differ.
type Upload struct {
	store    *Store
	id       storage.UploadID
	digester *model.Digester

	// mu serialises the operations on one upload.
	mu   sync.Mutex
	done atomic.Bool
}

// NewUpload opens a staging area for a blob whose digest is not known yet.
//
// The upload belongs to the caller's request: use it, then Commit or Abort it.
// An upload that outlives a request, such as an OCI chunked push, is Suspended
// at the end of each request and Resumed by the next, which may be on another
// server.
func (s *Store) NewUpload(ctx context.Context) (*Upload, error) {
	id, err := s.blobs.CreateUpload(ctx)
	if err != nil {
		return nil, err
	}
	return &Upload{
		store:    s,
		id:       id,
		digester: model.NewDigester(model.AlgorithmSHA256),
	}, nil
}

// UploadState is what a suspended upload needs to continue somewhere else: how
// long it is, the running hash of its bytes, and the backing store's own state.
// The hash state is trusted because the caller keeps it where only the server
// writes; Commit never hashes the staged bytes again.
type UploadState struct {
	Size    int64
	Hash    []byte
	Backend storage.UploadState
}

// Suspend ends this process's work on the upload and returns the state that
// Resume needs. The upload cannot be used afterwards. Everything appended is
// durable in the backing store when it returns.
func (u *Upload) Suspend(ctx context.Context) (UploadState, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done.Load() {
		return UploadState{}, fmt.Errorf("suspending upload %s: %w", u.id, storage.ErrUploadNotFound)
	}
	hash, err := u.digester.MarshalBinary()
	if err != nil {
		return UploadState{}, fmt.Errorf("suspending upload %s: %w", u.id, err)
	}
	// The state is saved as the truth about the bytes, so they must be exactly
	// the ones hashed. A writer that lost its lease and wrote late makes the
	// lengths differ, and its request must not save.
	if err := u.checkStagedLength(ctx, "suspending"); err != nil {
		return UploadState{}, err
	}
	backend, err := u.store.blobs.SuspendUpload(ctx, u.id)
	if err != nil {
		return UploadState{}, fmt.Errorf("suspending upload %s: %w", u.id, err)
	}
	u.done.Store(true)
	return UploadState{Size: u.digester.Size(), Hash: hash, Backend: backend}, nil
}

// Resume reopens an upload from the state Suspend returned. Bytes staged after
// that state was taken are discarded, so a request that failed part way leaves
// no trace. An upload the backing store no longer has is
// storage.ErrUploadNotFound.
func (s *Store) Resume(ctx context.Context, id storage.UploadID, state UploadState) (*Upload, error) {
	if id == "" {
		return nil, storage.ErrUploadNotFound
	}
	digester, err := model.RestoreDigester(model.AlgorithmSHA256, state.Hash, state.Size)
	if err != nil {
		return nil, fmt.Errorf("resuming upload %s: %w: %w", id, storage.ErrUploadCorrupt, err)
	}
	if err := s.blobs.ResumeUpload(ctx, id, state.Backend); err != nil {
		return nil, fmt.Errorf("resuming upload %s: %w", id, err)
	}
	u := &Upload{store: s, id: id, digester: digester}
	if err := u.checkStagedLength(ctx, "resuming"); err != nil {
		return nil, err
	}
	return u, nil
}

// ID is the staging identifier, which a protocol adapter hands to a client so
// that a later request can continue the same upload.
func (u *Upload) ID() storage.UploadID { return u.id }

// Size is how many bytes have been staged so far, and so the offset the next
// Append starts at.
func (u *Upload) Size() int64 { return u.digester.Size() }

// Digest is the digest of the bytes staged so far.
func (u *Upload) Digest() model.Digest { return u.digester.Digest() }

// Append stages everything in r and folds it into the running hash. It returns
// the total number of bytes staged.
func (u *Upload) Append(ctx context.Context, r io.Reader) (int64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done.Load() {
		return 0, fmt.Errorf("appending to upload %s: %w", u.id, storage.ErrUploadNotFound)
	}

	// Hash what the store accepted, not what the caller offered: the tee only
	// sees bytes that made it into r's read, and Append reports what landed.
	// The reader also fails once ctx is done: a request that lost its lease must
	// stop staging bytes at once, not when the copy happens to finish.
	digested := u.digester.Tee(ctxReader{ctx: ctx, r: r})

	staged, err := u.store.blobs.Append(ctx, u.id, digested)
	if err != nil {
		return 0, err
	}
	if staged != u.digester.Size() {
		return 0, fmt.Errorf("appending to upload %s: staged %d bytes but hashed %d", u.id, staged, u.digester.Size())
	}
	return staged, nil
}

// Commit verifies the staged bytes and promotes them to their content
// addressed key.
//
// This is the security boundary the milestone exists for. A mismatch discards
// the staged bytes: a partially uploaded blob committed under its claimed
// digest is corruption every later integrity check would trust. A negative size
// means the caller claimed none.
func (u *Upload) Commit(ctx context.Context, expected model.Digest, size int64) (storage.BlobInfo, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done.Load() {
		return storage.BlobInfo{}, fmt.Errorf("committing upload %s: %w", u.id, storage.ErrUploadNotFound)
	}

	actual := u.digester.Digest()
	actualSize := u.digester.Size()

	// The digest covers what this upload hashed. If the store holds a different
	// length, something else wrote to the staged bytes after they were hashed,
	// such as a request that lost its lease and kept going, and those bytes were
	// never verified: fail closed (security rule 2).
	if err := u.checkStagedLength(ctx, "committing"); err != nil {
		u.abortQuietly(ctx)
		return storage.BlobInfo{}, err
	}

	if size >= 0 && actualSize != size {
		u.abortQuietly(ctx)
		return storage.BlobInfo{}, fmt.Errorf("committing upload %s: %w: received %d bytes, client claimed %d",
			u.id, ErrSizeMismatch, actualSize, size)
	}
	if expected.Valid() && expected != actual {
		u.abortQuietly(ctx)
		return storage.BlobInfo{}, fmt.Errorf("committing upload %s: %w: received %s, client claimed %s",
			u.id, ErrDigestMismatch, actual, expected)
	}

	// The digest is verified, so the intent may now create the row. It must
	// land before the bytes reach their content addressed key (ADR 19).
	if err := u.store.reserve(ctx, actual, actualSize); err != nil {
		u.abortQuietly(ctx)
		return storage.BlobInfo{}, err
	}
	if err := u.store.blobs.CommitUpload(ctx, u.id, actual); err != nil {
		u.abortQuietly(ctx)
		return storage.BlobInfo{}, err
	}
	u.done.Store(true)

	return storage.BlobInfo{Digest: actual, Size: actualSize}, nil
}

// Abort discards the staged bytes. Aborting twice is not an error.
func (u *Upload) Abort(ctx context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.done.Load() {
		return nil
	}
	u.done.Store(true)
	return u.store.blobs.AbortUpload(ctx, u.id)
}

// abortQuietly discards staged bytes on a path that is already returning an
// error, where the abort's own failure must not replace it. The context is
// detached because the request's context is often already cancelled by the
// time an upload fails, and leaked staging objects are what fills a disk.
func (u *Upload) abortQuietly(ctx context.Context) {
	u.done.Store(true)
	_ = u.store.blobs.AbortUpload(context.WithoutCancel(ctx), u.id)
}

// ctxReader fails reads once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, fmt.Errorf("reading upload body: %w", context.Cause(c.ctx))
	}
	return c.r.Read(p)
}

// checkStagedLength compares the length the store holds with the length this
// upload hashed, for the stores that can report it.
func (u *Upload) checkStagedLength(ctx context.Context, doing string) error {
	sizer, ok := u.store.blobs.(storage.UploadSizer)
	if !ok {
		return nil
	}
	staged, err := sizer.StagedSize(ctx, u.id)
	if err != nil {
		return fmt.Errorf("%s upload %s: %w", doing, u.id, err)
	}
	if staged != u.digester.Size() {
		return fmt.Errorf("%s upload %s: %w: %d bytes staged but %d hashed",
			doing, u.id, ErrStagedBytesChanged, staged, u.digester.Size())
	}
	return nil
}
