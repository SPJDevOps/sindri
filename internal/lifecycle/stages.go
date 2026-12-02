package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"regexp"
	"strings"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

// GateRule is one precondition for promotion into a stage. It is a union of
// three kinds, exactly one of which is set: the subject must carry evidence of
// a type, its Sindri scans must stay under a severity ceiling (ADR 30), or a
// signature on it must verify against named identities or keys (ADR 36). Stage
// order is not a rule (ADR 16); "must pass integration first" is not
// expressible.
type GateRule struct {
	Evidence  model.EvidenceType `json:"evidence,omitempty"`
	Scan      *ScanRule          `json:"scan,omitempty"`
	Signature *SignatureRule     `json:"signature,omitempty"`
}

// SignatureRule is satisfied when a Sigstore bundle placed in the promoting
// repository as a referrer of the subject verifies against any one identity or
// any one key (ADR 36).
type SignatureRule struct {
	Identities []SignatureIdentity `json:"identities,omitempty"`
	// Keys are PEM-encoded public keys, as `cosign sign --key` pairs with.
	Keys []string `json:"keys,omitempty"`
}

// SignatureIdentity names a keyless signer: the OIDC issuer in the signing
// certificate and either an exact Subject or a SubjectRegExp, which is
// anchored at both ends. Exactly one of the two is set.
type SignatureIdentity struct {
	Issuer        string `json:"issuer"`
	Subject       string `json:"subject,omitempty"`
	SubjectRegExp string `json:"subject_regexp,omitempty"`
}

// AnchoredRegExp is the expression a SubjectRegExp is matched with: it must
// match the whole subject, so a partial match cannot pass.
func AnchoredRegExp(expr string) string { return "^(?:" + expr + ")$" }

// ScanRule refuses a subject whose newest Sindri scan of any platform holds a
// finding above MaxSeverity, or an UNKNOWN one.
type ScanRule struct {
	MaxSeverity Severity `json:"max_severity"`
}

// Severity is a vulnerability severity ceiling. Higher ranks are worse.
type Severity string

// The severities a ceiling may name.
const (
	SeverityLow      Severity = "low"
	SeverityMedium   Severity = "medium"
	SeverityHigh     Severity = "high"
	SeverityCritical Severity = "critical"
)

// Valid reports whether s is a severity a rule may name.
func (s Severity) Valid() bool { return s.rank() > 0 }

func (s Severity) rank() int {
	switch s {
	case SeverityLow:
		return 1
	case SeverityMedium:
		return 2
	case SeverityHigh:
		return 3
	case SeverityCritical:
		return 4
	default:
		return 0
	}
}

// Refuses reports whether a finding of the given severity (Trivy's upper-case
// spelling) is above the ceiling. UNKNOWN and any spelling this build does not
// recognise are refused by every ceiling: an unrated finding fails closed.
func (s Severity) Refuses(finding string) bool {
	rank := Severity(strings.ToLower(finding)).rank()
	return rank == 0 || rank > s.rank()
}

// key identifies a rule for duplicate detection: one per evidence type, and at
// most one scan rule and one verifying signature rule.
func (r GateRule) key() string {
	if r.Scan != nil {
		return "scan"
	}
	if r.Signature != nil {
		return "signature"
	}
	return "evidence:" + string(r.Evidence)
}

// ParseGateRule decodes and validates a stored or submitted rule. Unknown keys
// are rejected so that a rule this build cannot evaluate is never accepted
// and then silently ignored.
func ParseGateRule(raw []byte) (GateRule, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rule GateRule
	if err := dec.Decode(&rule); err != nil {
		return GateRule{}, fmt.Errorf("%w: gate rule: %w", ErrInvalidInput, err)
	}
	if dec.More() {
		return GateRule{}, fmt.Errorf("%w: gate rule has trailing data", ErrInvalidInput)
	}
	if err := rule.validate(); err != nil {
		return GateRule{}, err
	}
	return rule, nil
}

func (r GateRule) validate() error {
	set := 0
	if r.Evidence != "" {
		set++
	}
	if r.Scan != nil {
		set++
	}
	if r.Signature != nil {
		set++
	}
	switch {
	case set > 1:
		return fmt.Errorf("%w: a gate rule sets exactly one of evidence, scan, and signature", ErrInvalidInput)
	case r.Signature != nil:
		return r.Signature.validate()
	case r.Scan != nil:
		if !r.Scan.MaxSeverity.Valid() {
			return fmt.Errorf("%w: scan.max_severity %q must be one of critical, high, medium, low", ErrInvalidInput, r.Scan.MaxSeverity)
		}
		return nil
	case r.Evidence == "":
		return fmt.Errorf("%w: gate rule must name an evidence type, a scan rule, or a signature rule", ErrInvalidInput)
	case !r.Evidence.Valid():
		return fmt.Errorf("%w: unknown evidence type %q", ErrInvalidInput, r.Evidence)
	}
	return nil
}

func (r *SignatureRule) validate() error {
	if len(r.Identities) == 0 && len(r.Keys) == 0 {
		return fmt.Errorf("%w: signature rule needs at least one identity or key", ErrInvalidInput)
	}
	for i, id := range r.Identities {
		if id.Issuer == "" {
			return fmt.Errorf("%w: signature.identities[%d].issuer is required", ErrInvalidInput, i)
		}
		if (id.Subject == "") == (id.SubjectRegExp == "") {
			return fmt.Errorf("%w: signature.identities[%d] must set exactly one of subject and subject_regexp", ErrInvalidInput, i)
		}
		if id.SubjectRegExp != "" {
			if _, err := regexp.Compile(AnchoredRegExp(id.SubjectRegExp)); err != nil {
				return fmt.Errorf("%w: signature.identities[%d].subject_regexp does not compile: %w", ErrInvalidInput, i, err)
			}
		}
	}
	for i, k := range r.Keys {
		if err := validatePublicKeyPEM(k); err != nil {
			return fmt.Errorf("%w: signature.keys[%d]: %w", ErrInvalidInput, i, err)
		}
	}
	return nil
}

// validatePublicKeyPEM accepts one PEM block holding a PKIX public key.
func validatePublicKeyPEM(s string) error {
	block, rest := pem.Decode([]byte(s))
	if block == nil {
		return fmt.Errorf("is not PEM")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return fmt.Errorf("holds more than one PEM block")
	}
	if block.Type != "PUBLIC KEY" {
		return fmt.Errorf("is a %q block, not a PUBLIC KEY", block.Type)
	}
	if _, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		return fmt.Errorf("is not a public key: %w", err)
	}
	return nil
}

// String names a rule for messages: the evidence type,
// scan.max_severity=<ceiling>, or signature with what it accepts.
func (r GateRule) String() string {
	if r.Signature != nil {
		return r.Signature.String()
	}
	if r.Scan != nil {
		return "scan.max_severity=" + string(r.Scan.MaxSeverity)
	}
	return string(r.Evidence)
}

// String names what a signature rule accepts, for violations and logs.
func (r *SignatureRule) String() string {
	parts := make([]string, 0, len(r.Identities)+1)
	for _, id := range r.Identities {
		subject := id.Subject
		if id.SubjectRegExp != "" {
			subject = "~" + id.SubjectRegExp
		}
		parts = append(parts, subject+" via "+id.Issuer)
	}
	// A short digest per key, so a key rotation changes the description the
	// reconciler compares to report a stage change.
	for _, k := range r.Keys {
		sum := sha256.Sum256([]byte(strings.TrimSpace(k)))
		parts = append(parts, "key "+hex.EncodeToString(sum[:4]))
	}
	return "signature(" + strings.Join(parts, ", ") + ")"
}

// StageSpec declares one stage and its gates.
type StageSpec struct {
	Name  string
	Gates []GateRule
}

// Stage is a defined stage, in position order.
type Stage struct {
	Name     string
	Position int32
	Gates    []GateRule
}

// ValidateStages checks a stage set without touching the database, so the M7
// reconciler can reject a bad lifecycle section before anything is applied.
func ValidateStages(specs []StageSpec) error {
	seen := make(map[string]struct{}, len(specs))
	for _, spec := range specs {
		if err := validateStageName(spec.Name); err != nil {
			return err
		}
		if _, dup := seen[spec.Name]; dup {
			return fmt.Errorf("%w: stage %q is declared twice", ErrInvalidInput, spec.Name)
		}
		seen[spec.Name] = struct{}{}

		gates := make(map[string]struct{}, len(spec.Gates))
		for _, g := range spec.Gates {
			if err := g.validate(); err != nil {
				return fmt.Errorf("stage %q: %w", spec.Name, err)
			}
			if _, dup := gates[g.key()]; dup {
				return fmt.Errorf("%w: stage %q repeats the rule %q", ErrInvalidInput, spec.Name, g.String())
			}
			gates[g.key()] = struct{}{}
		}
	}
	return nil
}

// validateStageName keeps stage names usable as an environment query value
// and as a future config key: lowercase letters, digits, '-', '_', '.'.
func validateStageName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: stage name is required", ErrInvalidInput)
	}
	if len(name) > 63 {
		return fmt.Errorf("%w: stage name %q is longer than 63 characters", ErrInvalidInput, name)
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case (c == '-' || c == '_' || c == '.') && i > 0:
		default:
			return fmt.Errorf("%w: stage name %q must be lowercase letters, digits, '-', '_', or '.'", ErrInvalidInput, name)
		}
	}
	return nil
}

// SetStages replaces the stage set in one transaction. Positions follow the
// slice order. A stage the ledger refers to cannot be removed: its history
// would otherwise point at nothing (ErrStageInUse).
func (s *Service) SetStages(ctx context.Context, specs []StageSpec) ([]Stage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning stage update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := SetStagesIn(ctx, s.q.WithTx(tx), specs); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing stage update: %w", err)
	}
	return s.ListStages(ctx)
}

// SetStagesIn replaces the stage set using q, which the caller binds to a
// transaction. The reconciler uses it to commit stages together with the
// repositories that refer to them; the management API uses SetStages. One
// validator and one writer serve both (ADR 16).
func SetStagesIn(ctx context.Context, q *db.Queries, specs []StageSpec) error {
	if err := ValidateStages(specs); err != nil {
		return err
	}
	keep := make([]string, 0, len(specs))
	for _, spec := range specs {
		keep = append(keep, spec.Name)
	}

	inUse, err := q.ListStageNamesWithHistoryNotIn(ctx, keep)
	if err != nil {
		return fmt.Errorf("checking stage history: %w", err)
	}
	if len(inUse) > 0 {
		return fmt.Errorf("%w: cannot remove %s", ErrStageInUse, strings.Join(inUse, ", "))
	}
	if _, err := q.DeleteStagesNotIn(ctx, keep); err != nil {
		return fmt.Errorf("removing stages: %w", err)
	}

	for i, spec := range specs {
		row, err := q.UpsertStage(ctx, db.UpsertStageParams{Name: spec.Name, Position: int32(i)}) //nolint:gosec // G115: bounded by request size, far below int32
		if err != nil {
			return fmt.Errorf("writing stage %s: %w", spec.Name, err)
		}
		if err := q.DeleteGatesForStage(ctx, row.ID); err != nil {
			return fmt.Errorf("clearing gates of %s: %w", spec.Name, err)
		}
		for j, g := range spec.Gates {
			rule, err := marshalRule(g)
			if err != nil {
				return err
			}
			if err := q.InsertGate(ctx, db.InsertGateParams{
				StageID:  row.ID,
				Position: int32(j), //nolint:gosec // G115: bounded by request size, far below int32
				Rule:     rule,
			}); err != nil {
				return fmt.Errorf("writing gate on %s: %w", spec.Name, err)
			}
		}
	}

	return nil
}

// ListStages returns the stages in position order with their gates.
func (s *Service) ListStages(ctx context.Context) ([]Stage, error) {
	return ListStagesIn(ctx, s.q)
}

// ListStagesIn is ListStages through q, so a caller holding a transaction
// reads its own uncommitted writes.
func ListStagesIn(ctx context.Context, q *db.Queries) ([]Stage, error) {
	rows, err := q.ListStages(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing stages: %w", err)
	}
	gates, err := q.ListGates(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing gates: %w", err)
	}
	byStage := make(map[string][]GateRule, len(rows))
	for _, g := range gates {
		rule, err := ParseGateRule(g.Rule)
		if err != nil {
			return nil, fmt.Errorf("stored gate %s on %s: %w", g.ID, g.StageName, err)
		}
		byStage[g.StageName] = append(byStage[g.StageName], rule)
	}

	stages := make([]Stage, 0, len(rows))
	for _, row := range rows {
		gates := byStage[row.Name]
		if gates == nil {
			gates = []GateRule{}
		}
		stages = append(stages, Stage{Name: row.Name, Position: row.Position, Gates: gates})
	}
	return stages, nil
}
