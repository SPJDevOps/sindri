package lifecycle

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/model"
)

func TestAssessment_Blocked(t *testing.T) {
	tests := []struct {
		name string
		a    Assessment
		want bool
	}{
		{"Empty", Assessment{Stage: "dev"}, false},
		{"MissingEvidence", Assessment{Missing: []string{"sbom"}}, true},
		{"Violation", Assessment{Violations: []GateViolation{{Rule: "scan.max_severity=high"}}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.a.Blocked(); got != tc.want {
				t.Errorf("Blocked() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecordSignature_ReadOnlyCheckWritesNothing(t *testing.T) {
	digest, err := model.ParseDigest("sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	rule := GateRule{Signature: &SignatureRule{Identities: []SignatureIdentity{{Issuer: "https://issuer.example", Subject: "alice@example.com"}}}}
	key := ruleKey(rule)
	verified := map[string]signatureOutcome{key: {verified: true}}
	// q is nil: the read-only path must not touch the database.
	_, violations, err := recordSignature(t.Context(), nil, digest, uuid.Nil, rule, verified, false)
	if err != nil || len(violations) != 0 {
		t.Fatalf("a verified read-only check: violations %+v, err %v", violations, err)
	}

	refused := map[string]signatureOutcome{key: {violation: GateViolation{Rule: rule.String(), Reason: "no matching signature"}}}
	_, violations, err = recordSignature(t.Context(), nil, digest, uuid.Nil, rule, refused, false)
	if err != nil || len(violations) != 1 || violations[0].Reason != "no matching signature" {
		t.Fatalf("a refused read-only check: violations %+v, err %v", violations, err)
	}

	_, violations, err = recordSignature(t.Context(), nil, digest, uuid.Nil, rule, nil, false)
	if err != nil || len(violations) != 1 || !strings.Contains(violations[0].Reason, "gates changed") {
		t.Fatalf("a missing outcome: violations %+v, err %v", violations, err)
	}
}
