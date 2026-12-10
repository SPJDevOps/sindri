package s3store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
)

// upload is one staged upload being worked on by this process.
//
// It lives in memory only between a ResumeUpload (or CreateUpload) and the
// SuspendUpload that ends the request: everything a later request, possibly on
// another replica, needs is in the S3 objects and the UploadState.
//
// Appended bytes accumulate in buf and are flushed as multipart parts once they
// pass the part size, because S3 rejects any part but the last below 5 MiB and
// a protocol adapter is free to append in whatever sizes its client chose. An
// upload that never reaches one part is written as a single object at commit,
// which saves a multipart round trip for the small payloads that dominate.
type upload struct {
	mu          sync.Mutex
	key         string
	multipartID string
	parts       []types.CompletedPart
	buf         []byte
	size        int64
	// partSize is the part size this upload starts at, chosen from the size hint.
	// hint is that hint, or zero.
	partSize int
	hint     int64
	// held is the memory budget this upload holds, released when it ends.
	held int64
	// tail is the staged remainder, under MinPartSize, that a suspended upload
	// left in a tail object, and that has not been read back yet. While it is
	// set the buffer is empty: Append and CommitUpload load it first.
	tail tailRef
	// obsolete is the tail generation this session loaded and so supersedes. The
	// state saved at the next suspend names it, and the resume after that
	// deletes it, once the state that no longer needs it is the committed one.
	obsolete string
	// resumed is set for a session that came from a ResumeUpload, which is the
	// only kind that can have tail objects to clean up.
	resumed bool
	// lastActive is when the upload was created or last appended to, for
	// PurgeUploads. Guarded by the store's mu, not the upload's, so that a
	// purge can read it without waiting behind a slow Append.
	lastActive time.Time
}

// tailRef names a tail object: the bytes of an upload not yet part of a
// multipart part.
type tailRef struct {
	gen string
	n   int
}

func (t tailRef) set() bool { return t.gen != "" }

// uploadStateV1 is what SuspendUpload hands back. The ETags are the flushed
// parts in order, so part numbers are implicit.
type uploadStateV1 struct {
	V         int      `json:"v"`
	Multipart string   `json:"mp,omitempty"`
	ETags     []string `json:"etags,omitempty"`
	Size      int64    `json:"size"`
	PartSize  int      `json:"part_size"`
	Hint      int64    `json:"hint,omitempty"`
	TailGen   string   `json:"tail,omitempty"`
	TailLen   int      `json:"tail_len,omitempty"`
	// PrevTail is a tail generation the saved state no longer needs.
	PrevTail string `json:"prev_tail,omitempty"`
}

// CreateUpload registers a staging area. No object exists until the first part
// is flushed, so an abandoned upload that never grew costs nothing.
func (s *Store) CreateUpload(ctx context.Context) (storage.UploadID, error) {
	id, err := newUploadID()
	if err != nil {
		return "", err
	}

	hint, _ := storage.SizeHint(ctx)
	u := &upload{
		key: s.stagingKey(id), lastActive: time.Now(),
		partSize: partSizeFor(s.partSize, hint), hint: max(hint, 0),
	}
	if u.partSize > largePart {
		// Waits, outside the store's lock, while other large uploads hold the
		// budget. An upload needing more than the whole budget takes all of it.
		u.held = min(int64(u.partSize), s.budget)
		if err := s.buffers.Acquire(ctx, u.held); err != nil {
			return "", fmt.Errorf("waiting for buffer memory for a large upload: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads[id] = u

	return id, nil
}

// Append writes r at the end of the staged upload and returns the new size.
func (s *Store) Append(ctx context.Context, id storage.UploadID, r io.Reader) (int64, error) {
	u, err := s.lookup(id)
	if err != nil {
		return 0, fmt.Errorf("appending to upload %s: %w", id, err)
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	s.touch(u)
	defer s.touch(u)

	if err := s.loadTail(ctx, id, u); err != nil {
		return 0, err
	}

	chunk := make([]byte, 32<<10)
	for {
		n, readErr := r.Read(chunk)
		if n > 0 {
			u.buf = append(u.buf, chunk[:n]...)
			u.size += int64(n)
			for len(u.buf) >= u.threshold() {
				if err := s.flushPart(ctx, u, u.threshold()); err != nil {
					return 0, err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, fmt.Errorf("appending to upload %s: %w", id, readErr)
		}
	}

	return u.size, nil
}

// threshold is the size of the next part. It doubles every growEvery parts, so
// that an object of unknown size never runs out of parts, unless a size hint
// said how much was coming and the object is still within it: that part size
// already fits it.
func (u *upload) threshold() int {
	if u.hint > 0 && u.size <= u.hint {
		return u.partSize
	}
	return int(min(int64(u.partSize)<<min(len(u.parts)/growEvery, 6), maxPart))
}

// flushPart uploads the first n buffered bytes as the next multipart part.
// The caller holds u.mu.
func (s *Store) flushPart(ctx context.Context, u *upload, n int) error {
	if u.multipartID == "" {
		out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(u.key),
		})
		if err != nil {
			return fmt.Errorf("starting multipart upload for %s: %w", u.key, err)
		}
		u.multipartID = aws.ToString(out.UploadId)
	}

	if len(u.parts) >= MaxParts {
		return fmt.Errorf("uploading to %s: the object needs more than the %d parts S3 allows", u.key, MaxParts)
	}
	number := int32(len(u.parts) + 1) //nolint:gosec // checked against MaxParts above
	out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(u.key),
		UploadId:      aws.String(u.multipartID),
		PartNumber:    aws.Int32(number),
		Body:          bytes.NewReader(u.buf[:n]),
		ContentLength: aws.Int64(int64(n)),
	})
	if err != nil {
		return fmt.Errorf("uploading part %d of %s: %w", number, u.key, mapUploadError(err))
	}

	u.parts = append(u.parts, types.CompletedPart{ETag: out.ETag, PartNumber: aws.Int32(number)})
	u.buf = append(u.buf[:0], u.buf[n:]...)

	return nil
}

// CommitUpload assembles the staged parts and moves them to the content
// addressed key. The caller has already compared digest against the bytes it
// appended; this is the point where they become trusted content.
func (s *Store) CommitUpload(ctx context.Context, id storage.UploadID, digest model.Digest) error {
	final, err := s.blobKey(digest)
	if err != nil {
		return err
	}
	u, err := s.lookup(id)
	if err != nil {
		return fmt.Errorf("committing upload %s: %w", id, err)
	}

	u.mu.Lock()
	defer u.mu.Unlock()

	if u.multipartID == "" && u.tail.set() {
		// Everything is still in the tail object, which no request has read:
		// a server side copy moves it with no bytes through this process.
		if err := s.copyStaged(ctx, s.tailKey(id, u.tail.gen), final, int64(u.tail.n)); err != nil {
			return fmt.Errorf("committing upload %s as blob %s: %w", id, digest, mapUploadError(err))
		}
		return s.finishCommit(ctx, id, u.resumed)
	}

	// Small upload: no part was ever flushed, so write the buffer straight to
	// its content addressed key and skip the staging object entirely.
	if u.multipartID == "" {
		if _, err := s.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:        aws.String(s.bucket),
			Key:           aws.String(final),
			Body:          bytes.NewReader(u.buf),
			ContentLength: aws.Int64(int64(len(u.buf))),
		}); err != nil {
			return fmt.Errorf("committing upload %s as blob %s: %w", id, digest, err)
		}
		return s.finishCommit(ctx, id, u.resumed)
	}

	if err := s.loadTail(ctx, id, u); err != nil {
		return err
	}
	if len(u.buf) > 0 {
		if err := s.flushPart(ctx, u, len(u.buf)); err != nil {
			return err
		}
	}

	if _, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(s.bucket),
		Key:             aws.String(u.key),
		UploadId:        aws.String(u.multipartID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: u.parts},
	}); err != nil {
		return fmt.Errorf("completing upload %s: %w", id, mapUploadError(err))
	}

	// A server side copy, so committing a multi gigabyte layer moves no bytes
	// through this process. CopyObject takes a source of 5 GiB at most, so a
	// larger object is copied in parts.
	if err := s.copyStaged(ctx, u.key, final, u.size); err != nil {
		return fmt.Errorf("committing upload %s as blob %s: %w", id, digest, err)
	}

	// The blob is promoted: failing the commit over cleanup would report an
	// error for bytes that are there. The purge finds what is left.
	if err := s.deleteObject(ctx, u.key); err != nil {
		slog.WarnContext(ctx, "s3store: leaving a committed upload's staging object for the purge", "upload", string(id), "error", err)
	}

	return s.finishCommit(ctx, id, u.resumed)
}

// finishCommit ends a committed upload: the tail objects its suspends left are
// no longer needed, and the session leaves the process.
func (s *Store) finishCommit(ctx context.Context, id storage.UploadID, resumed bool) error {
	s.forget(id)
	if !resumed {
		return nil
	}
	// Best effort, for the reason in CommitUpload.
	if err := s.deleteTails(ctx, id); err != nil {
		slog.WarnContext(ctx, "s3store: leaving a committed upload's tail objects for the purge", "upload", string(id), "error", err)
	}
	return nil
}

// copyStaged copies the staging object to its content addressed key, in one
// request when S3 allows it and by UploadPartCopy over byte ranges when the
// object is above the copy threshold.
func (s *Store) copyStaged(ctx context.Context, from, to string, size int64) error {
	source := s.bucket + "/" + from
	if size <= s.copyThreshold {
		_, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket: aws.String(s.bucket), Key: aws.String(to), CopySource: aws.String(source),
		})
		return err
	}
	// Parts of the threshold's size, grown if the object would need more than the
	// S3 limit of them. The threshold is at least MinPartSize and below 5 GiB, so
	// every part but the last is a size S3 accepts.
	partSize := max(s.copyThreshold, (size+targetParts-1)/targetParts)
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket), Key: aws.String(to),
	})
	if err != nil {
		return fmt.Errorf("starting a multipart copy to %s: %w", to, err)
	}
	copyID := aws.ToString(out.UploadId)
	abort := func() { _ = s.abortMultipart(context.WithoutCancel(ctx), to, copyID) }

	var parts []types.CompletedPart
	for off, n := int64(0), int32(1); off < size; off, n = off+partSize, n+1 {
		last := min(off+partSize, size) - 1
		res, err := s.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
			Bucket: aws.String(s.bucket), Key: aws.String(to), UploadId: aws.String(copyID),
			PartNumber: aws.Int32(n), CopySource: aws.String(source),
			CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", off, last)),
		})
		if err != nil {
			abort()
			return fmt.Errorf("copying part %d to %s: %w", n, to, err)
		}
		parts = append(parts, types.CompletedPart{ETag: res.CopyPartResult.ETag, PartNumber: aws.Int32(n)})
	}
	if _, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(s.bucket), Key: aws.String(to), UploadId: aws.String(copyID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	}); err != nil {
		abort()
		return fmt.Errorf("completing the multipart copy to %s: %w", to, err)
	}
	return nil
}

// AbortUpload discards a staged upload this process has open, tolerating one
// that is not. A session another process holds is aborted by resuming it
// first, which is what the registry does.
func (s *Store) AbortUpload(ctx context.Context, id storage.UploadID) error {
	u, err := s.lookup(id)
	if err != nil {
		return nil //nolint:nilerr // aborting an unknown upload is a successful no-op
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	s.forget(id)

	if u.resumed {
		if err := s.deleteTails(ctx, id); err != nil {
			return fmt.Errorf("aborting upload %s: %w", id, err)
		}
	}
	if u.multipartID == "" {
		return nil
	}
	if err := s.abortMultipart(ctx, u.key, u.multipartID); err != nil {
		return fmt.Errorf("aborting upload %s: %w", id, err)
	}
	return nil
}

// StagedSize is the length of the upload this process has open. S3 parts are
// named by the ETags in the saved state, so bytes a stale writer uploads under
// a listed part number make the completion fail instead of joining the blob.
func (s *Store) StagedSize(_ context.Context, id storage.UploadID) (int64, error) {
	u, err := s.lookup(id)
	if err != nil {
		return 0, fmt.Errorf("sizing upload %s: %w", id, err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.size, nil
}

// tailKey is the object holding generation gen of an upload's tail.
func (s *Store) tailKey(id storage.UploadID, gen string) string {
	return s.stagingKey(id) + tailInfix + gen
}

// tailInfix separates an upload id from a tail generation in a staging key.
// An id is hex, so the first dot of a staging object's name ends the id.
const tailInfix = ".tail."

// deleteTails removes every tail generation of an upload, which is how a
// finished upload clears the ones a failed save left behind too.
func (s *Store) deleteTails(ctx context.Context, id storage.UploadID) error {
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket),
		Prefix: aws.String(s.stagingKey(id) + tailInfix),
	})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("listing tail objects: %w", err)
		}
		for _, obj := range out.Contents {
			if err := s.deleteObject(ctx, aws.ToString(obj.Key)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) deleteObject(ctx context.Context, key string) error {
	if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}); err != nil {
		return fmt.Errorf("removing %s: %w", key, err)
	}
	return nil
}

// mapUploadError turns "the multipart upload or object is gone" into
// ErrUploadNotFound, which is what an aborted, committed or purged upload is.
func mapUploadError(err error) error {
	if err == nil {
		return nil
	}
	var noUpload *types.NoSuchUpload
	var noKey *types.NoSuchKey
	var notFound *types.NotFound
	if errors.As(err, &noUpload) || errors.As(err, &noKey) || errors.As(err, &notFound) {
		return fmt.Errorf("%w: %w", storage.ErrUploadNotFound, err)
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) && statusErr.HTTPStatusCode() == 404 {
		return fmt.Errorf("%w: %w", storage.ErrUploadNotFound, err)
	}
	return err
}

// loadTail reads the tail object into the buffer, once. The caller holds u.mu.
func (s *Store) loadTail(ctx context.Context, id storage.UploadID, u *upload) error {
	if !u.tail.set() {
		return nil
	}
	t := u.tail
	if t.n > 0 {
		out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.tailKey(id, t.gen))})
		if err != nil {
			return fmt.Errorf("reading the tail of upload %s: %w", id, mapUploadError(err))
		}
		defer func() { _ = out.Body.Close() }()
		data, err := io.ReadAll(io.LimitReader(out.Body, int64(t.n)+1))
		if err != nil {
			return fmt.Errorf("reading the tail of upload %s: %w", id, err)
		}
		if len(data) != t.n {
			return fmt.Errorf("reading the tail of upload %s: %w: %d bytes, state records %d", id, storage.ErrUploadCorrupt, len(data), t.n)
		}
		u.buf = append(u.buf[:0], data...)
	}
	u.obsolete = t.gen
	u.tail = tailRef{}
	return nil
}

// suspendFloor is how large the buffer must be for SuspendUpload to flush it
// as a part rather than keep it as a tail. It starts at the smallest part S3
// takes and grows with the part count, so an upload pushed in small chunks
// cannot run out of parts, at the price of a larger tail to rewrite.
func (u *upload) suspendFloor() int {
	return int(min(int64(MinPartSize)<<min(len(u.parts)/suspendGrowEvery, 4), int64(u.threshold())))
}

// suspendGrowEvery is how many parts an upload flushes before the size at
// which a suspend flushes doubles.
const suspendGrowEvery = 1000

// SuspendUpload makes everything appended so far durable in S3 and returns the
// state another store needs to continue: a buffer of at least a part is
// flushed as one, a smaller remainder is written to a tail object.
func (s *Store) SuspendUpload(ctx context.Context, id storage.UploadID) (storage.UploadState, error) {
	u, err := s.lookup(id)
	if err != nil {
		return nil, fmt.Errorf("suspending upload %s: %w", id, err)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	// The session leaves this process whether or not the suspend works: a
	// failed one is resumed from the last saved state, not from this memory.
	defer s.forget(id)

	st := uploadStateV1{V: 1, Multipart: u.multipartID, Size: u.size, PartSize: u.partSize, Hint: u.hint}
	switch {
	case u.tail.set():
		// Nothing was appended since the resume: the saved tail still stands.
		st.TailGen, st.TailLen = u.tail.gen, u.tail.n
	default:
		if len(u.buf) >= u.suspendFloor() {
			if err := s.flushPart(ctx, u, len(u.buf)); err != nil {
				return nil, err
			}
		}
		if len(u.buf) > 0 || u.multipartID == "" {
			// With no part and no tail, an empty tail object is what says the
			// upload exists, so that a resume after an abort is not found.
			gen, err := newTailGen()
			if err != nil {
				return nil, err
			}
			if _, err := s.client.PutObject(ctx, &s3.PutObjectInput{
				Bucket:        aws.String(s.bucket),
				Key:           aws.String(s.tailKey(id, gen)),
				Body:          bytes.NewReader(u.buf),
				ContentLength: aws.Int64(int64(len(u.buf))),
			}); err != nil {
				return nil, fmt.Errorf("writing the tail of upload %s: %w", id, err)
			}
			st.TailGen, st.TailLen = gen, len(u.buf)
		}
		st.PrevTail = u.obsolete
		st.Multipart = u.multipartID
	}
	st.ETags = make([]string, len(u.parts))
	for i, p := range u.parts {
		st.ETags[i] = aws.ToString(p.ETag)
	}
	out, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("encoding the state of upload %s: %w", id, err)
	}
	return out, nil
}

func newTailGen() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating a tail generation: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// ResumeUpload reopens a suspended upload in this process. Parts or tails a
// request wrote after the state was saved are not in it and so are never used.
func (s *Store) ResumeUpload(ctx context.Context, id storage.UploadID, state storage.UploadState) error {
	var st uploadStateV1
	if err := json.Unmarshal(state, &st); err != nil || st.V != 1 || st.Size < 0 || st.PartSize < MinPartSize {
		return fmt.Errorf("resuming upload %s: %w: unreadable state", id, storage.ErrUploadCorrupt)
	}

	// The backing state must still exist: an aborted, committed or purged upload
	// is unknown, not empty.
	switch {
	case st.TailGen != "":
		head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.tailKey(id, st.TailGen))})
		if err != nil {
			return fmt.Errorf("resuming upload %s: %w", id, mapUploadError(err))
		}
		if aws.ToInt64(head.ContentLength) != int64(st.TailLen) {
			return fmt.Errorf("resuming upload %s: %w: tail is %d bytes, state records %d", id, storage.ErrUploadCorrupt, aws.ToInt64(head.ContentLength), st.TailLen)
		}
	case st.Multipart != "":
		if _, err := s.client.ListParts(ctx, &s3.ListPartsInput{
			Bucket: aws.String(s.bucket), Key: aws.String(s.stagingKey(id)),
			UploadId: aws.String(st.Multipart), MaxParts: aws.Int32(1),
		}); err != nil {
			return fmt.Errorf("resuming upload %s: %w", id, mapUploadError(err))
		}
	default:
		return fmt.Errorf("resuming upload %s: %w: state names neither a part nor a tail", id, storage.ErrUploadCorrupt)
	}
	if st.PrevTail != "" {
		// The state being resumed is the committed one, so the tail it replaced is
		// dead. Best effort: a purge finds it otherwise.
		_ = s.deleteObject(ctx, s.tailKey(id, st.PrevTail))
	}

	u := &upload{
		key: s.stagingKey(id), multipartID: st.Multipart, size: st.Size,
		partSize: st.PartSize, hint: st.Hint, lastActive: time.Now(),
		tail: tailRef{gen: st.TailGen, n: st.TailLen}, resumed: true,
	}
	for i, etag := range st.ETags {
		u.parts = append(u.parts, types.CompletedPart{ETag: aws.String(etag), PartNumber: aws.Int32(int32(i + 1))}) //nolint:gosec // bounded by MaxParts when flushed
	}
	if u.partSize > largePart {
		u.held = min(int64(u.partSize), s.budget)
		if err := s.buffers.Acquire(ctx, u.held); err != nil {
			return fmt.Errorf("waiting for buffer memory for a large upload: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.uploads[id]; ok && old.held > 0 {
		// A session of this id that no request finished: a failed request on
		// this replica. The new session replaces it.
		s.buffers.Release(old.held)
	}
	s.uploads[id] = u
	return nil
}

func (s *Store) lookup(id storage.UploadID) (*upload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	u, ok := s.uploads[id]
	if !ok {
		return nil, storage.ErrUploadNotFound
	}
	return u, nil
}

// touch records activity on u.
func (s *Store) touch(u *upload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u.lastActive = time.Now()
}

func (s *Store) forget(id storage.UploadID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.uploads[id]; ok && u.held > 0 {
		s.buffers.Release(u.held)
		u.held = 0
	}
	delete(s.uploads, id)
}

// PurgeUploads discards staged uploads idle since before olderThan, except
// those live reports as live.
//
// Two kinds of state are purged. Sessions this process holds in memory that
// nothing finished are dropped, which also frees the up to one part of bytes
// each buffers, and their multipart uploads are aborted. Then the bucket is
// listed for staging state no live session owns, which is what a crashed
// process or a session that was never finished leaves behind: open multipart
// uploads and tail objects under the staging prefix, and staging objects a
// commit completed but never copied to their content addressed key.
//
// S3 records when a multipart upload was initiated, not when it was last
// written to, so the remote state of a live session, one another replica is
// pushing to for example, is never judged by that date: live is what says
// which sessions those are.
func (s *Store) PurgeUploads(ctx context.Context, olderThan time.Time, live func(storage.UploadID) bool) (int, error) {
	isLive := func(id storage.UploadID) bool { return live != nil && live(id) }
	n := 0
	for _, id := range s.idleSessions(olderThan) {
		if isLive(id) {
			continue
		}
		u, err := s.lookup(id)
		if err != nil {
			continue // committed or aborted since
		}
		// An upload whose lock is held is mid-Append or mid-Commit, which is
		// activity: leave it.
		if !u.mu.TryLock() {
			continue
		}
		s.forget(id)
		multipartID := u.multipartID
		u.mu.Unlock()
		n++
		if multipartID == "" {
			continue
		}
		if err := s.abortMultipart(ctx, u.key, multipartID); err != nil {
			return n, err
		}
	}

	held := s.heldIDs()
	keep := func(key string) bool {
		id, ok := s.stagingID(key)
		if !ok {
			return false
		}
		return held[id] || isLive(id)
	}
	orphans, err := s.purgeOrphanMultiparts(ctx, olderThan, keep)
	n += orphans
	if err != nil {
		return n, err
	}
	objects, err := s.purgeOrphanObjects(ctx, olderThan, keep)
	n += objects
	return n, err
}

func (s *Store) idleSessions(olderThan time.Time) []storage.UploadID {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []storage.UploadID
	for id, u := range s.uploads {
		if u.lastActive.Before(olderThan) {
			ids = append(ids, id)
		}
	}
	return ids
}

// heldIDs is every session this process has open.
func (s *Store) heldIDs() map[storage.UploadID]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make(map[storage.UploadID]bool, len(s.uploads))
	for id := range s.uploads {
		ids[id] = true
	}
	return ids
}

// stagingID is the upload a staging key belongs to: the staging object itself,
// or one of its tail generations.
func (s *Store) stagingID(key string) (storage.UploadID, bool) {
	name, ok := strings.CutPrefix(key, s.stagingPrefix())
	if !ok || name == "" {
		return "", false
	}
	id, _, _ := strings.Cut(name, ".")
	return storage.UploadID(id), true
}

func (s *Store) stagingPrefix() string { return s.key("staging") + "/" }

func (s *Store) purgeOrphanMultiparts(ctx context.Context, olderThan time.Time, live func(key string) bool) (int, error) {
	n := 0
	// Staging keys, and the content addressed keys a multipart copy writes to: a
	// copy that failed half way, or whose process died, leaves its parts there.
	// Committed blobs are objects, never open multipart uploads, so anything open
	// under blobs/ is an abandoned copy.
	prefixes := []string{s.stagingPrefix(), s.key("blobs") + "/"}
	// No Prefix on the request: MinIO answers ListMultipartUploads with a
	// prefix only when the prefix is a whole object key, and returns nothing
	// for a directory-like one, which would leave every orphan in place. The
	// listing is filtered here instead, which AWS and MinIO agree on.
	in := &s3.ListMultipartUploadsInput{Bucket: aws.String(s.bucket)}
	for {
		out, err := s.client.ListMultipartUploads(ctx, in)
		if err != nil {
			return n, fmt.Errorf("listing staged multipart uploads: %w", err)
		}
		for _, mu := range out.Uploads {
			key := aws.ToString(mu.Key)
			if !hasAnyPrefix(key, prefixes) || live(key) || mu.Initiated == nil || !mu.Initiated.Before(olderThan) {
				continue
			}
			if err := s.abortMultipart(ctx, key, aws.ToString(mu.UploadId)); err != nil {
				return n, err
			}
			n++
		}
		if !aws.ToBool(out.IsTruncated) {
			return n, nil
		}
		in.KeyMarker = out.NextKeyMarker
		in.UploadIdMarker = out.NextUploadIdMarker
	}
}

func hasAnyPrefix(key string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func (s *Store) purgeOrphanObjects(ctx context.Context, olderThan time.Time, live func(key string) bool) (int, error) {
	n := 0
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(s.bucket),
		Prefix: aws.String(s.stagingPrefix()),
	})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return n, fmt.Errorf("listing staged objects: %w", err)
		}
		for _, obj := range out.Contents {
			key := aws.ToString(obj.Key)
			if live(key) || obj.LastModified == nil || !obj.LastModified.Before(olderThan) {
				continue
			}
			if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: aws.String(s.bucket),
				Key:    aws.String(key),
			}); err != nil {
				return n, fmt.Errorf("removing staged object %s: %w", key, err)
			}
			n++
		}
	}
	return n, nil
}

func (s *Store) abortMultipart(ctx context.Context, key, uploadID string) error {
	if _, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	}); err != nil {
		var noSuch *types.NoSuchUpload
		if errors.As(err, &noSuch) {
			return nil
		}
		return fmt.Errorf("aborting staged multipart upload %s: %w", key, err)
	}
	return nil
}
