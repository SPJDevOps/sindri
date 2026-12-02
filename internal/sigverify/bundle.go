package sigverify

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"

	"github.com/spj/sindri/internal/model"
)

// rejection is why one bundle did not satisfy the policy. It is an expected
// outcome, not a failure of Sindri: Verify collects one per bundle and reports
// them together.
type rejection struct{ reason string }

func (r *rejection) Error() string { return r.reason }

func reject(format string, args ...any) error {
	return &rejection{reason: fmt.Sprintf(format, args...)}
}

// match is what satisfied the policy.
type match struct {
	// Issuer and Subject are the signing certificate's, for a keyless match.
	Issuer, Subject string
	// KeyID is "sha256:" and the hex digest of the matching key's DER, for a
	// key match.
	KeyID string
	// SignedAt is the earliest timestamp the verifier checked for the
	// signature (a timestamp authority's or the transparency log's), and zero
	// when it checked none, as for a key-signed bundle with no log entry.
	SignedAt time.Time
}

// signedAt returns the earliest verified timestamp of a result, or zero.
func signedAt(res *verify.VerificationResult) time.Time {
	var earliest time.Time
	for _, ts := range res.VerifiedTimestamps {
		if earliest.IsZero() || ts.Timestamp.Before(earliest) {
			earliest = ts.Timestamp
		}
	}
	return earliest.UTC()
}

// parseBundle decodes a Sigstore bundle. Anything sigstore-go does not accept as
// a bundle of a version it supports is a rejection, never an error: the bytes
// are the pusher's.
func parseBundle(data []byte) (*bundle.Bundle, error) {
	var b bundle.Bundle
	if err := b.UnmarshalJSON(data); err != nil {
		return nil, reject("not a Sigstore bundle this build can read: %v", err)
	}
	return &b, nil
}

// verifyEntity checks one signed entity against the policy: the signature is
// over the subject's digest, and either its certificate chains to the trust
// root and names an accepted identity, or it was made by an accepted key. See
// ADR 36 decision 8 for what each kind needs from the trust root.
func verifyEntity(ctx context.Context, entity verify.SignedEntity, subject model.Digest, p Policy, roots rootSource) (match, error) {
	if _, err := entity.SignatureContent(); err != nil {
		return match{}, reject("the bundle has no signature content: %v", err)
	}
	vc, err := entity.VerificationContent()
	if err != nil {
		return match{}, reject("the bundle has no verification material: %v", err)
	}
	digest, err := hex.DecodeString(subject.Hex())
	if err != nil || subject.Algorithm() != model.AlgorithmSHA256 {
		return match{}, fmt.Errorf("subject %s is not a sha256 digest", subject)
	}
	artifact := verify.WithArtifactDigest("sha256", digest)

	if vc.Certificate() != nil {
		return verifyKeyless(ctx, entity, artifact, p, roots)
	}
	return verifyKeyed(ctx, entity, artifact, p, roots)
}

func verifyKeyless(ctx context.Context, entity verify.SignedEntity, artifact verify.ArtifactPolicyOption, p Policy, roots rootSource) (match, error) {
	if len(p.Identities) == 0 {
		return match{}, reject("the bundle is signed with a certificate and the gate lists no identities")
	}
	tm, err := roots.TrustedMaterial(ctx)
	if err != nil {
		return match{}, reject("no trusted root available: %v", err)
	}
	identities := make([]verify.PolicyOption, 0, len(p.Identities))
	for _, id := range p.Identities {
		var ci verify.CertificateIdentity
		if id.SubjectRegExp != "" {
			var anchored string
			if anchored, err = model.AnchoredRegExp(id.SubjectRegExp); err != nil {
				return match{}, fmt.Errorf("the subject expression of the identity for issuer %s: %w", id.Issuer, err)
			}
			ci, err = verify.NewShortCertificateIdentity(id.Issuer, "", "", anchored)
		} else {
			ci, err = verify.NewShortCertificateIdentity(id.Issuer, "", id.Subject, "")
		}
		if err != nil {
			return match{}, fmt.Errorf("building the certificate identity for issuer %s: %w", id.Issuer, err)
		}
		identities = append(identities, verify.WithCertificateIdentity(ci))
	}

	v, err := verify.NewVerifier(tm, certificateOptions(tm)...)
	if err != nil {
		return match{}, fmt.Errorf("configuring the Sigstore verifier: %w", err)
	}
	res, err := v.Verify(entity, verify.NewPolicy(artifact, identities...))
	if err != nil {
		var noID *verify.ErrNoMatchingCertificateIdentity
		if errors.As(err, &noID) {
			return match{}, reject("certificate identity does not match any identity the gate lists: %v", err)
		}
		return match{}, reject("signature does not verify: %v", err)
	}
	if err := requireSignatureKind(res); err != nil {
		return match{}, err
	}
	if res.Signature == nil || res.Signature.Certificate == nil {
		return match{}, reject("signature does not verify: the verifier reported no certificate")
	}
	cert := res.Signature.Certificate
	return match{Issuer: cert.Issuer, Subject: cert.SubjectAlternativeName, SignedAt: signedAt(res)}, nil
}

// CosignSignPredicate is the in-toto predicate type of the statement cosign 3
// signs when it signs an image: an empty claim about the digest. A bundle
// whose statement has any other predicate type is an attestation (provenance,
// an SBOM) and says something else about the image, so it is not a signature.
const CosignSignPredicate = "https://sigstore.dev/cosign/sign/v1"

// requireSignatureKind accepts a bundle that is a bare message signature over
// the digest, or a DSSE envelope whose statement is cosign's sign predicate.
func requireSignatureKind(res *verify.VerificationResult) error {
	if res.Statement != nil && res.Statement.PredicateType != CosignSignPredicate {
		return reject("the bundle holds an attestation (%s), not a signature over the image digest", res.Statement.PredicateType)
	}
	return nil
}

// certificateOptions requires from the trust root what the root can check: the
// transparency log entry and its timestamp when the root lists logs, the SCT
// when it lists CT logs, a signed timestamp when it lists authorities, and
// otherwise the current time (a private deployment with long-lived
// certificates).
func certificateOptions(tm root.TrustedMaterial) []verify.VerifierOption {
	var opts []verify.VerifierOption
	if len(tm.CTLogs()) > 0 {
		opts = append(opts, verify.WithSignedCertificateTimestamps(1))
	}
	logs, tsas := len(tm.RekorLogs()) > 0, len(tm.TimestampingAuthorities()) > 0
	switch {
	case logs && tsas:
		opts = append(opts, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	case logs:
		opts = append(opts, verify.WithTransparencyLog(1), verify.WithIntegratedTimestamps(1))
	case tsas:
		opts = append(opts, verify.WithSignedTimestamps(1))
	default:
		opts = append(opts, verify.WithCurrentTime())
	}
	return opts
}

// keyMaterial trusts one public key whatever hint the bundle gives it: the
// gate's keys are the trust, and a hint is the signer's own label.
type keyMaterial struct {
	*root.BaseTrustedMaterial
	key root.TimeConstrainedVerifier
}

func (k keyMaterial) PublicKeyVerifier(string) (root.TimeConstrainedVerifier, error) {
	return k.key, nil
}

func (k keyMaterial) PublicKeyVerifiers() []root.TimeConstrainedVerifier {
	return []root.TimeConstrainedVerifier{k.key}
}

func verifyKeyed(ctx context.Context, entity verify.SignedEntity, artifact verify.ArtifactPolicyOption, p Policy, roots rootSource) (match, error) {
	if len(p.Keys) == 0 {
		return match{}, reject("the bundle is signed with a key and the gate lists no keys")
	}
	// A log entry the verifier cannot check is not the same as no log entry
	// (ADR 36): the bundle fails closed rather than passing with it ignored.
	var logged root.TrustedMaterial
	var opts = []verify.VerifierOption{verify.WithNoObserverTimestamps()}
	if entries, err := entity.TlogEntries(); err != nil {
		return match{}, reject("the bundle's transparency log entries are unreadable: %v", err)
	} else if len(entries) > 0 {
		tm, err := roots.TrustedMaterial(ctx)
		if err != nil {
			return match{}, reject("no trusted root available to verify its transparency log entry: %v", err)
		}
		logged = tm
		// The gate's key has no validity window, so no signing time is needed,
		// and Rekor v2 entries carry none (no integrated time, no signed entry
		// timestamp). The entry itself must still verify.
		opts = []verify.VerifierOption{verify.WithTransparencyLog(1), verify.WithNoObserverTimestamps()}
	}

	var reasons []string
	for i, pemKey := range p.Keys {
		pub, err := cryptoutils.UnmarshalPEMToPublicKey([]byte(pemKey))
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("gate key %d is not a usable public key: %v", i, err))
			continue
		}
		sv, err := signature.LoadVerifier(pub, crypto.SHA256)
		if err != nil {
			// A key the loader refuses is the gate's fault, and the client can
			// act on it, so it is a refusal and not a server error.
			reasons = append(reasons, fmt.Sprintf("gate key %d cannot verify signatures: %v", i, err))
			continue
		}
		var tm root.TrustedMaterial = keyMaterial{key: root.NewExpiringKey(sv, time.Time{}, time.Time{})}
		if logged != nil {
			tm = root.TrustedMaterialCollection{tm, logged}
		}
		v, err := verify.NewVerifier(tm, opts...)
		if err != nil {
			return match{}, fmt.Errorf("configuring the Sigstore verifier: %w", err)
		}
		res, err := v.Verify(entity, verify.NewPolicy(artifact, verify.WithKey()))
		if err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		if err := requireSignatureKind(res); err != nil {
			return match{}, err
		}
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			return match{}, fmt.Errorf("gate key %d: encoding for its fingerprint: %w", i, err)
		}
		sum := sha256.Sum256(der)
		return match{KeyID: "sha256:" + hex.EncodeToString(sum[:]), SignedAt: signedAt(res)}, nil
	}
	return match{}, reject("signature does not verify against any key the gate lists: %s", strings.Join(reasons, "; "))
}
