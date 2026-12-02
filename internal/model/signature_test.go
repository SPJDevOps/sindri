package model

import (
	"regexp"
	"testing"
)

func TestAnchoredRegExp(t *testing.T) {
	cases := []struct {
		name    string
		expr    string
		matches []string
		misses  []string
		invalid bool
	}{
		{name: "MatchesTheWholeSubjectOnly", expr: `ci@example\.invalid`,
			matches: []string{"ci@example.invalid"}, misses: []string{"xci@example.invalid", "ci@example.invalid.evil", ""}},
		{name: "AlternationIsAnchoredAsAWhole", expr: `a|b`,
			matches: []string{"a", "b"}, misses: []string{"ab", "xa", "bx"}},
		{name: "WorkflowRefPattern", expr: `https://github\.com/org/repo/\.github/workflows/release\.yml@refs/tags/v.*`,
			matches: []string{"https://github.com/org/repo/.github/workflows/release.yml@refs/tags/v1.2.3"},
			misses:  []string{"https://evil.example/https://github.com/org/repo/.github/workflows/release.yml@refs/tags/v1"}},
		{name: "AlreadyAnchoredStaysAnchored", expr: `^ci$`, matches: []string{"ci"}, misses: []string{"xci"}},
		{name: "EscapeAttemptClosingTheGroupIsRefused", expr: `x)|(?:.*`, invalid: true},
		{name: "EscapeAttemptWithExtraParenIsRefused", expr: `x))|((.*`, invalid: true},
		{name: "UnbalancedOpenIsRefused", expr: `(x`, invalid: true},
		{name: "SyntaxErrorIsRefused", expr: `[`, invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AnchoredRegExp(tc.expr)
			if tc.invalid {
				if err == nil {
					t.Fatalf("AnchoredRegExp(%q) = %q, want an error", tc.expr, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("AnchoredRegExp(%q): %v", tc.expr, err)
			}
			re := regexp.MustCompile(got)
			for _, s := range tc.matches {
				if !re.MatchString(s) {
					t.Errorf("%s does not match %q", got, s)
				}
			}
			for _, s := range tc.misses {
				if re.MatchString(s) {
					t.Errorf("%s matches %q, want it refused", got, s)
				}
			}
		})
	}
}
