package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
)

// OCI chunked upload sessions live in the database, not in the memory of the
// process that opened them, so that any replica can serve any request of a push
// (ADR 39). A request takes a lease on the session, resumes the upload from the
// state the row holds, does its work, suspends the upload and saves the new
// state, which releases the lease. Saving is fenced by the lease token: a
// request that lost its lease cannot overwrite the replica that took over.
//
// A session belongs to one repository and one actor. A request naming it from
// another repository or as another actor finds nothing, the same answer as an
// id that never existed: an upload id is not a capability (invariant I2).

var (
	// ErrUploadBusy means another request holds the session, or took it over
	// while this one ran. The client asks for the session's status and resumes
	// from its Range.
	ErrUploadBusy = errors.New("upload is in use by another request")

	// ErrUploadOffset means a chunk did not start where the session ends.
	ErrUploadOffset = errors.New("chunk does not start at the end of the upload")
)

const (
	// defaultUploadLease is how long a request owns a session without renewing.
	defaultUploadLease = 60 * time.Second
	// defaultUploadRenew is how often a request renews while its body streams, so
	// a slow transfer keeps the session and a dead request loses it within a lease.
	defaultUploadRenew = 20 * time.Second
	// expireBatch bounds how many sessions one expiry pass handles.
	expireBatch = 10000
)

// SetUploadLeaseTiming changes how long an upload request owns its session and
// how often it renews. The lease is at least a second. Call it while wiring;
// it is meant for tests that need a lease to expire.
func (r *Registry) SetUploadLeaseTiming(lease, renew time.Duration) {
	r.uploadLease = max(lease, time.Second)
	r.uploadRenew = renew
}

func (r *Registry) leaseSeconds() int64 {
	if r.uploadLease <= 0 {
		return int64(defaultUploadLease / time.Second)
	}
	return int64(r.uploadLease / time.Second)
}

func (r *Registry) renewEvery() time.Duration {
	if r.uploadRenew <= 0 {
		return defaultUploadRenew
	}
	return r.uploadRenew
}

func token() pgtype.UUID { return pgtype.UUID{Bytes: uuid.New(), Valid: true} }

func sessionState(row db.UploadSession) cas.UploadState {
	return cas.UploadState{Size: row.Size, Hash: row.HashState, Backend: row.BackendState}
}

// StartBlobUpload opens a chunked upload session in repoName for actor.
func (r *Registry) StartBlobUpload(ctx context.Context, repoName, actor string) (storage.UploadID, error) {
	repo, err := r.requireOCIRepo(ctx, repoName)
	if err != nil {
		return "", err
	}
	up, err := r.cas.NewUpload(ctx)
	if err != nil {
		return "", fmt.Errorf("opening an upload: %w", err)
	}
	state, err := up.Suspend(ctx)
	if err != nil {
		_ = up.Abort(context.WithoutCancel(ctx))
		return "", err
	}
	if err := r.q.CreateUploadSession(ctx, db.CreateUploadSessionParams{
		ID: string(up.ID()), RepoID: repo.ID, Actor: actor,
		Size: state.Size, HashState: state.Hash, BackendState: state.Backend,
	}); err != nil {
		r.abortStaged(ctx, up.ID(), state)
		return "", fmt.Errorf("recording upload %s: %w", up.ID(), err)
	}
	return up.ID(), nil
}

// BlobUploadStatus reports how many bytes a session holds. It takes no lease:
// the size of a session another request is extending is the size it had when
// that request began, which is what a client should resume from.
func (r *Registry) BlobUploadStatus(ctx context.Context, repoName, actor string, id storage.UploadID) (int64, error) {
	repo, err := r.requireOCIRepo(ctx, repoName)
	if err != nil {
		return 0, mapUploadRepoError(err)
	}
	row, err := r.ownedSession(ctx, repo.ID, actor, id)
	if err != nil {
		return 0, err
	}
	return row.Size, nil
}

// AppendBlobUpload stages body at the end of a session and returns its new
// size. A non-nil start must equal the session's size, which is how a client
// that sent a Content-Range is held to it. On ErrUploadBusy and ErrUploadOffset
// the returned size is the session's current one.
func (r *Registry) AppendBlobUpload(ctx context.Context, repoName, actor string, id storage.UploadID, start *int64, body io.Reader) (int64, error) {
	repo, err := r.requireOCIRepo(ctx, repoName)
	if err != nil {
		return 0, mapUploadRepoError(err)
	}
	row, tok, err := r.claimUpload(ctx, repo.ID, actor, id)
	if err != nil {
		return row.Size, err
	}
	if start != nil && *start != row.Size {
		r.releaseUpload(ctx, id, tok)
		return row.Size, ErrUploadOffset
	}

	lctx, stop := r.holdUploadLease(ctx, id, tok)
	defer stop()

	up, err := r.resumeUpload(lctx, id, tok, row)
	if err != nil {
		return row.Size, r.leaseCause(lctx, err)
	}
	if body != nil {
		if _, err := up.Append(lctx, body); err != nil {
			r.discardUpload(ctx, up, id, tok)
			return row.Size, r.leaseCause(lctx, fmt.Errorf("appending to upload %s: %w", id, err))
		}
	}
	// The body is in. Stop renewing before the save: a tick that found the
	// lease gone after the work succeeded would cancel the request and turn a
	// good save into a 416. Fencing by the token still catches a lost lease.
	stop()
	if errors.Is(context.Cause(lctx), ErrUploadBusy) {
		r.discardUpload(ctx, up, id, tok)
		return row.Size, ErrUploadBusy
	}
	// What follows must not be undone by the client hanging up after sending
	// its body: its chunk would be lost and its retry would find the session
	// leased until the lease ran out.
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	state, err := up.Suspend(cctx)
	if err != nil {
		r.releaseUpload(ctx, id, tok)
		return row.Size, err
	}
	saved, err := r.q.SaveUploadSession(cctx, db.SaveUploadSessionParams{
		ID: string(id), LeaseToken: tok,
		Size: state.Size, HashState: state.Hash, BackendState: state.Backend,
	})
	if err != nil {
		r.releaseUpload(ctx, id, tok)
		return row.Size, fmt.Errorf("saving upload %s: %w", id, err)
	}
	if saved == 0 {
		// The lease was lost while the request ran: another replica owns the
		// session now, and what this request staged is discarded on its resume.
		return row.Size, ErrUploadBusy
	}
	return state.Size, nil
}

// CommitBlobUploadSession stages a final body (which may be empty), verifies the
// bytes against expected, places the blob in repoName, and ends the session.
// Verification is the digest of the bytes this session staged, hashed as they
// arrived, whichever replicas took the chunks.
func (r *Registry) CommitBlobUploadSession(ctx context.Context, repoName, actor string, id storage.UploadID, expected model.Digest, body io.Reader) (storage.BlobInfo, error) {
	repo, err := r.requireOCIRepo(ctx, repoName)
	if err != nil {
		return storage.BlobInfo{}, mapUploadRepoError(err)
	}
	row, tok, err := r.claimUpload(ctx, repo.ID, actor, id)
	if err != nil {
		return storage.BlobInfo{}, err
	}
	lctx, stop := r.holdUploadLease(ctx, id, tok)
	defer stop()

	up, err := r.resumeUpload(lctx, id, tok, row)
	if err != nil {
		return storage.BlobInfo{}, r.leaseCause(lctx, err)
	}
	if body != nil {
		if _, err := up.Append(lctx, body); err != nil {
			r.discardUpload(ctx, up, id, tok)
			return storage.BlobInfo{}, r.leaseCause(lctx, fmt.Errorf("appending to upload %s: %w", id, err))
		}
	}
	// Commit aborts the staged bytes on a mismatch, and a commit that worked has
	// consumed them: either way the session ends here.
	info, err := r.CommitBlobUpload(lctx, repoName, up, expected)
	r.endSession(ctx, id, tok)
	if err != nil {
		return storage.BlobInfo{}, r.leaseCause(lctx, err)
	}
	return info, nil
}

// AbortBlobUpload discards a session and its staged bytes.
func (r *Registry) AbortBlobUpload(ctx context.Context, repoName, actor string, id storage.UploadID) error {
	repo, err := r.requireOCIRepo(ctx, repoName)
	if err != nil {
		return mapUploadRepoError(err)
	}
	row, tok, err := r.claimUpload(ctx, repo.ID, actor, id)
	if err != nil {
		return err
	}
	return r.abortSession(ctx, row, tok, false)
}

// ExpireUploadSessions aborts the sessions idle since before idleBefore and
// reports how many it ended. A session a request holds is skipped: its request
// is activity. It is the only expiry of sessions, so it runs from the queue
// like any other job and any replica's worker may run it.
func (r *Registry) ExpireUploadSessions(ctx context.Context, idleBefore time.Time) (int, error) {
	n := 0
	var first error
	for range expireBatch {
		tok := token()
		row, err := r.q.ClaimIdleUploadSession(ctx, db.ClaimIdleUploadSessionParams{
			LeaseToken: tok, LeaseSeconds: r.leaseSeconds(), IdleBefore: idleBefore,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return n, fmt.Errorf("claiming an idle upload session: %w", err)
		}
		if err := r.abortSession(ctx, row, tok, true); err != nil {
			// The lease is kept and left to run out, so that this pass does not
			// claim the same broken session again and stall on it; a later pass
			// retries it once the lease has expired.
			if first == nil {
				first = fmt.Errorf("expiring upload session %s: %w", row.ID, err)
			}
			continue
		}
		n++
	}
	return n, first
}

// LiveUploadIDs is a snapshot of the sessions that exist, for the purge of
// staged state to tell what belongs to a session. Take it after expiry and
// before the purge: a session opened later is too young for the purge to judge.
func (r *Registry) LiveUploadIDs(ctx context.Context) (func(storage.UploadID) bool, error) {
	ids, err := r.q.ListUploadSessionIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing upload sessions: %w", err)
	}
	live := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		live[id] = struct{}{}
	}
	return func(id storage.UploadID) bool { _, ok := live[string(id)]; return ok }, nil
}

// mapUploadRepoError makes a repository that is not an OCI repository an
// unknown upload: the session cannot be in it.
func mapUploadRepoError(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrWrongProtocol) {
		return fmt.Errorf("%w: %w", storage.ErrUploadNotFound, err)
	}
	return err
}

// ownedSession reads a session and checks it belongs to repoID and actor.
// Anything else is not found.
func (r *Registry) ownedSession(ctx context.Context, repoID uuid.UUID, actor string, id storage.UploadID) (db.UploadSession, error) {
	row, err := r.q.GetUploadSession(ctx, string(id))
	if errors.Is(err, pgx.ErrNoRows) {
		return db.UploadSession{}, fmt.Errorf("upload %s: %w", id, storage.ErrUploadNotFound)
	}
	if err != nil {
		return db.UploadSession{}, fmt.Errorf("reading upload %s: %w", id, err)
	}
	if row.RepoID != repoID || row.Actor != actor {
		return db.UploadSession{}, fmt.Errorf("upload %s: %w", id, storage.ErrUploadNotFound)
	}
	return row, nil
}

// claimUpload takes the lease on a session this repository and actor own.
// When the session is held, the returned row is its current one, for its size.
func (r *Registry) claimUpload(ctx context.Context, repoID uuid.UUID, actor string, id storage.UploadID) (db.UploadSession, pgtype.UUID, error) {
	tok := token()
	row, err := r.q.ClaimUploadSession(ctx, db.ClaimUploadSessionParams{
		ID: string(id), RepoID: repoID, Actor: actor, LeaseToken: tok, LeaseSeconds: r.leaseSeconds(),
	})
	if err == nil {
		return row, tok, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return db.UploadSession{}, tok, fmt.Errorf("claiming upload %s: %w", id, err)
	}
	// Not claimed: unknown, someone else's, or held. Only the owner learns it is held.
	cur, err := r.ownedSession(ctx, repoID, actor, id)
	if err != nil {
		return db.UploadSession{}, tok, err
	}
	return cur, tok, ErrUploadBusy
}

// holdUploadLease renews the lease while the request runs. The context it
// returns is cancelled, with ErrUploadBusy as its cause, if a renewal finds the
// lease gone: the request must stop staging bytes it can no longer save.
func (r *Registry) holdUploadLease(ctx context.Context, id storage.UploadID, tok pgtype.UUID) (context.Context, func()) {
	lctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(r.renewEvery())
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-lctx.Done():
				return
			case <-t.C:
				n, err := r.q.ExtendUploadLease(lctx, db.ExtendUploadLeaseParams{
					ID: string(id), LeaseToken: tok, LeaseSeconds: r.leaseSeconds(),
				})
				// A failed renewal is not a lost lease: the next one may work,
				// and a lease that does run out is caught by the fenced save.
				if err == nil && n == 0 {
					cancel(ErrUploadBusy)
					return
				}
			}
		}
	}()
	var once sync.Once
	return lctx, func() {
		once.Do(func() {
			close(done)
			cancel(nil)
		})
	}
}

// leaseCause reports a lost lease as ErrUploadBusy, whatever error the
// cancelled work returned.
func (r *Registry) leaseCause(lctx context.Context, err error) error {
	if errors.Is(context.Cause(lctx), ErrUploadBusy) {
		return ErrUploadBusy
	}
	return err
}

// resumeUpload reopens the upload a claimed session describes. A session whose
// staged bytes are gone is ended, so the client learns it is unknown.
func (r *Registry) resumeUpload(ctx context.Context, id storage.UploadID, tok pgtype.UUID, row db.UploadSession) (*cas.Upload, error) {
	up, err := r.cas.Resume(ctx, id, sessionState(row))
	if err == nil {
		return up, nil
	}
	if errors.Is(err, storage.ErrUploadNotFound) {
		r.endSession(ctx, id, tok)
		return nil, err
	}
	if errors.Is(err, storage.ErrUploadCorrupt) {
		// It can never be resumed: end it, and tell the client it is unknown.
		r.endSession(ctx, id, tok)
		return nil, fmt.Errorf("%w: %w", storage.ErrUploadNotFound, err)
	}
	r.releaseUpload(ctx, id, tok)
	return nil, err
}

// discardUpload drops an upload whose request failed. Its state is not saved,
// so the next resume starts from the last saved state.
func (r *Registry) discardUpload(ctx context.Context, up *cas.Upload, id storage.UploadID, tok pgtype.UUID) {
	cleanup, cancel := cleanupContext(ctx)
	defer cancel()
	_, _ = up.Suspend(cleanup)
	r.releaseUpload(cleanup, id, tok)
}

// releaseUpload gives the lease back with the state unchanged.
func (r *Registry) releaseUpload(ctx context.Context, id storage.UploadID, tok pgtype.UUID) {
	cleanup, cancel := cleanupContext(ctx)
	defer cancel()
	_, _ = r.q.ReleaseUploadLease(cleanup, db.ReleaseUploadLeaseParams{ID: string(id), LeaseToken: tok})
}

// endSession deletes the row of a session this request holds.
func (r *Registry) endSession(ctx context.Context, id storage.UploadID, tok pgtype.UUID) {
	cleanup, cancel := cleanupContext(ctx)
	defer cancel()
	_, _ = r.q.DeleteUploadSession(cleanup, db.DeleteUploadSessionParams{ID: string(id), LeaseToken: tok})
}

// abortSession discards the staged bytes of a claimed session and its row.
func (r *Registry) abortSession(ctx context.Context, row db.UploadSession, tok pgtype.UUID, keepLeaseOnFailure bool) error {
	id := storage.UploadID(row.ID)
	up, err := r.cas.Resume(ctx, id, sessionState(row))
	switch {
	case errors.Is(err, storage.ErrUploadNotFound), errors.Is(err, storage.ErrUploadCorrupt):
		// Nothing usable is staged any more; only the row is left. For a
		// corrupt state, whatever the store still holds is no longer live once
		// the row is gone, and the purge reclaims it after its age floor.
	case err != nil:
		if !keepLeaseOnFailure {
			r.releaseUpload(ctx, id, tok)
		}
		return err
	default:
		if err := up.Abort(ctx); err != nil {
			if !keepLeaseOnFailure {
				r.releaseUpload(ctx, id, tok)
			}
			return fmt.Errorf("aborting upload %s: %w", id, err)
		}
	}
	r.endSession(ctx, id, tok)
	return nil
}

// abortStaged discards staged bytes whose session row was never written.
func (r *Registry) abortStaged(ctx context.Context, id storage.UploadID, state cas.UploadState) {
	cleanup, cancel := cleanupContext(ctx)
	defer cancel()
	if up, err := r.cas.Resume(cleanup, id, state); err == nil {
		_ = up.Abort(cleanup)
	}
}

// cleanupContext is for work that must happen after the request's own context
// ended, such as giving a lease back.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}
