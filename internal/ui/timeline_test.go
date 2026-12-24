package ui

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

func TestNextLifecycleStage(t *testing.T) {
	stages := []lifecycle.Stage{{Name: "dev", Position: 0}, {Name: "staging", Position: 1}, {Name: "prod", Position: 2}}
	repo := model.Repository{Name: "team-a"}
	restricted := model.Repository{Name: "team-a", Lifecycle: &model.RepoLifecycle{Stages: []string{"dev", "prod"}}}
	noneAllowed := model.Repository{Name: "team-a", Lifecycle: &model.RepoLifecycle{Stages: []string{}}}
	state := func(repo, stage string, action lifecycle.Action) lifecycle.State {
		return lifecycle.State{Repository: repo, Stage: stage, Action: action}
	}
	tests := []struct {
		name   string
		stages []lifecycle.Stage
		repo   model.Repository
		states []lifecycle.State
		want   string
		ok     bool
	}{
		{"NoStages", nil, repo, nil, "", false},
		{"FirstStageWhenNoneApproved", stages, repo, nil, "dev", true},
		{"NextAfterAnApproval", stages, repo, []lifecycle.State{state("team-a", "dev", lifecycle.ActionApprove)}, "staging", true},
		{"SkipsAStageTheRepositoryDisallows", stages, restricted, []lifecycle.State{state("team-a", "dev", lifecycle.ActionApprove)}, "prod", true},
		{"AllAllowedStagesApproved", stages, restricted, []lifecycle.State{
			state("team-a", "dev", lifecycle.ActionApprove), state("team-a", "prod", lifecycle.ActionApprove),
		}, "", false},
		{"RevokedStageIsNext", stages, repo, []lifecycle.State{
			state("team-a", "dev", lifecycle.ActionApprove),
			state("team-a", "staging", lifecycle.ActionApprove),
			state("team-a", "prod", lifecycle.ActionRevoke),
		}, "prod", true},
		{"RevokedFirstStageIsNext", stages, repo, []lifecycle.State{state("team-a", "dev", lifecycle.ActionRevoke)}, "dev", true},
		{"StateInAnotherRepositoryIsIgnored", stages, repo, []lifecycle.State{state("team-b", "dev", lifecycle.ActionApprove)}, "dev", true},
		{"RepositoryAllowsNoStages", stages, noneAllowed, nil, "", false},
		{"ApprovedAtEveryStage", stages, repo, []lifecycle.State{
			state("team-a", "dev", lifecycle.ActionApprove),
			state("team-a", "staging", lifecycle.ActionApprove),
			state("team-a", "prod", lifecycle.ActionApprove),
		}, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := nextLifecycleStage(tc.stages, tc.repo, tc.states)
			if ok != tc.ok || got.Name != tc.want {
				t.Errorf("nextLifecycleStage = (%q, %v), want (%q, %v)", got.Name, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestGateViolationDetail(t *testing.T) {
	findings := make([]lifecycle.Finding, 0, 12)
	for i := range 12 {
		findings = append(findings, lifecycle.Finding{ID: fmt.Sprintf("CVE-2026-%04d", i), Severity: "HIGH"})
	}
	tests := []struct {
		name string
		v    lifecycle.GateViolation
		want string
	}{
		{"ReasonWins", lifecycle.GateViolation{Reason: "no Sindri scan"}, "no Sindri scan"},
		{"PlatformPrefixesTheReason", lifecycle.GateViolation{Platform: "linux/amd64", Reason: "no Sindri scan"}, "linux/amd64: no Sindri scan"},
		{"FindingsAreNamed", lifecycle.GateViolation{Findings: []lifecycle.Finding{
			{ID: "CVE-2026-0001", Severity: "CRITICAL"}, {ID: "CVE-2026-0002", Severity: "HIGH"},
		}}, "findings above the ceiling: CVE-2026-0001 CRITICAL, CVE-2026-0002 HIGH"},
		{"FindingsAreCapped", lifecycle.GateViolation{Findings: findings},
			"findings above the ceiling: CVE-2026-0000 HIGH, CVE-2026-0001 HIGH, CVE-2026-0002 HIGH, CVE-2026-0003 HIGH, CVE-2026-0004 HIGH, CVE-2026-0005 HIGH, CVE-2026-0006 HIGH, CVE-2026-0007 HIGH, CVE-2026-0008 HIGH, CVE-2026-0009 HIGH and 2 more"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateViolationDetail(tc.v); got != tc.want {
				t.Errorf("gateViolationDetail = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRefusalSentence(t *testing.T) {
	tests := []struct {
		name string
		a    lifecycle.Assessment
		want string
	}{
		{"SeverityGate", lifecycle.Assessment{Stage: "prod", Violations: []lifecycle.GateViolation{{
			Rule: "scan.max_severity=high", Platform: "linux/amd64",
			Findings: []lifecycle.Finding{{ID: "CVE-2026-1234", Severity: "CRITICAL"}},
		}}}, "Blocked for prod: CVE-2026-1234 is CRITICAL and the ceiling is high"},
		{"MoreFindingsAreCounted", lifecycle.Assessment{Stage: "prod", Violations: []lifecycle.GateViolation{{
			Rule: "scan.max_severity=medium",
			Findings: []lifecycle.Finding{
				{ID: "CVE-2026-1234", Severity: "CRITICAL"},
				{ID: "CVE-2026-5678", Severity: "HIGH"},
			},
		}}}, "Blocked for prod: CVE-2026-1234 is CRITICAL and the ceiling is medium (and 1 more)"},
		{"TheWorstFindingIsNamedFirst", lifecycle.Assessment{Stage: "prod", Violations: []lifecycle.GateViolation{{
			Rule: "scan.max_severity=high",
			Findings: []lifecycle.Finding{
				{ID: "CVE-2026-5678", Severity: "HIGH"},
				{ID: "CVE-2026-1234", Severity: "critical"},
			},
		}}}, "Blocked for prod: CVE-2026-1234 is critical and the ceiling is high (and 1 more)"},
		{"NoScanNamesTheReason", lifecycle.Assessment{Stage: "prod", Violations: []lifecycle.GateViolation{{
			Rule: "scan.max_severity=high", Reason: "no Sindri scan",
		}}}, "Blocked for prod: no Sindri scan"},
		{"MissingEvidence", lifecycle.Assessment{Stage: "prod", Missing: []string{"sbom"}},
			"Blocked for prod: sbom evidence is required"},
		{"Signature", lifecycle.Assessment{Stage: "prod", Violations: []lifecycle.GateViolation{{
			Rule: "signature(alice@example.com via https://issuer.example)", Reason: "no matching signature",
		}}}, "Blocked for prod: no matching signature"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := refusalSentence(tc.a.Stage, tc.a); got != tc.want {
				t.Errorf("refusalSentence = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewNextStageListsEveryGateWithPassOrFail(t *testing.T) {
	violation := lifecycle.GateViolation{
		Rule: "scan.max_severity=high", Platform: "linux/amd64",
		Findings: []lifecycle.Finding{{ID: "CVE-2026-1234", Severity: "CRITICAL"}},
	}
	assessment := lifecycle.Assessment{
		Stage:      "prod",
		Missing:    []string{"sbom"},
		Violations: []lifecycle.GateViolation{violation},
		Gates: []lifecycle.GateOutcome{
			{Rule: "sbom", Missing: "sbom"},
			{Rule: "scan.max_severity=high", Violations: []lifecycle.GateViolation{violation}},
			{Rule: "signature(alice@example.com via https://issuer.example)", Passed: true},
		},
	}
	got := newNextStage("prod", assessment)
	if !got.Blocked || got.Name != "prod" {
		t.Fatalf("next stage = %+v", got)
	}
	if got.Refusal != "Blocked for prod: CVE-2026-1234 is CRITICAL and the ceiling is high" {
		t.Errorf("refusal = %q", got.Refusal)
	}
	if len(got.Gates) != 3 {
		t.Fatalf("gates = %+v, want all three", got.Gates)
	}
	if got.Gates[0].Passed || got.Gates[0].Rule != "sbom" || got.Gates[0].Detail != "evidence is missing" {
		t.Errorf("missing-evidence gate = %+v", got.Gates[0])
	}
	if got.Gates[1].Passed || got.Gates[1].Detail != "linux/amd64: findings above the ceiling: CVE-2026-1234 CRITICAL" {
		t.Errorf("scan gate = %+v", got.Gates[1])
	}
	if !got.Gates[2].Passed || got.Gates[2].Detail != "" {
		t.Errorf("passing gate = %+v", got.Gates[2])
	}
	ready := newNextStage("dev", lifecycle.Assessment{Stage: "dev"})
	if ready.Blocked || ready.Refusal != "" || len(ready.Gates) != 0 {
		t.Errorf("an empty assessment = %+v", ready)
	}
}

func TestTimelineCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 123456789, time.UTC)
	c := lifecycle.TimelineCursor{At: at, Rank: 4, ID: "42"}
	got, ok := parseTimelineCursor(encodeTimelineCursor(c))
	if !ok || !got.At.Equal(at) || got.Rank != 4 || got.ID != "42" {
		t.Errorf("round trip = %+v, ok %v", got, ok)
	}
	for _, bad := range []string{"", "x.1.2", "1.x.2", "1.2.", "1.2"} {
		if _, ok := parseTimelineCursor(bad); ok {
			t.Errorf("parseTimelineCursor(%q) = ok, want invalid", bad)
		}
	}
}

func TestTimelineViewKeepsOnlyApprovalGreenAndRevocationRed(t *testing.T) {
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		ev         lifecycle.TimelineEvent
		label      string
		class      string
		reasonPart string
	}{
		{lifecycle.TimelineEvent{Kind: lifecycle.TimelinePublished, At: at, EvidenceType: "oci-manifest"},
			"published", "", "oci-manifest"},
		{lifecycle.TimelineEvent{Kind: lifecycle.TimelineEvidence, At: at, EvidenceType: "sbom", MediaType: "application/spdx+json", Actor: "token:ci", Repository: "team-a"},
			"evidence attached", "", "sbom application/spdx+json"},
		{lifecycle.TimelineEvent{Kind: lifecycle.TimelineScan, At: at, Actor: "system:scanner",
			Metadata: []byte(`{"producer":"sindri","platform":"linux/amd64","severity_counts":{"CRITICAL":1},"new_vulnerabilities":["CVE-2026-1234"]}`)},
			"re-scanned", "", "new findings: CVE-2026-1234"},
		{lifecycle.TimelineEvent{Kind: lifecycle.TimelineApprove, At: at, Stage: "dev", Repository: "team-a", Actor: "user:alice", Reason: "ok"},
			"approved", "approve", "ok"},
		{lifecycle.TimelineEvent{Kind: lifecycle.TimelineRevoke, At: at, Stage: "prod", Repository: "team-a", Actor: "user:admin", Reason: "cve"},
			"revoked", "revoke", "cve"},
	}
	for _, tc := range cases {
		got := timelineViewOf(tc.ev)
		if got.Label != tc.label || got.Class != tc.class || !strings.Contains(got.Reason, tc.reasonPart) {
			t.Errorf("timelineViewOf(%s) = %+v, want label %q class %q reason containing %q", tc.ev.Kind, got, tc.label, tc.class, tc.reasonPart)
		}
	}
	if got := timelineViewOf(cases[1].ev); got.RepoHref != "/ui/r/team-a" || got.Actor != "token:ci" {
		t.Errorf("evidence event lost repo or actor: %+v", got)
	}
}

func TestTimelineHrefCarriesCursor(t *testing.T) {
	d := mustDigest("sha256:4b825dc642cb6eb9a060e54bf8d69288fbee4904cafebabedeadbeefcafebabe")
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	got := timelineHref("team-a", d, "app", &lifecycle.TimelineCursor{At: at, Rank: 4, ID: "42"})
	for _, want := range []string{"/ui/r/team-a/-/timeline?", "digest=" + url.QueryEscape(d.String()), "image=app", "before="} {
		if !strings.Contains(got, want) {
			t.Errorf("timelineHref = %q, lacks %q", got, want)
		}
	}
	if strings.Contains(timelineHref("team-a", d, "", nil), "before=") {
		t.Error("the first page carries a cursor")
	}
}

func TestStageChoicesRespectTheRepositoryLifecycle(t *testing.T) {
	unapproved := func() *artifactPage {
		return &artifactPage{
			Repo:       "gated",
			StateRepos: []string{"gated"},
			Stages: []stageRow{
				{Name: "dev", Cells: []stateCell{}},
				{Name: "prod", Cells: []stateCell{}},
			},
		}
	}
	onlyDev := model.Repository{Name: "gated", Lifecycle: &model.RepoLifecycle{Stages: []string{"dev"}}}
	promote, revoke := stageChoices(unapproved(), onlyDev)
	if promote != "dev" || revoke != "dev" {
		t.Errorf("stageChoices for a dev-only repository = (%q, %q), want (dev, dev)", promote, revoke)
	}

	// Once dev is approved and no next stage remains, the fallback must still
	// stay inside the repository's allowed stages.
	data := unapproved()
	data.Stages[0].Cells = []stateCell{{Action: "approve"}}
	data.NextStage = &nextStageView{Name: "dev"}
	promote, revoke = stageChoices(data, onlyDev)
	if promote != "dev" || revoke != "dev" {
		t.Errorf("stageChoices with a next stage = (%q, %q), want (dev, dev)", promote, revoke)
	}

	none := model.Repository{Name: "gated", Lifecycle: &model.RepoLifecycle{Stages: []string{}}}
	promote, revoke = stageChoices(unapproved(), none)
	if promote != "" || revoke != "" {
		t.Errorf("stageChoices with no allowed stages = (%q, %q), want empty", promote, revoke)
	}
}
