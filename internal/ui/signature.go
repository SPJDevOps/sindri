package ui

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/model"
)

// The signature state of the verdict strip has three values, and only the first
// is a claim Sindri made. A client can attach "signature" evidence and push a
// Sigstore bundle as a referrer, so neither of those is trust (ADR 29, ADR 32).
// Only a row Sindri's own promotion wrote after it verified the bundle counts.
const (
	signatureVerified = "verified"
	signaturePresent  = "present"
	signatureUnsigned = "unsigned"
)

// signatureView is the signature pill. State is empty when the strip draws no
// signature pill at all (a repository that is not OCI). Signer names who signed
// when State is verified.
type signatureView struct {
	State  string
	Signer string
}

// signatureMetadata is what lifecycle.recordSignature writes.
type signatureMetadata struct {
	Producer string `json:"producer"`
	Verified string `json:"verified"`
	KeyID    string `json:"key_id"`
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
}

// signatureOf derives the state for one repository. A verified row is the
// newest signature evidence with producer sindri and verified true that was
// made in repoID; evidence made in another repository says nothing here. With no
// such row, a Sigstore bundle referrer in the repository reads "present", which
// is deliberately not "verified".
func signatureOf(evs []evidence.Evidence, repoID uuid.UUID, bundleReferrer bool) signatureView {
	var (
		newest time.Time
		meta   signatureMetadata
		found  bool
	)
	for _, ev := range evs {
		if ev.Type != model.EvidenceSignature || repoID == uuid.Nil || ev.RepoID != repoID || len(ev.Metadata) == 0 {
			continue
		}
		var m signatureMetadata
		if err := json.Unmarshal(ev.Metadata, &m); err != nil || m.Producer != "sindri" || m.Verified != "true" {
			continue
		}
		if !found || ev.CreatedAt.After(newest) {
			newest, meta, found = ev.CreatedAt, m, true
		}
	}
	switch {
	case found:
		return signatureView{State: signatureVerified, Signer: signerOf(meta)}
	case bundleReferrer:
		return signatureView{State: signaturePresent}
	default:
		return signatureView{State: signatureUnsigned}
	}
}

// signerOf names who signed: the certificate identity and its issuer for a
// keyless signature, else the key id.
func signerOf(m signatureMetadata) string {
	switch {
	case m.Subject != "" && m.Issuer != "":
		return m.Subject + " via " + m.Issuer
	case m.Subject != "":
		return m.Subject
	case m.KeyID != "":
		return "key " + strings.TrimSpace(m.KeyID)
	default:
		return ""
	}
}
