package model

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// RepoType names how a repository participates in resolution.
type RepoType string

const (
	// RepoTypeHosted holds first-party artifacts.
	RepoTypeHosted RepoType = "hosted"
	// RepoTypeProxy mirrors an upstream on miss.
	RepoTypeProxy RepoType = "proxy"
	// RepoTypeVirtual resolves an ordered member list.
	RepoTypeVirtual RepoType = "virtual"
)

// Protocol names a package ecosystem.
type Protocol string

const (
	// ProtocolOCI is the OCI distribution protocol.
	ProtocolOCI Protocol = "oci"
	// ProtocolPyPI is the Python package index protocol.
	ProtocolPyPI Protocol = "pypi"
	// ProtocolNPM is the npm registry protocol.
	ProtocolNPM Protocol = "npm"
	// ProtocolHuggingFace is the Hugging Face Hub protocol (ADR 37).
	ProtocolHuggingFace Protocol = "huggingface"
)

// Protocols lists every protocol this build serves, in the order the UI shows
// them. Adding a protocol means adding its constant and listing it here; the
// configuration loader accepts exactly these, and the UI's presenter test
// fails for any listed protocol without a presenter.
func Protocols() []Protocol {
	return []Protocol{ProtocolOCI, ProtocolPyPI, ProtocolNPM, ProtocolHuggingFace}
}

// CredentialKind says how an upstream credential authenticates. A kind is not a
// secret, so the reconciler and the API may see it (ADR 27).
type CredentialKind string

const (
	// CredentialBasic is a username and password, sent as HTTP Basic.
	CredentialBasic CredentialKind = "basic"
	// CredentialToken is a static token, sent as HTTP Bearer.
	CredentialToken CredentialKind = "token"
)

// ManagedBy records whether a repository row is owned by config reconcile or
// the management API. The two must never fight over the same row (M7).
type ManagedBy string

const (
	// ManagedByAPI means the row was created through /api/v1.
	ManagedByAPI ManagedBy = "api"
	// ManagedByConfig means the row is owned by the reconciler.
	ManagedByConfig ManagedBy = "config"
)

// Repository is a named placement namespace.
type Repository struct {
	ID        string
	Name      string
	Type      RepoType
	Protocol  Protocol
	Locked    bool
	ManagedBy ManagedBy
	CreatedAt time.Time

	// Namespace is the owning team for a repository declared in a team's
	// manifest, and empty for an organisation repository.
	Namespace string
	// Source records which reconciler trigger owns a config-managed row:
	// SourceFile (serve --config) or SourceApply (sindri apply).
	Source string
	// Orphaned says that sindri.yaml declared this repository once and no longer
	// lists it. Only then may the management API delete it (ADR 17).
	Orphaned bool
	// Access lists the groups that may read and write. It travels on the
	// repository row so authorizing a request needs no second lookup.
	Access Access
	// Lifecycle restricts promotion to the listed stages. Nil means every
	// stage. Only hosted repositories carry it (invariant I4).
	Lifecycle *RepoLifecycle
}

// The reconciler triggers that can own a config-managed repository. The two
// never fight over a row: each refuses to change one the other owns.
const (
	SourceFile  = "file"
	SourceApply = "apply"
)

// Access lists group grants. Write implies read.
type Access struct {
	Read  []string `json:"read,omitempty"`
	Write []string `json:"write,omitempty"`
}

// RepoLifecycle restricts which stages a hosted repository promotes into.
type RepoLifecycle struct {
	Stages []string `json:"stages"`
}

// AllowsStage reports whether promotion into stage is permitted. A nil
// restriction permits every stage.
func (l *RepoLifecycle) AllowsStage(stage string) bool {
	if l == nil {
		return true
	}
	for _, s := range l.Stages {
		if s == stage {
			return true
		}
	}
	return false
}

// Package is a named artifact family inside a repository.
type Package struct {
	ID             string
	RepoID         string
	NormalizedName string
	DisplayName    string
}

// Version is one published version of a package.
type Version struct {
	ID        string
	PackageID string
	Version   string
}

// File is a named placement of a blob under a version.
type File struct {
	ID        string
	VersionID string
	Digest    Digest
	Filename  string
	MediaType string
	Size      int64
}

// SubjectKind classifies a subject by what its digest names.
type SubjectKind string

const (
	// SubjectKindOCIManifest is an OCI image manifest.
	SubjectKindOCIManifest SubjectKind = "oci-manifest"
	// SubjectKindOCIIndex is an OCI image index (multi-arch).
	SubjectKindOCIIndex SubjectKind = "oci-index"
	// SubjectKindPyPIDist is a wheel or sdist.
	SubjectKindPyPIDist SubjectKind = "pypi-dist"
	// SubjectKindNPMTarball is an npm package tarball.
	SubjectKindNPMTarball SubjectKind = "npm-tarball"
	// SubjectKindHFCommit is a Hugging Face commit: the canonical manifest of a
	// tree, whose sha256 is the subject digest (ADR 37).
	SubjectKindHFCommit SubjectKind = "hf-commit"
	// SubjectKindFile is a file published through the management API.
	SubjectKindFile SubjectKind = "file"
)

// Provenance source types: which publish path recorded the claim.
const (
	ProvenanceOCIPush    = "oci-push"
	ProvenancePyPIUpload = "pypi-upload"
	ProvenanceNPMPublish = "npm-publish"
	ProvenanceHFCommit   = "hf-commit"
	ProvenanceAPIPublish = "api-publish"
)

// Headers a publisher may send to state where an artifact came from. They are
// recorded as claims; v1 does not verify them (ADR 16).
const (
	HeaderSourceRef = "X-Sindri-Source-Ref"
	HeaderBuildRef  = "X-Sindri-Build-Ref"
)

// Provenance is what a publisher stated about an artifact's origin at push
// time: the source repository and the build that produced it.
type Provenance struct {
	SourceType string
	SourceRef  string
	BuildRef   string
}

// ErrInvalidProvenance means a provenance header holds a value the database
// cannot store: bytes that are not valid UTF-8, or a NUL. The message names the
// header and never quotes the value.
var ErrInvalidProvenance = errors.New("invalid provenance header")

// CheckProvenanceValue refuses a provenance value the database cannot store: one
// that is not valid UTF-8 or holds a NUL. name says where the value came from (a
// header or an annotation) and is the only thing the error quotes.
func CheckProvenanceValue(name, value string) error {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return fmt.Errorf("%w: %s must be valid UTF-8 without NUL bytes", ErrInvalidProvenance, name)
	}
	return nil
}

// HeaderProvenance builds a provenance claim from request headers. get is a
// header lookup such as http.Header.Get, taken as a function so this package
// stays free of the HTTP layer. A value that is not valid UTF-8 or holds a NUL
// is refused, so a publish fails with a client error before any bytes are
// stored rather than at the provenance insert after them.
func HeaderProvenance(sourceType string, get func(string) string) (Provenance, error) {
	sourceRef := strings.TrimSpace(get(HeaderSourceRef))
	buildRef := strings.TrimSpace(get(HeaderBuildRef))
	for _, h := range []struct{ name, value string }{
		{HeaderSourceRef, sourceRef},
		{HeaderBuildRef, buildRef},
	} {
		if err := CheckProvenanceValue(h.name, h.value); err != nil {
			return Provenance{}, err
		}
	}
	return Provenance{SourceType: sourceType, SourceRef: sourceRef, BuildRef: buildRef}, nil
}

// EvidenceType names what an evidence document attests to. v1 stores and gates
// on the presence of a type; it does not interpret the document (ADR 16).
type EvidenceType string

const (
	// EvidenceSBOM is a software bill of materials.
	EvidenceSBOM EvidenceType = "sbom"
	// EvidenceSignature is a signature over the subject.
	EvidenceSignature EvidenceType = "signature"
	// EvidenceScan is a vulnerability scan report.
	EvidenceScan EvidenceType = "scan"
	// EvidenceAttestation is an in-toto or similar attestation.
	EvidenceAttestation EvidenceType = "attestation"
)

// Valid reports whether t is one of the evidence types v1 accepts.
func (t EvidenceType) Valid() bool {
	switch t {
	case EvidenceSBOM, EvidenceSignature, EvidenceScan, EvidenceAttestation:
		return true
	default:
		return false
	}
}
