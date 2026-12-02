//go:build integration

package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/signature/options"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/spj/sindri/internal/sigverify"
	"github.com/spj/sindri/internal/testsupport"
)

// sigKey is a cosign-style key pair: the private half signs, the PEM of the
// public half goes into the gate.
type sigKey struct {
	priv *ecdsa.PrivateKey
	pem  string
}

func newSigKey(t *testing.T) sigKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return sigKey{priv: priv, pem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}
}

// yamlQuoted renders a PEM as a YAML double-quoted scalar.
func yamlQuoted(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// signatureBundle is what `cosign sign --key` produces in the new bundle
// format: a message signature over the image manifest's digest.
func signatureBundle(t *testing.T, k sigKey, imageDigest string) []byte {
	t.Helper()
	d, err := digest.Parse(imageDigest)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := hex.DecodeString(d.Encoded())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := signature.LoadSigner(k.priv, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.SignMessage(nil, options.WithDigest(sum))
	if err != nil {
		t.Fatal(err)
	}
	pb := &protobundle.Bundle{
		MediaType: sigverify.BundleArtifactType,
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_PublicKey{PublicKey: &protocommon.PublicKeyIdentifier{Hint: "test"}},
		},
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: sum},
			Signature:     sig,
		}},
	}
	out, err := protojson.Marshal(pb)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// pushSignature pushes the bundle as an OCI 1.1 referrer of the image, as
// cosign does: an empty config, one bundle layer, a subject.
func (s *stack) pushSignature(repo, imageDigest string, bundle []byte) string {
	s.t.Helper()
	return s.pushReferrer(repo, imageDigest, sigverify.BundleArtifactType, bundle, "")
}

// referrerManifest is the manifest pushSignature pushes. note is an
// annotation, so that two referrers of the same bytes have different digests.
func (s *stack) referrerManifest(repo, imageDigest, layerType string, layer []byte, note string) []byte {
	s.t.Helper()
	head := s.request(http.MethodHead, "/v2/"+repo+"/manifests/"+imageDigest, nil, bearer(bootstrapToken))
	if head.status != http.StatusOK {
		s.t.Fatalf("HEAD subject in %s: %d", repo, head.status)
	}
	subjectSize := int64(0)
	if _, err := fmt.Sscan(head.header.Get("Content-Length"), &subjectSize); err != nil {
		s.t.Fatal(err)
	}
	m := ocispec.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		MediaType:    ocispec.MediaTypeImageManifest,
		ArtifactType: sigverify.BundleArtifactType,
		Config:       ocispec.DescriptorEmptyJSON,
		Layers:       []ocispec.Descriptor{{MediaType: layerType, Digest: digest.Digest(sha(layer)), Size: int64(len(layer))}},
		Subject:      &ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(imageDigest), Size: subjectSize},
	}
	if note != "" {
		m.Annotations = map[string]string{"note": note}
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		s.t.Fatal(err)
	}
	return manifest
}

func (s *stack) pushReferrer(repo, imageDigest, layerType string, layer []byte, note string) string {
	s.t.Helper()
	empty := []byte("{}")
	for _, blob := range [][]byte{empty, layer} {
		r := s.request(http.MethodPost, "/v2/"+repo+"/blobs/uploads/?digest="+sha(blob), bytes.NewReader(blob), bearer(bootstrapToken))
		if r.status != http.StatusCreated {
			s.t.Fatalf("pushing signature blob: %d %s", r.status, r.body)
		}
	}
	manifest := s.referrerManifest(repo, imageDigest, layerType, layer, note)
	ref := sha(manifest)
	r := s.request(http.MethodPut, "/v2/"+repo+"/manifests/"+ref, bytes.NewReader(manifest), func(req *http.Request) {
		req.Header.Set("Content-Type", ocispec.MediaTypeImageManifest)
		bearer(bootstrapToken)(req)
	})
	if r.status != http.StatusCreated {
		s.t.Fatalf("pushing signature manifest: %d %s", r.status, r.body)
	}
	return ref
}

type promoteOutcome struct {
	status int
	body   string
	Error  struct {
		Code       string `json:"code"`
		Violations []struct {
			Rule   string `json:"rule"`
			Reason string `json:"reason"`
		} `json:"violations"`
		Missing []string `json:"missing"`
	}
}

func (s *stack) tryPromote(subject, repo, stage string) promoteOutcome {
	s.t.Helper()
	r := s.request(http.MethodPost, "/api/v1/subjects/"+subject+"/promote",
		strings.NewReader(fmt.Sprintf(`{"repository":%q,"stage":%q,"reason":"signature test"}`, repo, stage)), bearer(bootstrapToken))
	out := promoteOutcome{status: r.status, body: string(r.body)}
	_ = json.Unmarshal(r.body, &out.Error)
	return out
}

func (o promoteOutcome) reasons() string {
	var all []string
	for _, v := range o.Error.Violations {
		all = append(all, v.Rule+": "+v.Reason)
	}
	return strings.Join(all, "\n")
}

func signatureStack(t *testing.T, gateKey sigKey) *stack {
	t.Helper()
	body := fmt.Sprintf(`
# --- desired
repos:
  docker: { protocol: oci }
  other:  { protocol: oci }
lifecycle:
  stages: [dev, prod, legacy]
  gates:
    prod:
      - signature: {keys: [%s]}
    legacy:
      - signature
`, yamlQuoted(gateKey.pem))
	return startServe(t, testsupport.DatabaseURL(t), body, nil)
}

func TestSignatureGate_KeySignatureFromTheRepositoryPromotes(t *testing.T) {
	k := newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "signed")
	manifestRef := s.pushSignature("docker", img, signatureBundle(t, k, img))

	if got := s.tryPromote(img, "docker", "prod"); got.status != http.StatusCreated {
		t.Fatalf("promote: %d %s, want 201", got.status, got.body)
	}

	// The verification is recorded as Sindri's own evidence, and the ledger names it.
	_, items := s.evidence(img)
	var verified []evidenceItem
	for _, it := range items {
		if it.Type == "signature" {
			verified = append(verified, it)
		}
	}
	if len(verified) != 1 {
		t.Fatalf("signature evidence = %+v, want exactly one", verified)
	}
	meta := map[string]string{}
	for k, v := range verified[0].Metadata {
		var str string
		if json.Unmarshal(v, &str) == nil {
			meta[k] = str
		}
	}
	if meta["producer"] != "sindri" || !strings.HasPrefix(meta["key_id"], "sha256:") || meta["bundle_manifest"] != manifestRef {
		t.Errorf("metadata = %v, want producer sindri, a key_id, and bundle_manifest %s", meta, manifestRef)
	}
	if ledger := s.ledger(img); !strings.Contains(ledger, "evidence_ids") {
		t.Errorf("the ledger does not show the evidence the gate read:\n%s", ledger)
	}
}

func TestSignatureGate_RefusesWhatItCannotVerify(t *testing.T) {
	signer, other := newSigKey(t), newSigKey(t)
	s := signatureStack(t, signer)

	cases := []struct {
		name       string
		setup      func() string
		wantReason string
	}{
		{"UnsignedImage", func() string { return s.push("docker", "unsigned", "unsigned") }, "no Sigstore bundle"},
		{"SignedWithAnotherKey", func() string {
			img := s.push("docker", "other-key", "other-key")
			s.pushSignature("docker", img, signatureBundle(t, other, img))
			return img
		}, "does not verify"},
		{"SignatureOverAnotherImage", func() string {
			img := s.push("docker", "swapped", "swapped")
			decoy := s.push("docker", "decoy", "decoy")
			s.pushSignature("docker", img, signatureBundle(t, signer, decoy))
			return img
		}, "does not verify"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			img := tc.setup()
			got := s.tryPromote(img, "docker", "prod")
			if got.status != http.StatusConflict || got.Error.Code != "GATE_FAILED" {
				t.Fatalf("promote: %d %s, want 409 GATE_FAILED", got.status, got.body)
			}
			if !strings.Contains(got.reasons(), tc.wantReason) || !strings.Contains(got.reasons(), "signature(") {
				t.Errorf("violations:\n%s\nwant a signature rule with %q", got.reasons(), tc.wantReason)
			}
			if _, items := s.evidence(img); len(items) != 0 {
				t.Errorf("a refused verification left evidence behind: %+v", items)
			}
		})
	}
}

// Invariant I2: the digest of a signature may be physically present, because
// another repository placed it, and still must not count.
func TestSignatureGate_SignaturePlacedOnlyInAnotherRepositoryDoesNotCount(t *testing.T) {
	k := newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "shared")
	if again := s.push("other", "1.0", "shared"); again != img {
		t.Fatalf("the same image has two digests: %s and %s", img, again)
	}
	s.pushSignature("other", img, signatureBundle(t, k, img))

	got := s.tryPromote(img, "docker", "prod")
	if got.status != http.StatusConflict || !strings.Contains(got.reasons(), "no Sigstore bundle") {
		t.Fatalf("promote in docker: %d %s, want 409 with no bundle placed", got.status, got.body)
	}
}

// ADR 36 amends ADR 32: a referrer is not evidence by itself, so the bare
// gate, which only checks presence, is still not satisfied by one.
func TestSignatureGate_ABareGateIsNotSatisfiedByAReferrer(t *testing.T) {
	k := newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "bare")
	s.pushSignature("docker", img, signatureBundle(t, k, img))

	got := s.tryPromote(img, "docker", "legacy")
	if got.status != http.StatusConflict || len(got.Error.Missing) != 1 || got.Error.Missing[0] != "signature" {
		t.Fatalf("promote: %d %s, want 409 missing [signature]", got.status, got.body)
	}
}

// Invariant I2: the evidence a verification records names the signer, and the
// bundle bytes are the signer's identity too. Both are visible only to a
// caller who can read the repository the signature was verified in, even when
// another repository holds the same image.
func TestSignatureGate_EvidenceIsVisibleOnlyToReadersOfTheVerifyingRepository(t *testing.T) {
	k := newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "leak")
	if again := s.push("other", "1.0", "leak"); again != img {
		t.Fatalf("the same image has two digests: %s and %s", img, again)
	}
	s.pushSignature("docker", img, signatureBundle(t, k, img))
	if got := s.tryPromote(img, "docker", "prod"); got.status != http.StatusCreated {
		t.Fatalf("promote: %d %s, want 201", got.status, got.body)
	}
	_, items := s.evidence(img)
	var evID string
	for _, it := range items {
		if it.Type == "signature" {
			evID = it.ID
		}
	}
	if evID == "" {
		t.Fatalf("no signature evidence recorded: %+v", items)
	}

	otherReader := s.issueToken(`{"name":"other-read","repository":"other","role":"read"}`)
	if r := s.request(http.MethodGet, "/v2/docker/referrers/"+img, nil, bearer(otherReader.Token)); r.status != http.StatusNotFound {
		t.Fatalf("referrers in docker for a reader of other: %d, want 404", r.status)
	}
	list := s.request(http.MethodGet, "/api/v1/subjects/"+img+"/evidence", nil, bearer(otherReader.Token))
	if list.status != http.StatusOK || strings.Contains(string(list.body), evID) || strings.Contains(string(list.body), "key_id") {
		t.Errorf("evidence list for a reader of other: %d %s, want no signature evidence", list.status, list.body)
	}
	if r := s.request(http.MethodGet, "/api/v1/subjects/"+img+"/evidence/"+evID, nil, bearer(otherReader.Token)); r.status != http.StatusNotFound {
		t.Errorf("evidence bytes for a reader of other: %d, want 404", r.status)
	}

	dockerReader := s.issueToken(`{"name":"docker-read","repository":"docker","role":"read"}`)
	list = s.request(http.MethodGet, "/api/v1/subjects/"+img+"/evidence", nil, bearer(dockerReader.Token))
	if list.status != http.StatusOK || !strings.Contains(string(list.body), evID) {
		t.Errorf("evidence list for a reader of docker: %d %s, want the signature evidence", list.status, list.body)
	}
	if r := s.request(http.MethodGet, "/api/v1/subjects/"+img+"/evidence/"+evID, nil, bearer(dockerReader.Token)); r.status != http.StatusOK {
		t.Errorf("evidence bytes for a reader of docker: %d, want 200", r.status)
	}
}

// A verification made in one repository is that repository's: a bare gate in
// another repository holding the same image is not satisfied by it.
func TestSignatureGate_ABareGateDoesNotReadAnotherRepositorysVerification(t *testing.T) {
	k := newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "scoped")
	s.push("other", "1.0", "scoped")
	s.pushSignature("docker", img, signatureBundle(t, k, img))
	if got := s.tryPromote(img, "docker", "prod"); got.status != http.StatusCreated {
		t.Fatalf("promote in docker: %d %s, want 201", got.status, got.body)
	}
	if got := s.tryPromote(img, "docker", "legacy"); got.status != http.StatusCreated {
		t.Fatalf("bare gate in docker: %d %s, want 201 from the verification made there", got.status, got.body)
	}
	got := s.tryPromote(img, "other", "legacy")
	if got.status != http.StatusConflict || len(got.Error.Missing) != 1 || got.Error.Missing[0] != "signature" {
		t.Fatalf("bare gate in other: %d %s, want 409 missing [signature]", got.status, got.body)
	}
}

// sortsLast signs until the referrer manifest of the bundle has a digest
// above every one in others, so that the digest-ordered listing the first
// implementation used would put it past any cap.
func (s *stack) sortsLast(repo, img string, k sigKey, others []string) []byte {
	s.t.Helper()
	for i := 0; i < 2000; i++ {
		b := signatureBundle(s.t, k, img)
		ref := sha(s.referrerManifest(repo, img, sigverify.BundleArtifactType, b, ""))
		last := true
		for _, o := range others {
			if o > ref {
				last = false
				break
			}
		}
		if last {
			return b
		}
	}
	s.t.Fatal("no signature sorted after the others")
	return nil
}

// A pusher can fill a subject's referrers with junk. Junk that is not even a
// bundle must not crowd the real signature out, and when so many bundles exist
// that some are not read, the violation says so.
func TestSignatureGate_JunkReferrersDoNotCrowdOutTheSignature(t *testing.T) {
	k := newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "junk")
	type junk struct {
		layer []byte
		note  string
	}
	var all []junk
	var digests []string
	for i := 0; i < 25; i++ {
		j := junk{layer: []byte(fmt.Sprintf("junk %d", i)), note: fmt.Sprint(i)}
		all = append(all, j)
		digests = append(digests, sha(s.referrerManifest("docker", img, "text/plain", j.layer, j.note)))
	}
	s.pushSignature("docker", img, s.sortsLast("docker", img, k, digests))
	for _, j := range all {
		s.pushReferrer("docker", img, "text/plain", j.layer, j.note)
	}
	if got := s.tryPromote(img, "docker", "prod"); got.status != http.StatusCreated {
		t.Fatalf("promote with 25 junk referrers: %d %s, want 201", got.status, got.body)
	}
}

func TestSignatureGate_SaysWhenItDidNotReadEveryBundle(t *testing.T) {
	k, other := newSigKey(t), newSigKey(t)
	s := signatureStack(t, k)
	img := s.push("docker", "1.0", "crowded")
	type decoy struct {
		bundle []byte
		note   string
	}
	var all []decoy
	var digests []string
	for i := 0; i < sigverify.MaxCandidates; i++ {
		d := decoy{bundle: signatureBundle(t, other, img), note: fmt.Sprint(i)}
		all = append(all, d)
		digests = append(digests, sha(s.referrerManifest("docker", img, sigverify.BundleArtifactType, d.bundle, d.note)))
	}
	s.pushSignature("docker", img, s.sortsLast("docker", img, k, digests))
	for _, d := range all {
		s.pushReferrer("docker", img, sigverify.BundleArtifactType, d.bundle, d.note)
	}
	got := s.tryPromote(img, "docker", "prod")
	if got.status != http.StatusConflict || !strings.Contains(got.reasons(), "more than 20 signature referrers; only the newest 20 were checked") {
		t.Fatalf("promote: %d %s, want 409 saying only the newest 20 were checked", got.status, got.body)
	}
}
