package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/sigverify"
)

// signatureOutcome is the result of verifying one signature rule before the
// promotion's transaction: a Result when it verified, else the violation.
type signatureOutcome struct {
	result    sigverify.Result
	verified  bool
	violation GateViolation
}

// evidenceCreator is who the ledger names as the creator of a verification
// Sindri ran itself.
const evidenceCreator = "sindri"

// signatureMediaType is the media type recorded on the evidence: the bundle
// is its body.
const signatureMediaType = sigverify.BundleArtifactType

func (r *SignatureRule) policy() sigverify.Policy {
	p := sigverify.Policy{Keys: r.Keys}
	for _, id := range r.Identities {
		p.Identities = append(p.Identities, sigverify.Identity{Issuer: id.Issuer, Subject: id.Subject, SubjectRegExp: id.SubjectRegExp})
	}
	return p
}

// verifySignatures runs every signature rule of the stage against the subject's
// referrers in the repository, outside any transaction. It returns nothing when
// the stage, the repository, or its gates cannot be found: the transaction that
// follows reports those. A signature that does not verify is an outcome
// carrying a violation, keyed by the rule.
//
// A verifier failure (not a refusal) is an error when a promotion is being
// attempted, so the promotion fails closed. When readOnly is set (the artifact
// page's assessment) it is instead reported as a failing gate reason: an
// object-store or verifier problem must not hide the whole artifact page.
func (s *Service) verifySignatures(ctx context.Context, p ChangeParams, readOnly bool) (map[string]signatureOutcome, error) {
	stage, err := s.q.GetStageByName(ctx, p.Stage)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("looking up stage %s: %w", p.Stage, err)
	}
	gates, err := s.q.ListGatesForStage(ctx, stage.ID)
	if err != nil {
		return nil, fmt.Errorf("loading gates for %s: %w", stage.Name, err)
	}
	var rules []GateRule
	for _, g := range gates {
		rule, err := ParseGateRule(g.Rule)
		if err != nil {
			return nil, fmt.Errorf("stored gate %s on %s: %w", g.ID, stage.Name, err)
		}
		if rule.Signature != nil {
			rules = append(rules, rule)
		}
	}
	if len(rules) == 0 {
		return nil, nil
	}
	repo, err := s.q.GetRepositoryByName(ctx, p.Repository)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("looking up repository %s: %w", p.Repository, err)
	}

	out := make(map[string]signatureOutcome, len(rules))
	for _, rule := range rules {
		name := rule.String()
		if s.verifier == nil {
			out[ruleKey(rule)] = signatureOutcome{violation: GateViolation{Rule: name, Reason: "signature verification is not configured on this server"}}
			continue
		}
		res, err := s.verifier.Verify(ctx, repo.ID, p.Digest, rule.Signature.policy())
		var refused *sigverify.NotVerifiedError
		switch {
		case err == nil:
			out[ruleKey(rule)] = signatureOutcome{result: res, verified: true}
		case errors.As(err, &refused):
			out[ruleKey(rule)] = signatureOutcome{violation: GateViolation{Rule: name, Reason: strings.Join(refused.Reasons, "; ")}}
		case readOnly:
			s.log().Warn("signature verification failed on read-only assessment path", "digest", p.Digest, "stage", stage.Name, "error", err)
			out[ruleKey(rule)] = signatureOutcome{violation: GateViolation{Rule: name, Reason: "signature verification could not be completed on this server"}}
		default:
			return nil, fmt.Errorf("verifying signatures of %s for %s: %w", p.Digest, stage.Name, err)
		}
	}
	return out, nil
}

// ruleKey identifies a signature rule between the verification and the
// transaction: the stored JSON, which is unique per stage (one rule).
func ruleKey(r GateRule) string {
	b, _ := json.Marshal(r)
	return string(b)
}

// recordSignature turns a verification outcome into a gate result inside the
// promotion's transaction. A verified signature is recorded as `signature`
// evidence produced by Sindri, whose body is the bundle blob, and its id is
// returned for the ledger. When record is false (a read-only assessment) a
// verified signature satisfies the gate without writing evidence. A missing
// outcome, which means the stage's gates changed since the verification,
// refuses: a rule is never passed unverified.
func recordSignature(ctx context.Context, q *db.Queries, digest model.Digest, repoID uuid.UUID, rule GateRule, signed map[string]signatureOutcome, record bool) (uuid.UUID, []GateViolation, error) {
	out, ok := signed[ruleKey(rule)]
	if !ok {
		return uuid.Nil, []GateViolation{{Rule: rule.String(), Reason: "the stage's gates changed while the signature was being verified; promote again"}}, nil
	}
	if !out.verified {
		return uuid.Nil, []GateViolation{out.violation}, nil
	}
	if !record {
		return uuid.Nil, nil, nil
	}
	meta := map[string]string{
		"producer":        "sindri",
		"verified":        "true",
		"rule":            rule.String(),
		"bundle_manifest": out.result.Referrer.String(),
	}
	if out.result.KeyID != "" {
		meta["key_id"] = out.result.KeyID
	}
	if out.result.Subject != "" {
		meta["issuer"] = out.result.Issuer
		meta["subject"] = out.result.Subject
	}
	if !out.result.SignedAt.IsZero() {
		meta["signed_at"] = out.result.SignedAt.Format(time.RFC3339)
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("encoding signature evidence metadata: %w", err)
	}
	row, err := q.InsertEvidence(ctx, db.InsertEvidenceParams{
		SubjectDigest: digest.String(),
		Type:          string(model.EvidenceSignature),
		MediaType:     signatureMediaType,
		BlobDigest:    out.result.Bundle.String(),
		Metadata:      raw,
		CreatedBy:     evidenceCreator,
		RepoID:        pgtype.UUID{Bytes: repoID, Valid: true},
	})
	if err != nil {
		return uuid.Nil, nil, fmt.Errorf("recording signature evidence for %s: %w", digest, err)
	}
	return row.ID, nil, nil
}
