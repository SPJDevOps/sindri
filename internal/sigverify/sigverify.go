package sigverify

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

const (
	// BundleArtifactType is the artifactType of the referrer manifest cosign v3
	// pushes (v2 with --new-bundle-format), whose single layer is a Sigstore
	// bundle of the same media type (ADR 36).
	BundleArtifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"

	// MaxBundleBytes bounds one bundle and one referrer manifest read for
	// verification. Real bundles are a few kilobytes.
	MaxBundleBytes = 1 << 20

	// MaxCandidates bounds how many bundles of one subject are verified. They are
	// taken newest first, and a referrer that is not a well-formed bundle
	// reference (not JSON, not exactly one bundle layer, too large) is skipped
	// without counting against it.
	MaxCandidates = 20

	// MaxScanned bounds how many referrers of one subject are looked at, so
	// that skipping malformed ones stays cheap.
	MaxScanned = 100
)

// ErrNotVerified is matched by every *NotVerifiedError.
var ErrNotVerified = errors.New("no signature verified")

// NotVerifiedError says no referrer satisfied the policy, and why for each. It
// is a gate refusal, not a failure to run the check: anything else Verify
// returns is an error of Sindri's own.
type NotVerifiedError struct {
	Reasons []string
}

func (e *NotVerifiedError) Error() string {
	return "no signature verified: " + strings.Join(e.Reasons, "; ")
}

// Is makes errors.Is(err, ErrNotVerified) true for a *NotVerifiedError.
func (e *NotVerifiedError) Is(target error) bool { return target == ErrNotVerified }

// Identity is a keyless signer a policy accepts: the certificate's issuer and
// either an exact Subject or a SubjectRegExp that must match all of it.
type Identity struct {
	Issuer        string
	Subject       string
	SubjectRegExp string
}

// Policy is what a signature gate accepts: any one identity or any one key
// (PEM public keys).
type Policy struct {
	Identities []Identity
	Keys       []string
}

// Result describes the signature that satisfied a policy.
type Result struct {
	// Referrer is the digest of the referrer manifest that held the bundle, and
	// Bundle the digest of the bundle itself, the manifest's layer.
	Referrer, Bundle model.Digest
	BundleSize       int64
	// Issuer and Subject are set for a keyless signature, KeyID for a key.
	Issuer, Subject, KeyID string
	// SignedAt is the signing time the verifier checked, zero when it checked
	// none (see match.SignedAt).
	SignedAt time.Time
}

// Verifier verifies signatures on subjects placed in repositories.
type Verifier struct {
	q     *db.Queries
	cas   *cas.Store
	roots rootSource
}

// New wires a Verifier. roots supplies the trust root lazily.
func New(q *db.Queries, store *cas.Store, roots *Roots) *Verifier {
	if q == nil || store == nil || roots == nil {
		panic("sigverify.New: nil dependency")
	}
	return &Verifier{q: q, cas: store, roots: roots}
}

// Verify looks for a Sigstore bundle, among the referrers of subject that are
// placed in the repository, that satisfies the policy. Placement is checked
// before any byte is read (invariant I2): a signature pushed to another
// repository for the same digest is not a candidate. The first match in digest
// order wins. When none does the error is a *NotVerifiedError listing why each
// candidate failed; any other error is a failure of Sindri's own (database,
// object store), and the caller must treat it as a refusal.
func (v *Verifier) Verify(ctx context.Context, repoID uuid.UUID, subject model.Digest, p Policy) (Result, error) {
	rows, err := v.q.ListNewestReferrers(ctx, db.ListNewestReferrersParams{
		RepoID:        repoID,
		SubjectDigest: subject.String(),
		ArtifactType:  BundleArtifactType,
		PageLimit:     MaxScanned + 1,
	})
	if err != nil {
		return Result{}, fmt.Errorf("listing signature referrers of %s: %w", subject, err)
	}
	unlisted := len(rows) > MaxScanned
	if unlisted {
		rows = rows[:MaxScanned]
	}
	if len(rows) == 0 {
		return Result{}, &NotVerifiedError{Reasons: []string{
			"no Sigstore bundle (" + BundleArtifactType + ") is placed in this repository for " + subject.String(),
		}}
	}

	var reasons []string
	attempts, skipped := 0, false
	for _, row := range rows {
		if attempts >= MaxCandidates {
			skipped = true
			break
		}
		referrer, err := model.ParseDigest(row)
		if err != nil {
			return Result{}, fmt.Errorf("stored referrer digest %q: %w", row, err)
		}
		res, attempted, err := v.verifyReferrer(ctx, repoID, subject, referrer, p)
		if attempted {
			attempts++
		}
		if err == nil {
			return res, nil
		}
		var rej *rejection
		if !errors.As(err, &rej) {
			return Result{}, err
		}
		reasons = append(reasons, "bundle "+referrer.String()+": "+rej.reason)
	}
	switch {
	case skipped:
		reasons = append(reasons, fmt.Sprintf("more than %d signature referrers; only the newest %d were checked", MaxCandidates, MaxCandidates))
	case unlisted:
		reasons = append(reasons, fmt.Sprintf("more than %d signature referrers; only the newest %d were looked at", MaxScanned, MaxScanned))
	}
	return Result{}, &NotVerifiedError{Reasons: reasons}
}

func (v *Verifier) verifyReferrer(ctx context.Context, repoID uuid.UUID, subject, referrer model.Digest, p Policy) (Result, bool, error) {
	// attempted is true once the bundle parsed and its signature was checked:
	// only that costs crypto, so only that counts against MaxCandidates.
	attempted := false
	raw, err := v.readPlaced(ctx, repoID, referrer, MaxBundleBytes)
	if err != nil {
		return Result{}, attempted, err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Result{}, attempted, reject("the referrer manifest is not valid JSON: %v", err)
	}
	if len(m.Layers) != 1 || !strings.HasPrefix(m.Layers[0].MediaType, "application/vnd.dev.sigstore.bundle") {
		return Result{}, attempted, reject("the referrer manifest does not hold exactly one Sigstore bundle layer")
	}
	layer := m.Layers[0]
	bundleDigest, err := model.ParseDigest(layer.Digest.String())
	if err != nil {
		return Result{}, attempted, reject("the bundle layer digest is malformed: %v", err)
	}
	if layer.Size > MaxBundleBytes {
		return Result{}, attempted, reject("the bundle is %d bytes, over the %d byte limit", layer.Size, MaxBundleBytes)
	}
	data, err := v.readPlaced(ctx, repoID, bundleDigest, MaxBundleBytes)
	if err != nil {
		return Result{}, attempted, err
	}

	b, err := parseBundle(data)
	if err != nil {
		return Result{}, attempted, err
	}
	attempted = true
	got, err := verifyEntity(ctx, b, subject, p, v.roots)
	if err != nil {
		return Result{}, attempted, err
	}
	return Result{
		Referrer: referrer, Bundle: bundleDigest, BundleSize: int64(len(data)),
		Issuer: got.Issuer, Subject: got.Subject, KeyID: got.KeyID, SignedAt: got.SignedAt,
	}, attempted, nil
}

// notPlaced marks a blob the referrer names but this repository does not
// place; it is a rejection of that bundle.
func notPlaced(d model.Digest) error {
	return reject("%s is not placed in this repository", d)
}

// readPlaced reads a blob through the CAS after checking that the repository
// places it, at most limit bytes, and checks the bytes hash to the digest.
func (v *Verifier) readPlaced(ctx context.Context, repoID uuid.UUID, digest model.Digest, limit int64) ([]byte, error) {
	linked, err := v.q.IsBlobLinkedToRepository(ctx, db.IsBlobLinkedToRepositoryParams{RepoID: repoID, Digest: digest.String()})
	if err != nil {
		return nil, fmt.Errorf("checking placement of %s: %w", digest, err)
	}
	if !linked {
		return nil, notPlaced(digest)
	}
	rc, err := v.cas.Get(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", digest, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", digest, err)
	}
	if int64(len(data)) > limit {
		return nil, reject("%s is over the %d byte limit", digest, limit)
	}
	if sum := sha256.Sum256(data); model.NewDigest(model.AlgorithmSHA256, sum[:]) != digest {
		return nil, fmt.Errorf("stored bytes of %s do not hash to it", digest)
	}
	return data, nil
}
