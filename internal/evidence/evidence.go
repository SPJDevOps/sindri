// Package evidence attaches and lists the documents that back a subject's
// trust status: SBOMs, signatures, scan reports, attestations.
//
// Evidence bodies are blobs in the CAS like anything else (invariant I1). They
// have no repository placement, so the only way to read one is through the
// subject it is attached to. v1 stores and gates on the presence and type of
// evidence; it does not parse or verify the documents (ADR 16).
package evidence

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

var (
	// ErrSubjectNotFound means no hosted publish has made this digest a subject.
	ErrSubjectNotFound = errors.New("subject not found")

	// ErrNotFound means the evidence id does not exist for this subject.
	ErrNotFound = errors.New("evidence not found")

	// ErrInvalidInput means the type, media type, or body is unacceptable.
	ErrInvalidInput = errors.New("invalid input")
)

// Service attaches and reads evidence.
type Service struct {
	pool    *pgxpool.Pool
	q       *db.Queries
	cas     *cas.Store
	backend string
}

// New wires a Service. backend is recorded on blob rows, as registry does.
func New(database *db.DB, store *cas.Store, backend string) *Service {
	if database == nil {
		panic("evidence.New: nil database")
	}
	if store == nil {
		panic("evidence.New: nil cas.Store")
	}
	if backend == "" {
		backend = "cas"
	}
	return &Service{pool: database.Pool(), q: database.Queries(), cas: store, backend: backend}
}

// Evidence is one attached document.
type Evidence struct {
	ID        string
	Subject   model.Digest
	Type      model.EvidenceType
	MediaType string
	Digest    model.Digest
	Size      int64
	CreatedAt time.Time
	CreatedBy string
	// Metadata is a JSON object. Only Sindri's own worker sets it; the API
	// always attaches client evidence with an empty object, so a client can
	// never claim to be a trusted producer.
	Metadata json.RawMessage
	// RepoID is the repository a Sindri verification was made in, and uuid.Nil
	// for evidence that belongs to the subject as a whole. Evidence with a
	// RepoID is read only by callers who can read that repository (ADR 36).
	RepoID uuid.UUID
}

// Reader decides whether the caller may read a repository. List and Open
// call it for evidence tied to a repository and hide that evidence when it
// reports false or fails. A nil Reader hides all of it, so a caller that
// forgets to pass one sees less, not more.
type Reader func(ctx context.Context, repoID uuid.UUID) (bool, error)

// ReadableBy returns the Reader for a principal: a repository is readable when
// auth.Authorize allows a read on it. lookup finds a repository by id and may
// return an error that satisfies isGone for a repository that no longer
// exists; that evidence is then hidden.
func ReadableBy(p auth.Principal, lookup func(context.Context, uuid.UUID) (model.Repository, error), isGone func(error) bool) Reader {
	return func(ctx context.Context, id uuid.UUID) (bool, error) {
		repo, err := lookup(ctx, id)
		if err != nil {
			if isGone(err) {
				return false, nil
			}
			return false, err
		}
		return auth.Authorize(p, repo, auth.RoleRead) == nil, nil
	}
}

// visible reports whether row may be shown to the caller behind can.
func visible(ctx context.Context, can Reader, repo pgtype.UUID) (bool, error) {
	if !repo.Valid {
		return true, nil
	}
	if can == nil {
		return false, nil
	}
	ok, err := can(ctx, uuid.UUID(repo.Bytes))
	if err != nil {
		return false, fmt.Errorf("checking read access to evidence repository %s: %w", uuid.UUID(repo.Bytes), err)
	}
	return ok, nil
}

// AttachParams describes a document to attach.
type AttachParams struct {
	Subject   model.Digest
	Type      model.EvidenceType
	MediaType string
	Body      io.Reader
	Size      int64 // negative means unknown
	Actor     string
	// Metadata must be a JSON object; nil or empty means {}.
	Metadata json.RawMessage
	// InTx, if set, runs after the evidence row is inserted and before the
	// transaction commits, on that transaction's queries. An error rolls the
	// row back and fails the attach, so a caller can record work that must
	// exist if and only if the evidence does.
	InTx func(ctx context.Context, q *db.Queries, ev Evidence) error
}

// Attach stores the body in the CAS under its own digest and records it
// against the subject. The subject is checked first so that an attach to a
// digest Sindri does not own stores nothing.
func (s *Service) Attach(ctx context.Context, p AttachParams) (Evidence, error) {
	if !p.Subject.Valid() {
		return Evidence{}, fmt.Errorf("%w: subject digest is required", ErrInvalidInput)
	}
	if !p.Type.Valid() {
		return Evidence{}, fmt.Errorf("%w: unknown evidence type %q (want sbom, signature, scan, or attestation)", ErrInvalidInput, p.Type)
	}
	if p.Body == nil {
		return Evidence{}, fmt.Errorf("%w: body is required", ErrInvalidInput)
	}
	if strings.TrimSpace(p.Actor) == "" {
		return Evidence{}, fmt.Errorf("%w: actor is required", ErrInvalidInput)
	}
	metadata, err := normalizeMetadata(p.Metadata)
	if err != nil {
		return Evidence{}, err
	}
	mediaType := strings.TrimSpace(p.MediaType)
	if mediaType == "" {
		mediaType = "application/octet-stream"
	}

	if err := s.requireSubject(ctx, p.Subject); err != nil {
		return Evidence{}, err
	}

	// Refuse an empty document before anything reaches the CAS.
	body := bufio.NewReader(p.Body)
	if _, err := body.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return Evidence{}, fmt.Errorf("%w: evidence body is empty", ErrInvalidInput)
		}
		return Evidence{}, fmt.Errorf("reading %s evidence for %s: %w", p.Type, p.Subject, err)
	}

	// The digest is computed from the bytes, never claimed.
	info, err := s.cas.Put(ctx, body, model.Digest{}, p.Size)
	if err != nil {
		return Evidence{}, fmt.Errorf("storing %s evidence for %s: %w", p.Type, p.Subject, err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Evidence{}, fmt.Errorf("beginning evidence transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	if _, err := q.UpsertBlob(ctx, db.UpsertBlobParams{
		Digest:         info.Digest.String(),
		Size:           info.Size,
		StorageBackend: s.backend,
	}); err != nil {
		return Evidence{}, fmt.Errorf("recording evidence blob %s: %w", info.Digest, err)
	}
	row, err := q.InsertEvidence(ctx, db.InsertEvidenceParams{
		SubjectDigest: p.Subject.String(),
		Type:          string(p.Type),
		MediaType:     mediaType,
		BlobDigest:    info.Digest.String(),
		Metadata:      metadata,
		CreatedBy:     p.Actor,
	})
	if err != nil {
		return Evidence{}, fmt.Errorf("recording %s evidence for %s: %w", p.Type, p.Subject, err)
	}
	ev := Evidence{
		ID:        row.ID.String(),
		Subject:   p.Subject,
		Type:      p.Type,
		MediaType: row.MediaType,
		Digest:    info.Digest,
		Size:      info.Size,
		CreatedAt: row.CreatedAt,
		CreatedBy: row.CreatedBy,
		Metadata:  json.RawMessage(row.Metadata),
	}
	if p.InTx != nil {
		if err := p.InTx(ctx, q, ev); err != nil {
			return Evidence{}, fmt.Errorf("recording work for %s evidence of %s: %w", p.Type, p.Subject, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Evidence{}, fmt.Errorf("committing evidence: %w", err)
	}
	return ev, nil
}

// List returns the evidence of a subject that the caller behind can may see,
// oldest first.
func (s *Service) List(ctx context.Context, subject model.Digest, can Reader) ([]Evidence, error) {
	if err := s.requireSubject(ctx, subject); err != nil {
		return nil, err
	}
	rows, err := s.q.ListEvidence(ctx, subject.String())
	if err != nil {
		return nil, fmt.Errorf("listing evidence of %s: %w", subject, err)
	}
	out := make([]Evidence, 0, len(rows))
	for _, row := range rows {
		ok, err := visible(ctx, can, row.RepoID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		ev, err := s.fromRow(ctx, subject, row)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, nil
}

// NewestSindriScans returns the metadata of the newest Sindri-produced scan of
// subject, keyed by platform ("" for a single-platform subject). It reads no
// bytes, so it needs no placement check.
func (s *Service) NewestSindriScans(ctx context.Context, subject model.Digest) (map[string]json.RawMessage, error) {
	rows, err := s.q.ListNewestSindriScans(ctx, subject.String())
	if err != nil {
		return nil, fmt.Errorf("listing newest scans of %s: %w", subject, err)
	}
	out := make(map[string]json.RawMessage, len(rows))
	for _, r := range rows {
		out[r.Platform] = json.RawMessage(r.Metadata)
	}
	return out, nil
}

// Open returns one evidence document and its bytes. The lookup is scoped by
// subject, so an evidence id never reaches bytes on its own, and evidence tied
// to a repository the caller cannot read is not found.
func (s *Service) Open(ctx context.Context, subject model.Digest, id string, can Reader) (Evidence, io.ReadCloser, error) {
	if !subject.Valid() {
		return Evidence{}, nil, fmt.Errorf("%w: subject digest is required", ErrInvalidInput)
	}
	evID, err := uuid.Parse(id)
	if err != nil {
		return Evidence{}, nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	row, err := s.q.GetEvidence(ctx, db.GetEvidenceParams{SubjectDigest: subject.String(), ID: evID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Evidence{}, nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return Evidence{}, nil, fmt.Errorf("looking up evidence %s: %w", id, err)
	}
	ok, err := visible(ctx, can, row.RepoID)
	if err != nil {
		return Evidence{}, nil, err
	}
	if !ok {
		return Evidence{}, nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	ev, err := s.fromRow(ctx, subject, row)
	if err != nil {
		return Evidence{}, nil, err
	}
	rc, err := s.cas.Get(ctx, ev.Digest)
	if err != nil {
		return Evidence{}, nil, fmt.Errorf("reading evidence blob %s: %w", ev.Digest, err)
	}
	return ev, rc, nil
}

func (s *Service) fromRow(ctx context.Context, subject model.Digest, row db.Evidence) (Evidence, error) {
	digest, err := model.ParseDigest(row.BlobDigest)
	if err != nil {
		return Evidence{}, fmt.Errorf("stored evidence digest %q: %w", row.BlobDigest, err)
	}
	blob, err := s.q.GetBlob(ctx, row.BlobDigest)
	if err != nil {
		return Evidence{}, fmt.Errorf("looking up evidence blob %s: %w", row.BlobDigest, err)
	}
	return Evidence{
		ID:        row.ID.String(),
		Subject:   subject,
		Type:      model.EvidenceType(row.Type),
		MediaType: row.MediaType,
		Digest:    digest,
		Size:      blob.Size,
		CreatedAt: row.CreatedAt,
		CreatedBy: row.CreatedBy,
		Metadata:  json.RawMessage(row.Metadata),
		RepoID:    uuid.UUID(row.RepoID.Bytes),
	}, nil
}

// normalizeMetadata returns raw unchanged when it is a JSON object, and {}
// when it is empty. It does not compact or re-encode raw (the database
// normalizes jsonb on storage); anything that is not an object is rejected.
func normalizeMetadata(raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		return []byte("{}"), nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%w: metadata must be a JSON object", ErrInvalidInput)
	}
	return raw, nil
}

func (s *Service) requireSubject(ctx context.Context, digest model.Digest) error {
	if _, err := s.q.GetSubject(ctx, digest.String()); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrSubjectNotFound, digest)
		}
		return fmt.Errorf("looking up subject %s: %w", digest, err)
	}
	return nil
}
