package sigverify

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/signature/options"

	"github.com/spj/sindri/internal/model"
)

const (
	testIssuer  = "https://token.example.invalid"
	testSubject = "ci@example.invalid"
)

// rootsFunc adapts a function to the trust-root source.
type rootsFunc func(context.Context) (root.TrustedMaterial, error)

func (f rootsFunc) TrustedMaterial(ctx context.Context) (root.TrustedMaterial, error) { return f(ctx) }

// withoutCT hides the CT logs of a virtual Sigstore: its certificates carry no
// SCT, which the verifier requires whenever the root lists CT logs, as the
// public-good root does.
type withoutCT struct{ root.TrustedMaterial }

func (withoutCT) CTLogs() map[string]*root.TransparencyLog { return nil }

func rootOf(tm root.TrustedMaterial) rootsFunc {
	return func(context.Context) (root.TrustedMaterial, error) { return tm, nil }
}

func noRoot() rootsFunc {
	return func(context.Context) (root.TrustedMaterial, error) {
		return nil, errors.New("tuf mirror unreachable")
	}
}

// manifest stands in for the bytes of the image manifest being signed.
var manifest = []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)

func manifestDigest(b []byte) model.Digest {
	sum := sha256.Sum256(b)
	return model.NewDigest(model.AlgorithmSHA256, sum[:])
}

func newVirtual(t *testing.T) *ca.VirtualSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

type keyPair struct {
	priv *ecdsa.PrivateKey
	pem  string
}

func newKey(t *testing.T) keyPair {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return keyPair{priv: priv, pem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}
}

// keyBundle signs the digest of artifact the way `cosign sign --key` does and
// wraps it in a v0.3 bundle. withTlog adds a log entry the verifier cannot
// check without a trusted root.
func keyBundle(t *testing.T, k keyPair, artifact []byte, withTlog bool) *bundle.Bundle {
	t.Helper()
	signer, err := signature.LoadSigner(k.priv, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(artifact)
	sig, err := signer.SignMessage(nil, options.WithDigest(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	pb := &protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle.v0.3+json",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_PublicKey{PublicKey: &protocommon.PublicKeyIdentifier{Hint: "ignored"}},
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: digest[:]},
			Signature:     sig,
		}},
	}
	if withTlog {
		pb.VerificationMaterial.TlogEntries = []*protorekor.TransparencyLogEntry{{
			LogIndex:       1,
			LogId:          &protocommon.LogId{KeyId: []byte("log")},
			KindVersion:    &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"},
			IntegratedTime: 1,
			InclusionProof: &protorekor.InclusionProof{LogIndex: 1, RootHash: []byte("r"), TreeSize: 2, Hashes: [][]byte{[]byte("h")}, Checkpoint: &protorekor.Checkpoint{Envelope: "x"}},
			CanonicalizedBody: []byte(`{"apiVersion":"0.0.1","kind":"hashedrekord","spec":{` +
				`"data":{"hash":{"algorithm":"sha256","value":"` + hex.EncodeToString(digest[:]) + `"}},` +
				`"signature":{"content":"` + base64.StdEncoding.EncodeToString(sig) + `","publicKey":{"content":"` + base64.StdEncoding.EncodeToString([]byte(k.pem)) + `"}}}}`),
		}}
	}
	b, err := bundle.NewBundle(pb)
	if err != nil {
		t.Fatalf("building the key bundle: %v", err)
	}
	return b
}

func reasonOf(t *testing.T, err error) string {
	t.Helper()
	var rej *rejection
	if !errors.As(err, &rej) {
		t.Fatalf("err = %v, want a rejection", err)
	}
	return rej.reason
}

func TestVerifyEntity_Keyless(t *testing.T) {
	vs := newVirtual(t)
	other := newVirtual(t)
	subject := manifestDigest(manifest)

	signed, err := vs.Sign(testSubject, testIssuer, manifest)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := other.Sign(testSubject, testIssuer, manifest)
	if err != nil {
		t.Fatal(err)
	}
	exact := Identity{Issuer: testIssuer, Subject: testSubject}

	cases := []struct {
		name       string
		entity     verify.SignedEntity
		subject    model.Digest
		policy     Policy
		roots      rootsFunc
		wantReason string // empty means it verifies
	}{
		{"ExactIdentityMatches", signed, subject, Policy{Identities: []Identity{exact}}, rootOf(withoutCT{vs}), ""},
		{"RegExpMatchesTheWholeSubject", signed, subject, Policy{Identities: []Identity{{Issuer: testIssuer, SubjectRegExp: `ci@example\.invalid`}}}, rootOf(withoutCT{vs}), ""},
		{"RegExpWithAlternationIsStillAnchored", signed, subject, Policy{Identities: []Identity{{Issuer: testIssuer, SubjectRegExp: `nobody@x|ci@example\.invalid`}}}, rootOf(withoutCT{vs}), ""},
		{"RegExpMatchingOnlyAPrefixDoesNotMatch", signed, subject, Policy{Identities: []Identity{{Issuer: testIssuer, SubjectRegExp: `ci@example`}}}, rootOf(withoutCT{vs}), "certificate identity does not match"},
		{"SecondIdentityMayMatch", signed, subject, Policy{Identities: []Identity{{Issuer: testIssuer, Subject: "someone@else"}, exact}}, rootOf(withoutCT{vs}), ""},
		{"WrongSubject", signed, subject, Policy{Identities: []Identity{{Issuer: testIssuer, Subject: "mallory@example.invalid"}}}, rootOf(withoutCT{vs}), "certificate identity does not match"},
		{"WrongIssuer", signed, subject, Policy{Identities: []Identity{{Issuer: "https://other.invalid", Subject: testSubject}}}, rootOf(withoutCT{vs}), "certificate identity does not match"},
		{"SignatureOverAnotherImage", signed, manifestDigest([]byte("another image")), Policy{Identities: []Identity{exact}}, rootOf(withoutCT{vs}), "signature does not verify"},
		{"CertificateFromAnUntrustedCA", forged, subject, Policy{Identities: []Identity{exact}}, rootOf(withoutCT{vs}), "signature does not verify"},
		{"NoTrustedRootAvailable", signed, subject, Policy{Identities: []Identity{exact}}, noRoot(), "no trusted root available"},
		{"GateListsOnlyKeys", signed, subject, Policy{Keys: []string{newKey(t).pem}}, rootOf(withoutCT{vs}), "gate lists no identities"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := verifyEntity(context.Background(), tc.entity, tc.subject, tc.policy, tc.roots)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("verifyEntity: %v", err)
				}
				if m.Issuer != testIssuer || m.Subject != testSubject || m.KeyID != "" {
					t.Errorf("match = %+v, want the certificate's issuer and subject", m)
				}
				if m.SignedAt.IsZero() || time.Since(m.SignedAt) > time.Hour || time.Until(m.SignedAt) > 10*time.Minute {
					t.Errorf("SignedAt = %v, want the verified timestamp of the signature", m.SignedAt)
				}
				return
			}
			if got := reasonOf(t, err); !strings.Contains(got, tc.wantReason) {
				t.Errorf("reason = %q, want it to mention %q", got, tc.wantReason)
			}
		})
	}
}

func TestVerifyEntity_Keys(t *testing.T) {
	signer, other := newKey(t), newKey(t)
	subject := manifestDigest(manifest)
	good := keyBundle(t, signer, manifest, false)
	withLog := keyBundle(t, signer, manifest, true)
	vs := newVirtual(t)

	cases := []struct {
		name       string
		entity     verify.SignedEntity
		subject    model.Digest
		policy     Policy
		roots      rootsFunc
		wantReason string
	}{
		{"KeyMatchesWithoutAnyTrustedRoot", good, subject, Policy{Keys: []string{signer.pem}}, noRoot(), ""},
		{"SecondKeyMayMatch", good, subject, Policy{Keys: []string{other.pem, signer.pem}}, noRoot(), ""},
		{"WrongKey", good, subject, Policy{Keys: []string{other.pem}}, noRoot(), "signature does not verify"},
		{"SignatureOverAnotherImage", good, manifestDigest([]byte("another image")), Policy{Keys: []string{signer.pem}}, noRoot(), "signature does not verify"},
		{"GateListsOnlyIdentities", good, subject, Policy{Identities: []Identity{{Issuer: testIssuer, Subject: testSubject}}}, noRoot(), "gate lists no keys"},
		{"LogEntryCannotBeCheckedWithoutARoot", withLog, subject, Policy{Keys: []string{signer.pem}}, noRoot(), "no trusted root available to verify its transparency log entry"},
		{"LogEntryThatDoesNotVerifyIsRefused", withLog, subject, Policy{Keys: []string{signer.pem}}, rootOf(withoutCT{vs}), "does not verify"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := verifyEntity(context.Background(), tc.entity, tc.subject, tc.policy, tc.roots)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("verifyEntity: %v", err)
				}
				if m.Issuer != "" || m.Subject != "" || !strings.HasPrefix(m.KeyID, "sha256:") {
					t.Errorf("match = %+v, want a key fingerprint and no identity", m)
				}
				return
			}
			if got := reasonOf(t, err); !strings.Contains(got, tc.wantReason) {
				t.Errorf("reason = %q, want it to mention %q", got, tc.wantReason)
			}
		})
	}
}

func TestVerifyEntity_AKeyBundleIsNotAcceptedForAnIdentityAndViceVersa(t *testing.T) {
	vs := newVirtual(t)
	k := newKey(t)
	signed, err := vs.Sign(testSubject, testIssuer, manifest)
	if err != nil {
		t.Fatal(err)
	}
	subject := manifestDigest(manifest)
	// A certificate-signed bundle presented to a gate that lists a key that happens
	// to be the certificate's own key must not pass as a key signature.
	if _, err := verifyEntity(context.Background(), signed, subject, Policy{Keys: []string{k.pem}}, rootOf(withoutCT{vs})); err == nil {
		t.Fatal("a certificate bundle satisfied a key-only gate")
	}
	if _, err := verifyEntity(context.Background(), keyBundle(t, k, manifest, false), subject,
		Policy{Identities: []Identity{{Issuer: testIssuer, Subject: testSubject}}}, rootOf(withoutCT{vs})); err == nil {
		t.Fatal("a key bundle satisfied an identity-only gate")
	}
}

func TestParseBundle_Rejects(t *testing.T) {
	cases := []struct {
		name string
		data string
		want string
	}{
		{"NotJSON", `nope`, "not a Sigstore bundle"},
		{"WrongMediaType", `{"mediaType":"application/json"}`, "not a Sigstore bundle"},
		{"EmptyBundle", `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`, "not a Sigstore bundle"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseBundle([]byte(tc.data))
			if got := reasonOf(t, err); !strings.Contains(got, tc.want) {
				t.Errorf("reason = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

func TestParseBundle_RoundTripsAKeyBundle(t *testing.T) {
	k := newKey(t)
	b := keyBundle(t, k, manifest, false)
	raw, err := b.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseBundle(raw)
	if err != nil {
		t.Fatalf("parseBundle: %v", err)
	}
	if _, err := verifyEntity(context.Background(), parsed, manifestDigest(manifest), Policy{Keys: []string{k.pem}}, noRoot()); err != nil {
		t.Fatalf("verifying the parsed bundle: %v", err)
	}
}

func statement(subject model.Digest, predicateType string) []byte {
	return []byte(`{"_type":"https://in-toto.io/Statement/v1","subject":[{"digest":{"sha256":"` + subject.Hex() +
		`"}}],"predicateType":"` + predicateType + `","predicate":{}}`)
}

// cosign 3 signs a DSSE envelope holding an in-toto statement of its sign
// predicate; any other predicate is an attestation, not a signature.
func TestVerifyEntity_DSSEStatements(t *testing.T) {
	vs := newVirtual(t)
	subject := manifestDigest(manifest)
	policy := Policy{Identities: []Identity{{Issuer: testIssuer, Subject: testSubject}}}
	cases := []struct {
		name       string
		predicate  string
		subject    model.Digest
		wantReason string
	}{
		{"CosignSignStatementIsASignature", CosignSignPredicate, subject, ""},
		{"ProvenanceStatementIsNotASignature", "https://slsa.dev/provenance/v1", subject, "attestation"},
		{"StatementAboutAnotherImage", CosignSignPredicate, manifestDigest([]byte("other")), "signature does not verify"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entity, err := vs.Attest(testSubject, testIssuer, statement(tc.subject, tc.predicate))
			if err != nil {
				t.Fatal(err)
			}
			_, err = verifyEntity(context.Background(), entity, subject, policy, rootOf(withoutCT{vs}))
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("verifyEntity: %v", err)
				}
				return
			}
			if got := reasonOf(t, err); !strings.Contains(got, tc.wantReason) {
				t.Errorf("reason = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

// keyBundleLogged is a key-signed bundle whose hashedrekord entry the virtual
// Rekor really signs. Rekor v1 entries carry a signed entry timestamp and an
// integrated time (withPromise); Rekor v2 entries carry neither, only an
// inclusion proof with a signed checkpoint.
func keyBundleLogged(t *testing.T, vs *ca.VirtualSigstore, k keyPair, artifact []byte, withPromise bool) *bundle.Bundle {
	t.Helper()
	b := keyBundle(t, k, artifact, false)
	sc, err := b.SignatureContent()
	if err != nil {
		t.Fatal(err)
	}
	msg := sc.MessageSignatureContent()
	body := []byte(`{"apiVersion":"0.0.1","kind":"hashedrekord","spec":{` +
		`"data":{"hash":{"algorithm":"sha256","value":"` + hex.EncodeToString(msg.Digest()) + `"}},` +
		`"signature":{"content":"` + base64.StdEncoding.EncodeToString(msg.Signature()) + `","publicKey":{"content":"` + base64.StdEncoding.EncodeToString([]byte(k.pem)) + `"}}}}`)
	logID, err := vs.RekorLogID()
	if err != nil {
		t.Fatal(err)
	}
	logIDRaw, err := hex.DecodeString(logID)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := vs.GetInclusionProof(body)
	if err != nil {
		t.Fatal(err)
	}
	rootHash, err := hex.DecodeString(*proof.RootHash)
	if err != nil {
		t.Fatal(err)
	}
	entry := &protorekor.TransparencyLogEntry{
		LogIndex:    *proof.LogIndex,
		LogId:       &protocommon.LogId{KeyId: logIDRaw},
		KindVersion: &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"},
		InclusionProof: &protorekor.InclusionProof{
			LogIndex: *proof.LogIndex, RootHash: rootHash, TreeSize: *proof.TreeSize,
			Checkpoint: &protorekor.Checkpoint{Envelope: *proof.Checkpoint},
		},
		CanonicalizedBody: body,
	}
	if withPromise {
		integrated := time.Now().Add(time.Minute).Unix()
		set, err := vs.RekorSignPayload(tlog.RekorPayload{
			Body: base64.StdEncoding.EncodeToString(body), IntegratedTime: integrated, LogIndex: *proof.LogIndex, LogID: logID,
		})
		if err != nil {
			t.Fatal(err)
		}
		entry.IntegratedTime = integrated
		entry.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: set}
	}
	pb := b.Bundle
	pb.VerificationMaterial.TlogEntries = []*protorekor.TransparencyLogEntry{entry}
	out, err := bundle.NewBundle(pb)
	if err != nil {
		t.Fatalf("building the logged key bundle: %v", err)
	}
	return out
}

// A key signature with a log entry verifies when the root lists the log, with
// or without an integrated time: Rekor v2 entries have none, and the signing
// time then comes from the log's checkpoint, as it does for keyless bundles.
func TestVerifyEntity_KeyBundleWithAVerifiableLogEntry(t *testing.T) {
	signer := newKey(t)
	subject := manifestDigest(manifest)
	vs := newVirtual(t)
	cases := []struct {
		name        string
		withPromise bool
	}{
		{"RekorV1EntryWithIntegratedTime", true},
		{"RekorV2EntryWithoutIntegratedTime", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entity := keyBundleLogged(t, vs, signer, manifest, tc.withPromise)
			m, err := verifyEntity(context.Background(), entity, subject, Policy{Keys: []string{signer.pem}}, rootOf(withoutCT{vs}))
			if err != nil {
				t.Fatalf("verifyEntity: %v", err)
			}
			if !strings.HasPrefix(m.KeyID, "sha256:") {
				t.Errorf("match = %+v, want a key fingerprint", m)
			}
		})
	}
}

// A gate key the verifier cannot load is a refusal the client can read, not a
// failure of the server: the promotion is a gate violation, never a 500.
func TestVerifyEntity_AKeyTheVerifierCannotLoadIsAViolation(t *testing.T) {
	signer := newKey(t)
	x, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(x.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	x25519 := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	entity := keyBundle(t, signer, manifest, false)
	subject := manifestDigest(manifest)

	for _, tc := range []struct {
		name string
		keys []string
	}{
		{"OnlyKeyIsX25519", []string{x25519}},
		{"OnlyKeyIsNotPEM", []string{"not a key"}},
		{"AnotherKeyStillMatches", []string{x25519, signer.pem}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := verifyEntity(context.Background(), entity, subject, Policy{Keys: tc.keys}, noRoot())
			if tc.name == "AnotherKeyStillMatches" {
				if err != nil {
					t.Fatalf("verifyEntity: %v, want the usable key to match", err)
				}
				return
			}
			if got := reasonOf(t, err); !strings.Contains(got, "key") {
				t.Errorf("reason = %q (match %+v), want it to name the unusable key", got, m)
			}
		})
	}
}
