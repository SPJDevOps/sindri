package registry

// Hosted Hugging Face upload, the registry half (ADR 37 decisions 7 and 9): the
// keys that sign upload URLs, the staging of verified bytes, and creating or
// removing a repository id. The adapter decides who may do what; this file
// stores bytes and rows the way the invariants need.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
)

const (
	// HFMaxURLLifetime is the longest a signed upload URL can live. The adapter
	// scales a URL's life with the object's size and never past this.
	HFMaxURLLifetime = 7 * 24 * time.Hour
	// HFKeyOverlap is how long a superseded signing key stays valid: longer than
	// any URL signed with it can live, so rotating never fails an upload in
	// flight.
	HFKeyOverlap = HFMaxURLLifetime + 24*time.Hour
	// HFKeyRotateEvery is the interval of the worker's rotation schedule.
	HFKeyRotateEvery = 30 * 24 * time.Hour
	// HFKeyRotateAfter is the age a key must reach before a scheduled run replaces
	// it. It is a little under the interval, so a run that comes a moment early is
	// not skipped for a whole interval.
	HFKeyRotateAfter = 25 * 24 * time.Hour
	// HFStagedBlobTTL is how long a verified upload waits for its commit.
	HFStagedBlobTTL = 24 * time.Hour

	hfSigningKeyBytes = 32
)

var (
	// ErrHFNotStaged means a commit or completion needs bytes that this actor did
	// not stage for this repository, or whose staging expired or whose blob the
	// collector took. The client uploads them again.
	ErrHFNotStaged = errors.New("upload is not staged for this repository")

	// ErrHFPartsMismatch means a completion named parts that are not the ones
	// stored: a missing part, an extra one, or an etag that is not the part's.
	ErrHFPartsMismatch = errors.New("parts do not match the stored parts")

	// ErrXorbHashMismatch means the xorb's bytes are valid but hash (by the Xet
	// rule) to something other than the hash the upload claimed. Nothing is
	// staged.
	ErrXorbHashMismatch = errors.New("xorb does not hash to the claimed hash")

	// ErrStagingStorage means the blob store failed while a xorb was being
	// stored. It is the server's fault, never the client's, and it wraps the
	// store's own error too, whatever that error is (even io.ErrUnexpectedEOF).
	ErrStagingStorage = errors.New("storing the xorb failed")
)

// HFSigningKey is one key that signs or verifies upload URLs.
type HFSigningKey struct {
	ID        string
	Secret    []byte
	CreatedAt time.Time
}

// HFSigningKeys returns every key verification accepts, the one that signs
// first. It creates the first key when there is none, under a lock, so replicas
// starting together agree on it.
func (r *Registry) HFSigningKeys(ctx context.Context) ([]HFSigningKey, error) {
	keys, err := r.listHFSigningKeys(ctx, r.q)
	if err != nil || len(keys) > 0 {
		return keys, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning signing key creation: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	if err := q.LockHFSigningKeys(ctx); err != nil {
		return nil, fmt.Errorf("locking the signing keys: %w", err)
	}
	// Another replica may have created it while this one waited for the lock.
	if keys, err = r.listHFSigningKeys(ctx, q); err != nil || len(keys) > 0 {
		return keys, err
	}
	if err := insertHFSigningKey(ctx, q); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing the first signing key: %w", err)
	}
	return r.listHFSigningKeys(ctx, r.q)
}

func (r *Registry) listHFSigningKeys(ctx context.Context, q *db.Queries) ([]HFSigningKey, error) {
	rows, err := q.ListHFSigningKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing signing keys: %w", err)
	}
	out := make([]HFSigningKey, len(rows))
	for i, row := range rows {
		out[i] = HFSigningKey{ID: row.ID, Secret: row.Secret, CreatedAt: row.CreatedAt}
	}
	return out, nil
}

func insertHFSigningKey(ctx context.Context, q *db.Queries) error {
	secret := make([]byte, hfSigningKeyBytes)
	id := make([]byte, 6)
	if _, err := rand.Read(secret); err != nil {
		return fmt.Errorf("generating a signing key: %w", err)
	}
	if _, err := rand.Read(id); err != nil {
		return fmt.Errorf("generating a signing key id: %w", err)
	}
	if err := q.InsertHFSigningKey(ctx, db.InsertHFSigningKeyParams{ID: hex.EncodeToString(id), Secret: secret}); err != nil {
		return fmt.Errorf("storing a signing key: %w", err)
	}
	return nil
}

// HFRotation is what a rotation did.
type HFRotation struct {
	// KeyID is the key that signs now.
	KeyID string
	// Rotated says a new key was made. A scheduled run that finds the current key
	// young leaves it, and says so.
	Rotated bool
	// Removed counts the superseded keys whose overlap had passed.
	Removed int64
	// Keys is how many keys verification accepts afterwards.
	Keys int
}

// RotateHFSigningKey adds a key and makes it current, and removes keys that were
// superseded longer ago than HFKeyOverlap. With force false it does nothing
// unless the current key is at least minAge old, which is how the worker's
// schedule asks; an administrator forces. The overlap is what keeps a URL signed
// with the previous key valid until it expires (ADR 37 decision 7).
func (r *Registry) RotateHFSigningKey(ctx context.Context, force bool, minAge time.Duration) (HFRotation, error) {
	return r.rotateHFSigningKey(ctx, force, minAge, false)
}

// RevokeAndRotateHFSigningKey is a forced rotation that also deletes every
// earlier key at once, for a key that leaked: URLs signed with any of them stop
// verifying, and the uploads that held them start again.
func (r *Registry) RevokeAndRotateHFSigningKey(ctx context.Context) (HFRotation, error) {
	return r.rotateHFSigningKey(ctx, true, 0, true)
}

func (r *Registry) rotateHFSigningKey(ctx context.Context, force bool, minAge time.Duration, revoke bool) (HFRotation, error) {
	if _, err := r.HFSigningKeys(ctx); err != nil {
		return HFRotation{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return HFRotation{}, fmt.Errorf("beginning rotation: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	if err := q.LockHFSigningKeys(ctx); err != nil {
		return HFRotation{}, fmt.Errorf("locking the signing keys: %w", err)
	}
	keys, err := r.listHFSigningKeys(ctx, q)
	if err != nil {
		return HFRotation{}, err
	}
	rotated := force || len(keys) == 0 || time.Since(keys[0].CreatedAt) >= minAge
	if rotated {
		if err := insertHFSigningKey(ctx, q); err != nil {
			return HFRotation{}, err
		}
	}
	removed, err := q.DeleteSupersededHFSigningKeys(ctx, int64(HFKeyOverlap/time.Second))
	if err != nil {
		return HFRotation{}, fmt.Errorf("removing superseded signing keys: %w", err)
	}
	if revoke {
		newest, err := r.listHFSigningKeys(ctx, q)
		if err != nil {
			return HFRotation{}, err
		}
		gone, err := q.DeleteOtherHFSigningKeys(ctx, newest[0].ID)
		if err != nil {
			return HFRotation{}, fmt.Errorf("revoking earlier signing keys: %w", err)
		}
		removed += gone
	}
	if keys, err = r.listHFSigningKeys(ctx, q); err != nil {
		return HFRotation{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return HFRotation{}, fmt.Errorf("committing rotation: %w", err)
	}
	return HFRotation{KeyID: keys[0].ID, Rotated: rotated, Removed: removed, Keys: len(keys)}, nil
}

// hostedHFRepo returns a hosted Hugging Face repository, or ErrNotFound,
// ErrWrongProtocol, or ErrReadOnly for a proxy or a virtual one.
func (r *Registry) hostedHFRepo(ctx context.Context, name string) (db.Repository, error) {
	repo, err := r.requireHFRepo(ctx, r.q, name)
	if err != nil {
		return db.Repository{}, err
	}
	if repo.Type != string(model.RepoTypeHosted) {
		return db.Repository{}, fmt.Errorf("%w: %s is %s", ErrReadOnly, name, repo.Type)
	}
	return repo, nil
}

// StageHFBlobParams describes one object arriving by a single PUT.
type StageHFBlobParams struct {
	Repo  string
	Actor string
	// Oid and Size are what the signed URL was minted for. The bytes must hash to
	// Oid and be Size long.
	Oid  model.Digest
	Size int64
	Body io.Reader
	// Expires is when the staging lapses if no commit consumes it.
	Expires time.Time
}

// HFFileRange is one term of a rebuilt file: chunks [ChunkStart, ChunkEnd) of a
// xorb, which begin at FileOffset in the file.
type HFFileRange struct {
	XorbHash   string
	ChunkStart uint32
	ChunkEnd   uint32
	FileOffset int64
}

func insertHFRanges(ctx context.Context, q *db.Queries, repoID uuid.UUID, actor string, blob model.Digest, ranges []HFFileRange) error {
	if len(ranges) == 0 {
		return nil
	}
	p := db.InsertHFStagedBlobRangesParams{RepoID: repoID, Actor: actor, BlobDigest: blob.String()}
	for _, g := range ranges {
		p.XorbHashes = append(p.XorbHashes, g.XorbHash)
		p.ChunkStarts = append(p.ChunkStarts, int32(g.ChunkStart)) //nolint:gosec // G115: a chunk index is bounded by the xorb's chunk cap
		p.ChunkEnds = append(p.ChunkEnds, int32(g.ChunkEnd))       //nolint:gosec // G115: as above
		p.FileOffsets = append(p.FileOffsets, g.FileOffset)
	}
	if err := q.InsertHFStagedBlobRanges(ctx, p); err != nil {
		return fmt.Errorf("recording the ranges of %s: %w", blob, err)
	}
	return nil
}

// StageHFBlob streams the object through the CAS, hashing it, and records a
// staged blob for (repository, actor). It never trusts the oid: the bytes are
// hashed even when a blob of that digest already exists, because a caller who
// only knew the oid must not get it staged by sending anything else. A mismatch
// is cas.ErrDigestMismatch or cas.ErrSizeMismatch and stores nothing under the
// claimed digest. Staging places nothing: only an authorized commit does (I2).
func (r *Registry) StageHFBlob(ctx context.Context, p StageHFBlobParams) error {
	repo, err := r.hostedHFRepo(ctx, p.Repo)
	if err != nil {
		return err
	}
	info, err := r.putVerified(ctx, p.Body, p.Oid, p.Size)
	if err != nil {
		return err
	}
	return r.stageHFRow(ctx, r.q, repo, p.Actor, info, p.Expires)
}

// putVerified appends body to a staged upload and commits it only if it is
// size bytes hashing to expected (a zero expected is only a size check).
func (r *Registry) putVerified(ctx context.Context, body io.Reader, expected model.Digest, size int64) (storage.BlobInfo, error) {
	up, err := r.cas.NewUpload(storage.WithSizeHint(ctx, size))
	if err != nil {
		return storage.BlobInfo{}, fmt.Errorf("opening a staged upload: %w", err)
	}
	// One byte more than claimed, so a body that is too long fails the size check
	// and not just a read that stops early.
	if _, err := up.Append(ctx, io.LimitReader(body, size+1)); err != nil {
		_ = up.Abort(context.WithoutCancel(ctx))
		return storage.BlobInfo{}, fmt.Errorf("staging bytes: %w", err)
	}
	info, err := up.Commit(ctx, expected, size)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	return info, nil
}

func (r *Registry) stageHFRow(ctx context.Context, q *db.Queries, repo db.Repository, actor string, info storage.BlobInfo, expires time.Time) error {
	if err := q.UpsertHFStagedBlob(ctx, db.UpsertHFStagedBlobParams{
		RepoID: repo.ID, BlobDigest: info.Digest.String(), Size: info.Size, Actor: actor, ExpiresAt: expires,
	}); err != nil {
		return fmt.Errorf("recording the staged blob %s: %w", info.Digest, err)
	}
	return nil
}

// StageHFPartParams describes one part of a multipart upload.
type StageHFPartParams struct {
	Repo   string
	Actor  string
	Oid    model.Digest
	Number int
	// Size is the length this part must have, which the adapter derives from the
	// signed size and the chunk size.
	Size    int64
	Body    io.Reader
	Expires time.Time
}

// StageHFPart stores one part as a blob of its own, recorded under the staging
// scope (repository and actor), the oid and the part number, and returns the
// part's digest, which is its etag. It is a separate object so a completion on
// any replica finds it (ADR 37 decision 9). The row, not the blob, is what keeps
// it from the collector until the upload completes or expires.
func (r *Registry) StageHFPart(ctx context.Context, p StageHFPartParams) (model.Digest, error) {
	repo, err := r.hostedHFRepo(ctx, p.Repo)
	if err != nil {
		return model.Digest{}, err
	}
	info, err := r.putVerified(ctx, p.Body, model.Digest{}, p.Size)
	if err != nil {
		return model.Digest{}, err
	}
	if err := r.q.UpsertHFStagedPart(ctx, db.UpsertHFStagedPartParams{
		RepoID: repo.ID, Actor: p.Actor, Oid: p.Oid.String(), PartNumber: int32(p.Number), //nolint:gosec // G115: the adapter bounds the part number by the S3 limit of 10000
		BlobDigest: info.Digest.String(), Size: info.Size, ExpiresAt: p.Expires,
	}); err != nil {
		return model.Digest{}, fmt.Errorf("recording part %d of %s: %w", p.Number, p.Oid, err)
	}
	return info.Digest, nil
}

// HFPartRef is a part as a completion names it.
type HFPartRef struct {
	Number int
	ETag   string
}

// CompleteHFUploadParams describes a completion.
type CompleteHFUploadParams struct {
	Repo  string
	Actor string
	Oid   model.Digest
	Size  int64
	// Parts is what the client sent, and WantParts how many there must be.
	Parts     []HFPartRef
	WantParts int
	// Expires is when the staged blob lapses if no commit consumes it.
	Expires time.Time
}

// CompleteHFUpload checks the named parts against the stored ones, then reads
// them in order through the CAS, hashing the whole, and refuses unless the
// sha256 is the oid and the length the size. Only then is the object a blob and
// a staged blob recorded. The parts' rows are deleted; their blobs are the
// garbage collector's. It reads the data a second time, which is what lets a
// part arrive on one replica and the completion on another.
func (r *Registry) CompleteHFUpload(ctx context.Context, p CompleteHFUploadParams) error {
	repo, err := r.hostedHFRepo(ctx, p.Repo)
	if err != nil {
		return err
	}
	// One completion of an object at a time. A client whose proxy gave up on the
	// first retries, waits here for it, and then finds the object staged below.
	unlock, err := r.lockCompletion(ctx, repo.ID.String()+"/"+p.Actor+"/"+p.Oid.String())
	if err != nil {
		return err
	}
	defer unlock()
	stored, err := r.q.ListHFStagedParts(ctx, db.ListHFStagedPartsParams{RepoID: repo.ID, Actor: p.Actor, Oid: p.Oid.String()})
	if err != nil {
		return fmt.Errorf("listing the parts of %s: %w", p.Oid, err)
	}
	if len(stored) == 0 {
		// A completion sent again after its answer was lost: the parts are gone
		// because the first one finished, and the object is staged.
		if size, err := r.q.GetHFStagedBlob(ctx, db.GetHFStagedBlobParams{RepoID: repo.ID, BlobDigest: p.Oid.String(), Actor: p.Actor}); err == nil && size == p.Size {
			return nil
		}
	}
	if len(p.Parts) != p.WantParts || len(stored) != p.WantParts {
		return fmt.Errorf("%w: %d parts named, %d stored, %d expected", ErrHFPartsMismatch, len(p.Parts), len(stored), p.WantParts)
	}
	digests := make([]model.Digest, len(stored))
	var total int64
	for i, part := range stored {
		if int(part.PartNumber) != i+1 || p.Parts[i].Number != i+1 {
			return fmt.Errorf("%w: parts are not numbered 1 to %d", ErrHFPartsMismatch, p.WantParts)
		}
		d, err := model.ParseDigest(part.BlobDigest)
		if err != nil {
			return fmt.Errorf("stored part digest %q: %w", part.BlobDigest, err)
		}
		if got := strings.Trim(p.Parts[i].ETag, `"`); got != d.Hex() && got != d.String() {
			return fmt.Errorf("%w: part %d has another etag than the one it was given", ErrHFPartsMismatch, i+1)
		}
		digests[i] = d
		total += part.Size
		// The write intent, before the bytes are relied on (ADR 19). A part whose
		// blob row is gone was collected: the client uploads again.
		n, err := r.q.TouchBlob(ctx, d.String())
		if err != nil {
			return fmt.Errorf("touching part %d: %w", i+1, err)
		}
		if n == 0 {
			return fmt.Errorf("%w: part %d is gone", ErrHFNotStaged, i+1)
		}
	}
	if total != p.Size {
		return fmt.Errorf("%w: the parts hold %d bytes, not %d", cas.ErrSizeMismatch, total, p.Size)
	}

	reader := &partsReader{ctx: ctx, cas: r.cas, digests: digests}
	defer reader.close()
	info, err := r.putVerified(ctx, reader, p.Oid, p.Size)
	if err != nil {
		if errors.Is(err, cas.ErrDigestMismatch) || errors.Is(err, cas.ErrSizeMismatch) {
			// The parts cannot make this object: drop them so the collector can
			// reclaim their bytes, and the client starts again.
			_ = r.q.DeleteHFStagedParts(context.WithoutCancel(ctx), db.DeleteHFStagedPartsParams{RepoID: repo.ID, Actor: p.Actor, Oid: p.Oid.String()})
		}
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("%w: a part is gone", ErrHFNotStaged)
		}
		return err
	}
	if err := r.stageHFRow(ctx, r.q, repo, p.Actor, info, p.Expires); err != nil {
		return err
	}
	if err := r.q.DeleteHFStagedParts(ctx, db.DeleteHFStagedPartsParams{RepoID: repo.ID, Actor: p.Actor, Oid: p.Oid.String()}); err != nil {
		return fmt.Errorf("removing the parts of %s: %w", p.Oid, err)
	}
	return nil
}

// lockCompletion takes a session advisory lock for key, on a connection held
// until the returned function runs.
func (r *Registry) lockCompletion(ctx context.Context, key string) (func(), error) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquiring a connection for the completion lock: %w", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		conn.Release()
		return nil, fmt.Errorf("locking the completion: %w", err)
	}
	return func() {
		// A cancelled context must not leave the lock held on a pooled connection.
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
			conn.Conn().Close(context.WithoutCancel(ctx)) //nolint:errcheck // the lock dies with the connection
		}
		conn.Release()
	}, nil
}

// partsReader reads stored parts back to back.
type partsReader struct {
	ctx     context.Context //nolint:containedctx // an io.Reader has no context argument; this one lives for one completion
	cas     *cas.Store
	digests []model.Digest
	cur     io.ReadCloser
}

func (p *partsReader) Read(b []byte) (int, error) {
	for {
		if p.cur == nil {
			if len(p.digests) == 0 {
				return 0, io.EOF
			}
			rc, err := p.cas.Get(p.ctx, p.digests[0])
			if err != nil {
				return 0, fmt.Errorf("reading part %s: %w", p.digests[0], err)
			}
			p.cur, p.digests = rc, p.digests[1:]
		}
		n, err := p.cur.Read(b)
		if errors.Is(err, io.EOF) {
			_ = p.cur.Close()
			p.cur = nil
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

func (p *partsReader) close() {
	if p.cur != nil {
		_ = p.cur.Close()
	}
}

// HFBlobStaged reports whether this actor staged the blob for this repository,
// unexpired, and its size. It is half of the rule that lets a commit name an
// lfsFile (ADR 37 decision 9): the other half is a placement the caller can read.
func (r *Registry) HFBlobStaged(ctx context.Context, repoName, actor string, digest model.Digest) (size int64, staged bool, err error) {
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return 0, false, err
	}
	size, err = r.q.GetHFStagedBlob(ctx, db.GetHFStagedBlobParams{RepoID: repo.ID, BlobDigest: digest.String(), Actor: actor})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("reading the staged blob %s: %w", digest, err)
	}
	return size, true, nil
}

// HFBlobsStaged is HFBlobStaged for several digests in one query: the size of
// each that this actor staged for this repository, unexpired.
func (r *Registry) HFBlobsStaged(ctx context.Context, repoName, actor string, digests []model.Digest) (map[model.Digest]int64, error) {
	out := map[model.Digest]int64{}
	if len(digests) == 0 {
		return out, nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return nil, err
	}
	ds := make([]string, len(digests))
	for i, d := range digests {
		ds[i] = d.String()
	}
	rows, err := r.q.ListHFStagedBlobs(ctx, db.ListHFStagedBlobsParams{RepoID: repo.ID, Actor: actor, Digests: ds})
	if err != nil {
		return nil, fmt.Errorf("reading staged blobs: %w", err)
	}
	for _, row := range rows {
		d, err := model.ParseDigest(row.BlobDigest)
		if err != nil {
			return nil, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
		}
		out[d] = row.Size
	}
	return out, nil
}

// BlobSize is the recorded size of a blob, and whether a row exists. It says
// nothing about placement: a caller must already hold the right to use the blob.
func (r *Registry) BlobSize(ctx context.Context, digest model.Digest) (int64, bool, error) {
	size, err := r.q.GetBlobSize(ctx, digest.String())
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("reading the size of %s: %w", digest, err)
	}
	return size, true, nil
}

// ConsumeHFStaged removes the staging rows a commit has placed. The files rows
// root the blobs now. In the same transaction it releases the xorbs those
// blobs were rebuilt from, unless another staged blob of the scope still links
// one or a shard still leases it. The xorb rows go first, while the links that
// name them exist; deleting the staged blobs then drops the links by cascade.
func (r *Registry) ConsumeHFStaged(ctx context.Context, repoName, actor string, digests []model.Digest) error {
	if len(digests) == 0 {
		return nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return err
	}
	ds := make([]string, len(digests))
	for i, d := range digests {
		ds[i] = d.String()
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning to consume staged uploads: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	// Keep what the consumed files learned before any row goes: where each term
	// of a file landed, and the chunk list of each xorb a term names that is
	// still staged in this scope. A later upload that names those xorbs is
	// rebuilt from the placed file. A range whose xorb row is already gone and
	// that has no kept chunk list is useless: the lookup omits it, and it stays
	// until its blob is unplaced, when the purge removes it.
	if err := q.PromoteHFStagedBlobRanges(ctx, db.PromoteHFStagedBlobRangesParams{RepoID: repo.ID, Actor: actor, Digests: ds, MaxPerXorb: maxPromotedRangesPerXorb}); err != nil {
		return fmt.Errorf("promoting the ranges of consumed blobs: %w", err)
	}
	if err := q.CopyHFStagedXorbChunks(ctx, db.CopyHFStagedXorbChunksParams{RepoID: repo.ID, Actor: actor, Digests: ds}); err != nil {
		return fmt.Errorf("keeping the chunk lists of consumed xorbs: %w", err)
	}
	// Lock the xorbs, then decide about leases in a separate statement. A lease
	// that committed before the locks is visible to the second statement's fresh
	// snapshot; one that comes later waits on the row lock until this transaction
	// ends and then finds the row gone. Folding both into one DELETE would let a
	// lease committed while it waits go unseen (READ COMMITTED re-checks the row,
	// not subqueries on other tables), and the cascade would drop the lease.
	hashes, err := q.LockConsumedHFStagedXorbs(ctx, db.LockConsumedHFStagedXorbsParams{RepoID: repo.ID, Actor: actor, Digests: ds})
	if err != nil {
		return fmt.Errorf("locking consumed staged xorbs: %w", err)
	}
	if len(hashes) > 0 {
		if err := q.DeleteLockedHFStagedXorbs(ctx, db.DeleteLockedHFStagedXorbsParams{RepoID: repo.ID, Actor: actor, Hashes: hashes}); err != nil {
			return fmt.Errorf("consuming staged xorbs: %w", err)
		}
	}
	if err := q.DeleteHFStagedBlobs(ctx, db.DeleteHFStagedBlobsParams{RepoID: repo.ID, Actor: actor, Digests: ds}); err != nil {
		return fmt.Errorf("consuming staged blobs: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing the consumption of staged uploads: %w", err)
	}
	return nil
}

// HFXorbIndex is what a verified xorb yielded: its Xet hash, the length of its
// chunks once decompressed, how many chunks it holds, and the compact chunk
// index a later commit needs. The registry stores it and never interprets it, so
// it imports no protocol package: the adapter's callback builds it.
type HFXorbIndex struct {
	Hash             string
	UncompressedSize int64
	ChunkCount       int
	Index            []byte
}

// StageHFXorbParams describes one xorb arriving by a single upload.
type StageHFXorbParams struct {
	Repo  string
	Actor string
	// XorbHash is the Xet hash the upload names. Size is the length of the body.
	XorbHash string
	Size     int64
	Body     io.Reader
	// Expires is when the staging lapses if no commit consumes it.
	Expires time.Time
	// Verify reads the whole body, checks it is a well-formed xorb, and returns
	// what it learned. It sees exactly the bytes that are stored.
	Verify func(io.Reader) (HFXorbIndex, error)
}

// StageHFXorb stores a xorb's raw bytes as a blob through the CAS and records it
// for (repository, actor) under its Xet hash. Verify reads the body while the
// same bytes stream into the CAS, so nothing is buffered, and the xorb is
// staged only if Verify accepts it and names XorbHash. It reports whether this
// call inserted the row: a xorb already staged in this scope has its expiry
// extended, its body is not read, and the first bytes are kept. Staging places
// nothing: only an authorized commit does (I2).
func (r *Registry) StageHFXorb(ctx context.Context, p StageHFXorbParams) (inserted bool, err error) {
	if p.XorbHash == "" || p.Size <= 0 || p.Verify == nil {
		return false, fmt.Errorf("%w: a xorb needs a hash, a size, and a verifier", ErrInvalidInput)
	}
	repo, err := r.hostedHFRepo(ctx, p.Repo)
	if err != nil {
		return false, err
	}
	existed, err := r.q.TouchHFStagedXorb(ctx, db.TouchHFStagedXorbParams{RepoID: repo.ID, Actor: p.Actor, XorbHash: p.XorbHash, ExpiresAt: p.Expires})
	if err != nil {
		return false, fmt.Errorf("touching the staged xorb %s: %w", p.XorbHash, err)
	}
	if existed {
		return false, nil
	}

	idx, info, err := r.streamXorb(ctx, p)
	if err != nil {
		return false, err
	}
	return r.recordHFXorb(ctx, repo.ID, p, idx, info)
}

// recordHFXorb writes the row in one transaction that first locks any existing
// row of the scope. A row that lapsed after the touch above is replaced by the
// new bytes, which counts as an insert; a live one, which a concurrent upload
// made, keeps its bytes and reports false. The first bytes win either way and
// the loser's blob is ordinary garbage.
func (r *Registry) recordHFXorb(ctx context.Context, repoID uuid.UUID, p StageHFXorbParams, idx HFXorbIndex, info storage.BlobInfo) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning to record xorb %s: %w", p.XorbHash, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	replacedLapsed, err := q.LockHFStagedXorb(ctx, db.LockHFStagedXorbParams{RepoID: repoID, Actor: p.Actor, XorbHash: p.XorbHash})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("locking the staged xorb %s: %w", p.XorbHash, err)
	}
	inserted, err := q.UpsertHFStagedXorb(ctx, db.UpsertHFStagedXorbParams{
		RepoID: repoID, Actor: p.Actor, XorbHash: p.XorbHash, BlobDigest: info.Digest.String(), Size: info.Size,
		UncompressedSize: idx.UncompressedSize, ChunkCount: int32(idx.ChunkCount), //nolint:gosec // G115: a xorb holds far fewer chunks than an int32 counts
		ChunkIndex: idx.Index, ExpiresAt: p.Expires,
	})
	if err != nil {
		return false, fmt.Errorf("recording the staged xorb %s: %w", p.XorbHash, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing the staged xorb %s: %w", p.XorbHash, err)
	}
	return inserted || replacedLapsed, nil
}

// streamXorb tees the body into a CAS upload and the verifier at once. The
// upload's Append runs in a goroutine fed by a pipe; every path joins it.
func (r *Registry) streamXorb(ctx context.Context, p StageHFXorbParams) (HFXorbIndex, storage.BlobInfo, error) {
	up, err := r.cas.NewUpload(storage.WithSizeHint(ctx, p.Size))
	if err != nil {
		return HFXorbIndex{}, storage.BlobInfo{}, fmt.Errorf("opening a staged upload: %w", err)
	}
	pr, pw := io.Pipe()
	appended := make(chan error, 1)
	// closing is set just before the verifier's outcome is sent down the pipe, so
	// an Append error seen with it unset came from the store, not from verr.
	var closing atomic.Bool
	var appendFirst bool
	go func() {
		_, err := up.Append(ctx, pr)
		appendFirst = err != nil && !closing.Load()
		// Whatever ended Append, a verifier still writing must not block.
		_ = pr.CloseWithError(err)
		appended <- err
	}()

	// One byte more than claimed, so a body that is too long fails the size
	// check and not just a read that stops early.
	tee := io.TeeReader(io.LimitReader(p.Body, p.Size+1), pw)
	idx, verr := p.Verify(tee)
	var leftover int64
	if verr == nil {
		// Bytes the verifier did not read are not a xorb of the claimed size.
		leftover, verr = io.Copy(io.Discard, tee)
	}
	closing.Store(true)
	_ = pw.CloseWithError(verr)
	appendErr := <-appended // also orders the write of appendFirst before the read below
	// Append fails with verr when the pipe closes on it, so that is a content
	// fault. Any other Append error is the store's, and it wins even when it made
	// the verifier fail too.
	storageFault := appendErr != nil && (appendFirst || verr == nil || !errors.Is(appendErr, verr))
	fail := func(err error) (HFXorbIndex, storage.BlobInfo, error) {
		_ = up.Abort(context.WithoutCancel(ctx))
		return HFXorbIndex{}, storage.BlobInfo{}, err
	}
	switch {
	case storageFault:
		return fail(fmt.Errorf("%w: staging xorb %s: %w", ErrStagingStorage, p.XorbHash, appendErr))
	case verr != nil:
		return fail(fmt.Errorf("verifying xorb %s: %w", p.XorbHash, verr))
	case leftover > 0:
		return fail(fmt.Errorf("%w: the verifier left %d bytes of xorb %s unread", cas.ErrSizeMismatch, leftover, p.XorbHash))
	case up.Size() != p.Size:
		return fail(fmt.Errorf("%w: received %d bytes of xorb %s, claimed %d", cas.ErrSizeMismatch, up.Size(), p.XorbHash, p.Size))
	case idx.Hash != p.XorbHash:
		return fail(fmt.Errorf("%w: %s, not %s", ErrXorbHashMismatch, idx.Hash, p.XorbHash))
	}
	info, err := up.Commit(ctx, model.Digest{}, p.Size)
	if err != nil {
		if errors.Is(err, cas.ErrSizeMismatch) || errors.Is(err, cas.ErrDigestMismatch) {
			return HFXorbIndex{}, storage.BlobInfo{}, fmt.Errorf("committing xorb %s: %w", p.XorbHash, err)
		}
		return HFXorbIndex{}, storage.BlobInfo{}, fmt.Errorf("%w: committing xorb %s: %w", ErrStagingStorage, p.XorbHash, err)
	}
	return idx, info, nil
}

// HFStagedXorb is a staged xorb as a commit reads it back.
type HFStagedXorb struct {
	BlobDigest       model.Digest
	Size             int64
	UncompressedSize int64
	ChunkCount       int
	Index            []byte
}

// HFXorbsStaged returns, for each hash this actor staged for this repository
// and that has not expired, the blob and what verification learned. A hash
// absent from the map is not staged.
func (r *Registry) HFXorbsStaged(ctx context.Context, repoName, actor string, hashes []string) (map[string]HFStagedXorb, error) {
	out := map[string]HFStagedXorb{}
	if len(hashes) == 0 {
		return out, nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.ListHFStagedXorbs(ctx, db.ListHFStagedXorbsParams{RepoID: repo.ID, Actor: actor, Hashes: hashes})
	if err != nil {
		return nil, fmt.Errorf("reading staged xorbs: %w", err)
	}
	for _, row := range rows {
		d, err := model.ParseDigest(row.BlobDigest)
		if err != nil {
			return nil, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
		}
		out[row.XorbHash] = HFStagedXorb{BlobDigest: d, Size: row.Size, UncompressedSize: row.UncompressedSize, ChunkCount: int(row.ChunkCount), Index: row.ChunkIndex}
	}
	return out, nil
}

// HFXorbChunkCounts returns the chunk count of each of these xorbs that this
// actor staged for this repository and that has not expired. It reads no index,
// so a caller can bound the work of leasing them first. A hash absent from the
// map is not staged.
func (r *Registry) HFXorbChunkCounts(ctx context.Context, repoName, actor string, hashes []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(hashes) == 0 {
		return out, nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.ListHFStagedXorbChunkCounts(ctx, db.ListHFStagedXorbChunkCountsParams{RepoID: repo.ID, Actor: actor, Hashes: hashes})
	if err != nil {
		return nil, fmt.Errorf("counting staged xorb chunks: %w", err)
	}
	for _, row := range rows {
		out[row.XorbHash] = int64(row.ChunkCount)
	}
	return out, nil
}

// maxPromotedRangesPerXorb bounds the ranges one repository keeps per xorb. A
// writer can upload many files that name the same xorb, and each adds ranges;
// the per-term read is cheap, but the table must not grow without bound. A
// promote that finds the xorb at the cap adds nothing.
const maxPromotedRangesPerXorb = 4096

// HFXorbTerm is one term of a shard: chunks [ChunkStart, ChunkEnd) of a xorb.
type HFXorbTerm struct {
	Xorb       string
	ChunkStart uint32
	ChunkEnd   uint32
}

// HFPlacedRange is where chunks [ChunkStart, ChunkEnd) of a xorb sit in a blob
// placed in the repository, starting at FileOffset.
type HFPlacedRange struct {
	ChunkStart uint32
	ChunkEnd   uint32
	Blob       model.Digest
	FileOffset int64
}

// HFKnownXorb is what the repository still knows of a xorb a commit consumed:
// its chunk list as the staged index was stored, and where its chunks sit in
// files that are still placed here.
type HFKnownXorb struct {
	ChunkIndex []byte
	ChunkCount int
	Ranges     []HFPlacedRange
}

// HFXorbKnowledge returns, for the xorbs these terms name, the chunk list and
// the ranges that intersect a term and whose blob is still placed in this
// repository, for any actor: content placed in a repository is that
// repository's. Each term gets at most as many ranges as it has chunks, the
// widest overlap first, so a xorb with hundreds of ranges from sparse edits
// still serves every term that any minimum cover could. Placement is checked in
// the same query that reads the ranges (I2), every time. A xorb with no placed
// range, or whose chunk list was not kept, is absent from the map. The caller
// reads bytes only through bounded range reads and re-hashes every chunk.
func (r *Registry) HFXorbKnowledge(ctx context.Context, repoName string, terms []HFXorbTerm) (map[string]HFKnownXorb, error) {
	out := map[string]HFKnownXorb{}
	p := db.ListHFXorbPlacedRangesParams{}
	seenTerm := map[HFXorbTerm]bool{}
	for _, t := range terms {
		if t.ChunkStart >= t.ChunkEnd || seenTerm[t] {
			continue
		}
		if t.ChunkEnd > math.MaxInt32 {
			return nil, fmt.Errorf("%w: a term ends at chunk %d", ErrInvalidInput, t.ChunkEnd)
		}
		seenTerm[t] = true
		p.XorbHashes = append(p.XorbHashes, t.Xorb)
		p.Starts = append(p.Starts, int32(t.ChunkStart)) //nolint:gosec // G115: a chunk index is bounded by the xorb's chunk cap
		p.Ends = append(p.Ends, int32(t.ChunkEnd))       //nolint:gosec // G115: as above
	}
	if len(p.XorbHashes) == 0 {
		return out, nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return nil, err
	}
	p.RepoID = repo.ID
	rows, err := r.q.ListHFXorbPlacedRanges(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("reading placed xorb ranges: %w", err)
	}
	if len(rows) == 0 {
		return out, nil
	}
	ranges := map[string][]HFPlacedRange{}
	seen := map[string]map[HFPlacedRange]bool{}
	var named []string
	for _, row := range rows {
		d, err := model.ParseDigest(row.BlobDigest)
		if err != nil {
			return nil, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
		}
		pr := HFPlacedRange{
			ChunkStart: uint32(row.ChunkStart), ChunkEnd: uint32(row.ChunkEnd), Blob: d, FileOffset: row.FileOffset, //nolint:gosec // G115: the columns hold non-negative chunk indexes
		}
		if seen[row.XorbHash] == nil {
			seen[row.XorbHash] = map[HFPlacedRange]bool{}
			named = append(named, row.XorbHash)
		}
		if seen[row.XorbHash][pr] {
			continue // a range two terms share comes back once per term
		}
		seen[row.XorbHash][pr] = true
		ranges[row.XorbHash] = append(ranges[row.XorbHash], pr)
	}
	lists, err := r.q.ListHFXorbChunkLists(ctx, db.ListHFXorbChunkListsParams{RepoID: repo.ID, Hashes: named})
	if err != nil {
		return nil, fmt.Errorf("reading kept chunk lists: %w", err)
	}
	for _, l := range lists {
		out[l.XorbHash] = HFKnownXorb{ChunkIndex: l.ChunkIndex, ChunkCount: int(l.ChunkCount), Ranges: ranges[l.XorbHash]}
	}
	return out, nil
}

// HFXorbKnowledgeCounts returns the chunk count of each of these xorbs that
// HFXorbKnowledge would return for a term of them, without reading an index,
// so a caller can bound its work first.
func (r *Registry) HFXorbKnowledgeCounts(ctx context.Context, repoName string, hashes []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(hashes) == 0 {
		return out, nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.ListHFXorbKnowledgeCounts(ctx, db.ListHFXorbKnowledgeCountsParams{RepoID: repo.ID, Hashes: hashes})
	if err != nil {
		return nil, fmt.Errorf("counting known xorb chunks: %w", err)
	}
	for _, row := range rows {
		out[row.XorbHash] = int64(row.ChunkCount)
	}
	return out, nil
}

// DeleteHFXorbRange drops one range of this repository's knowledge, which the
// adapter found to disagree with the bytes it names. It deletes no bytes and
// only ever this repository's row.
func (r *Registry) DeleteHFXorbRange(ctx context.Context, repoName, xorbHash string, rng HFPlacedRange) error {
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return err
	}
	err = r.q.DeleteHFXorbRange(ctx, db.DeleteHFXorbRangeParams{
		RepoID: repo.ID, XorbHash: xorbHash, ChunkStart: int32(rng.ChunkStart), ChunkEnd: int32(rng.ChunkEnd), //nolint:gosec // G115: a stored chunk index
		BlobDigest: rng.Blob.String(), FileOffset: rng.FileOffset,
	})
	if err != nil {
		return fmt.Errorf("deleting a xorb range: %w", err)
	}
	return nil
}

// LeaseHFXorbs leases the xorbs this actor staged for this repository that
// have not expired, until the given time, under a fresh lease id, and lifts
// their expiry to at least that time so they stay garbage-collection roots. It
// returns the id and only the rows now leased: a hash absent from the map is
// not staged, or lapsed. Leases are independent: another lease of the same xorb
// is neither shortened nor released by this one. A commit never consumes a
// xorb with an unexpired lease.
func (r *Registry) LeaseHFXorbs(ctx context.Context, repoName, actor string, hashes []string, until time.Time) (uuid.UUID, map[string]HFStagedXorb, error) {
	out := map[string]HFStagedXorb{}
	if len(hashes) == 0 {
		return uuid.Nil, out, nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return uuid.Nil, nil, err
	}
	id := uuid.New()
	rows, err := r.q.LeaseHFStagedXorbs(ctx, db.LeaseHFStagedXorbsParams{RepoID: repo.ID, Actor: actor, Until: until, Hashes: hashes, LeaseID: id})
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("leasing staged xorbs: %w", err)
	}
	for _, row := range rows {
		d, err := model.ParseDigest(row.BlobDigest)
		if err != nil {
			return uuid.Nil, nil, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
		}
		out[row.XorbHash] = HFStagedXorb{BlobDigest: d, Size: row.Size, UncompressedSize: row.UncompressedSize, ChunkCount: int(row.ChunkCount), Index: row.ChunkIndex}
	}
	return id, out, nil
}

// ReleaseHFXorbs ends the lease LeaseHFXorbs returned and no other. The expiry
// it lifted stays, so a released xorb waits for its commit as any staged one does.
func (r *Registry) ReleaseHFXorbs(ctx context.Context, repoName, actor string, leaseID uuid.UUID) error {
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return err
	}
	if err := r.q.ReleaseHFStagedXorbs(ctx, db.ReleaseHFStagedXorbsParams{RepoID: repo.ID, Actor: actor, LeaseID: leaseID}); err != nil {
		return fmt.Errorf("releasing a xorb lease: %w", err)
	}
	return nil
}

// OpenHFBlobRange reads n bytes of a blob from off, through the CAS. It does
// no placement check, which is safe only for its one caller: the adapter's
// rebuild, which passes digests from rows LeaseHFXorbs returned for the
// caller's own scope. It is not an HTTP surface and nothing else may use it.
func (r *Registry) OpenHFBlobRange(ctx context.Context, digest model.Digest, off, n int64) (io.ReadCloser, error) {
	rc, err := r.cas.GetRange(ctx, digest, off, n)
	if err != nil {
		return nil, fmt.Errorf("reading %d bytes of %s at %d: %w", n, digest, off, err)
	}
	return rc, nil
}

// StageHFRebuiltParams describes a file the adapter rebuilt from staged xorbs.
type StageHFRebuiltParams struct {
	Repo  string
	Actor string
	// Size is the file's length. Want is its sha256, or the zero digest when the
	// shard carried none, in which case only the size is checked.
	Size int64
	Want model.Digest
	Body io.Reader
	// XorbHashes are the xorbs the file was rebuilt from.
	XorbHashes []string
	// Expires is when the staging lapses if no commit consumes it.
	Expires time.Time
	// Ranges say where each term of the file landed in it. A commit that places
	// the file promotes them to the repository's knowledge of those xorbs.
	Ranges []HFFileRange
}

// StageHFRebuilt streams a rebuilt file through the CAS, checking its size and
// sha256, and records it as a staged blob together with its xorb links in one
// transaction. It returns the file's digest. A wrong size or digest is
// cas.ErrSizeMismatch or cas.ErrDigestMismatch and stages nothing; any other
// failure of the store is marked ErrStagingStorage. Staging places nothing:
// only an authorized commit does (I2).
func (r *Registry) StageHFRebuilt(ctx context.Context, p StageHFRebuiltParams) (model.Digest, error) {
	repo, err := r.hostedHFRepo(ctx, p.Repo)
	if err != nil {
		return model.Digest{}, err
	}
	info, err := r.putVerified(ctx, p.Body, p.Want, p.Size)
	if err != nil {
		if errors.Is(err, cas.ErrDigestMismatch) || errors.Is(err, cas.ErrSizeMismatch) {
			return model.Digest{}, fmt.Errorf("staging a rebuilt file: %w", err)
		}
		return model.Digest{}, fmt.Errorf("%w: staging a rebuilt file: %w", ErrStagingStorage, err)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return model.Digest{}, fmt.Errorf("beginning to stage %s: %w", info.Digest, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	if err := r.stageHFRow(ctx, q, repo, p.Actor, info, p.Expires); err != nil {
		return model.Digest{}, err
	}
	if len(p.XorbHashes) > 0 {
		if err := q.InsertHFBlobXorbs(ctx, db.InsertHFBlobXorbsParams{RepoID: repo.ID, Actor: p.Actor, BlobDigest: info.Digest.String(), Hashes: p.XorbHashes}); err != nil {
			return model.Digest{}, fmt.Errorf("linking %s to its xorbs: %w", info.Digest, err)
		}
	}
	if err := insertHFRanges(ctx, q, repo.ID, p.Actor, info.Digest, p.Ranges); err != nil {
		return model.Digest{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Digest{}, fmt.Errorf("committing the staged blob %s: %w", info.Digest, err)
	}
	return info.Digest, nil
}

// LinkHFBlobXorbs records that a blob this actor already staged was built from
// these xorbs, and extends the staged blob's expiry to expires, so a retry that
// skips the rebuild keeps the staging alive as a rebuild would. It serves a
// shard retry, and writes links and that expiry only, in one transaction. It
// does not require the xorbs to exist: a link to a missing xorb is harmless,
// since consumption only deletes xorb rows that a link names and nothing reads a
// link otherwise. It takes no ranges, by design: the staged bytes were never
// checked against these terms, so only a rebuild Sindri produced from them
// (StageHFRebuilt) may say where they landed. If the staged blob row does not
// exist or has expired it fails with ErrHFNotStaged and writes nothing.
func (r *Registry) LinkHFBlobXorbs(ctx context.Context, repoName, actor string, blob model.Digest, xorbHashes []string, expires time.Time) error {
	if len(xorbHashes) == 0 {
		return nil
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning to link %s: %w", blob, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	n, err := q.ExtendHFStagedBlob(ctx, db.ExtendHFStagedBlobParams{RepoID: repo.ID, BlobDigest: blob.String(), Actor: actor, ExpiresAt: expires})
	if err != nil {
		return fmt.Errorf("extending the staged blob %s: %w", blob, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrHFNotStaged, blob)
	}
	if err := q.InsertHFBlobXorbs(ctx, db.InsertHFBlobXorbsParams{RepoID: repo.ID, Actor: actor, BlobDigest: blob.String(), Hashes: xorbHashes}); err != nil {
		return fmt.Errorf("linking %s to its xorbs: %w", blob, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing the links of %s: %w", blob, err)
	}
	return nil
}

// PurgeExpiredHFStaging deletes the rows of staging that expired, never bytes:
// the garbage collector reclaims a blob no other root reaches (ADR 19). It also
// drops the knowledge of xorb ranges whose blob is no longer placed in their
// repository, and the chunk lists left with no range.
func (r *Registry) PurgeExpiredHFStaging(ctx context.Context) (int64, error) {
	n, err := r.q.DeleteExpiredHFStaging(ctx)
	if err != nil {
		return 0, fmt.Errorf("purging expired staging: %w", err)
	}
	return n, nil
}

// CreateHFRepoID claims a repository id in a hosted repository: it makes the
// package row, so the name is held before the first commit and a virtual
// repository stops answering for it from a proxy (ADR 37 decisions 2 and 6). It
// is idempotent, and reports whether the id was new.
func (r *Registry) CreateHFRepoID(ctx context.Context, repoName string, kind model.HFKind, id string) (created bool, err error) {
	if !kind.Valid() {
		return false, fmt.Errorf("%w: repository kind %q", ErrInvalidInput, kind)
	}
	if err := model.ValidHFRepoID(id, true); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	repo, err := r.hostedHFRepo(ctx, repoName)
	if err != nil {
		return false, err
	}
	name := NormalizeName(model.ProtocolHuggingFace, kind.Package(id))
	if _, err := r.q.GetPackageByRepoAndName(ctx, db.GetPackageByRepoAndNameParams{RepoID: repo.ID, NormalizedName: name}); err == nil {
		return false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("looking up %s: %w", kind.Package(id), err)
	}
	if _, err := r.q.GetOrCreatePackage(ctx, db.GetOrCreatePackageParams{
		RepoID: repo.ID, NormalizedName: name, DisplayName: kind.Package(id),
	}); err != nil {
		return false, fmt.Errorf("claiming %s: %w", kind.Package(id), err)
	}
	return true, nil
}

// DeleteHFRepoID removes every commit of a hosted repository id, with its
// refs, and leaves the package row, which is the name claim: ReleaseClaim frees
// it. It is the way to empty a repository id that was created by mistake, since
// a commit is immutable and none of its files can be deleted one by one. Bytes
// stay for the garbage collector (ADR 19), and the history of ref moves stays
// with an event for each ref removed. It is ErrNotFound for an id with no
// package.
func (r *Registry) DeleteHFRepoID(ctx context.Context, repoName string, kind model.HFKind, id, actor string) (commits int, err error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("beginning delete: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	repo, pkg, err := r.hfPackage(ctx, q, repoName, kind, id)
	if err != nil {
		return 0, err
	}
	if repo.Type != string(model.RepoTypeHosted) {
		return 0, fmt.Errorf("%w: %s is %s", ErrReadOnly, repoName, repo.Type)
	}
	if _, err := q.LockPackage(ctx, pkg.ID); err != nil {
		return 0, fmt.Errorf("locking %s: %w", kind.Package(id), err)
	}
	// A promoted commit has ledger history, which is append only and names its
	// manifest: removing the commit would leave the ledger describing bytes that
	// the collector then reclaims, as DeleteRepository refuses to.
	if has, err := q.HFPackageHasLedgerHistory(ctx, pkg.ID); err != nil {
		return 0, fmt.Errorf("checking the ledger for %s: %w", kind.Package(id), err)
	} else if has {
		return 0, fmt.Errorf("%w: a commit of %s has been promoted", ErrHasHistory, kind.Package(id))
	}
	refs, err := q.ListHFRefs(ctx, pkg.ID)
	if err != nil {
		return 0, fmt.Errorf("listing refs of %s: %w", kind.Package(id), err)
	}
	for _, ref := range refs {
		if err := q.InsertHFRefEvent(ctx, db.InsertHFRefEventParams{
			Repository: repo.Name, Package: pkg.DisplayName, Ref: ref.Ref, Kind: ref.Kind,
			FromCommit: textCursor(ref.Version), Actor: actor, Message: textCursor("repository removed"),
		}); err != nil {
			return 0, fmt.Errorf("recording the removal of %s: %w", ref.Ref, err)
		}
	}
	ids, err := q.ListHFPackageVersionIDs(ctx, pkg.ID)
	if err != nil {
		return 0, fmt.Errorf("listing commits of %s: %w", kind.Package(id), err)
	}
	for _, vid := range ids {
		if _, err := q.DeleteFilesByVersion(ctx, vid); err != nil {
			return 0, fmt.Errorf("removing the files of a commit: %w", err)
		}
		if _, err := q.DeleteVersionIfEmpty(ctx, vid); err != nil {
			return 0, fmt.Errorf("removing a commit: %w", err)
		}
	}
	if err := q.InsertHFRepoDeletion(ctx, db.InsertHFRepoDeletionParams{
		Repository: repo.Name, Package: pkg.DisplayName, Commits: int32(len(ids)), DeletedBy: actor, //nolint:gosec // G115: a package holds far fewer than 2^31 commits
	}); err != nil {
		return 0, fmt.Errorf("recording the removal of %s: %w", kind.Package(id), err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("committing delete: %w", err)
	}
	return len(ids), nil
}

// AddHFRef creates a branch or a tag at a commit or at another ref's commit.
// It is ErrAlreadyExists when the name is taken, whatever its kind: a name is
// one branch or one tag in a repository, and moving a ref is a commit's job.
// start is a revision, a ref name or a 40-hex commit id.
func (r *Registry) AddHFRef(ctx context.Context, repoName string, kind model.HFKind, id, name, refKind, start, actor, message string) error {
	ref, err := model.ParseHFRef(name)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if refKind != "branch" && refKind != "tag" || (ref.Kind != "" && ref.Kind != refKind) {
		return fmt.Errorf("%w: ref kind %q for %s", ErrInvalidInput, refKind, name)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning ref transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	repo, pkg, err := r.hfPackage(ctx, q, repoName, kind, id)
	if err != nil {
		return err
	}
	if repo.Type != string(model.RepoTypeHosted) {
		return fmt.Errorf("%w: %s is %s", ErrReadOnly, repoName, repo.Type)
	}
	if _, err := q.LockPackage(ctx, pkg.ID); err != nil {
		return fmt.Errorf("locking %s: %w", id, err)
	}
	if _, err := q.GetHFRef(ctx, db.GetHFRefParams{PackageID: pkg.ID, Ref: ref.Name}); err == nil {
		return fmt.Errorf("%w: ref %s", ErrAlreadyExists, ref.Name)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("reading ref %s: %w", ref.Name, err)
	}
	if start == "" {
		start = "main"
	}
	rev, err := r.resolveHFRevision(ctx, q, pkg, start)
	if err != nil {
		return err
	}
	ver, err := q.GetVersion(ctx, db.GetVersionParams{PackageID: pkg.ID, Version: rev.Commit})
	if err != nil {
		return fmt.Errorf("looking up commit %s: %w", rev.Commit, err)
	}
	if err := moveHFRef(ctx, q, repo.Name, pkg, ref.Name, refKind, "", ver, actor, message); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing ref: %w", err)
	}
	return nil
}

// DeleteHFRef removes a branch or a tag and records the removal. The default
// branch is refused, as the Hub does. It is ErrHFRevisionNotFound when there is
// no such ref of that kind.
func (r *Registry) DeleteHFRef(ctx context.Context, repoName string, kind model.HFKind, id, name, refKind, actor string) error {
	ref, err := model.ParseHFRef(name)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if refKind != "branch" && refKind != "tag" || (ref.Kind != "" && ref.Kind != refKind) {
		return fmt.Errorf("%w: ref kind %q for %s", ErrInvalidInput, refKind, name)
	}
	if refKind == "branch" && ref.Name == "main" {
		return fmt.Errorf("%w: the default branch cannot be deleted", ErrInvalidInput)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning ref transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)
	repo, pkg, err := r.hfPackage(ctx, q, repoName, kind, id)
	if err != nil {
		return err
	}
	if repo.Type != string(model.RepoTypeHosted) {
		return fmt.Errorf("%w: %s is %s", ErrReadOnly, repoName, repo.Type)
	}
	if _, err := q.LockPackage(ctx, pkg.ID); err != nil {
		return fmt.Errorf("locking %s: %w", id, err)
	}
	cur, err := q.GetHFRef(ctx, db.GetHFRefParams{PackageID: pkg.ID, Ref: ref.Name})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrHFRevisionNotFound
		}
		return fmt.Errorf("reading ref %s: %w", ref.Name, err)
	}
	if cur.Kind != refKind {
		return ErrHFRevisionNotFound
	}
	if _, err := q.DeleteHFRef(ctx, db.DeleteHFRefParams{PackageID: pkg.ID, Ref: ref.Name, Kind: refKind}); err != nil {
		return fmt.Errorf("deleting ref %s: %w", ref.Name, err)
	}
	if err := q.InsertHFRefEvent(ctx, db.InsertHFRefEventParams{
		Repository: repo.Name, Package: pkg.DisplayName, Ref: ref.Name, Kind: refKind,
		FromCommit: textCursor(cur.Version), Actor: actor, Message: textCursor("deleted"),
	}); err != nil {
		return fmt.Errorf("recording the deletion of %s: %w", ref.Name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing ref: %w", err)
	}
	return nil
}
