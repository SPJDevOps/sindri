package ui

import (
	"fmt"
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
		{"FindingsAreNamed", lifecycle.GateViolation{Findings: []lifecycle.Finding{
			{ID: "CVE-2026-0001", Severity: "CRITICAL"}, {ID: "CVE-2026-0002", Severity: "HIGH"},
		}}, "findings above the ceiling: CVE-2026-0001 (CRITICAL), CVE-2026-0002 (HIGH)"},
		{"FindingsAreCapped", lifecycle.GateViolation{Findings: findings},
			"findings above the ceiling: CVE-2026-0000 (HIGH), CVE-2026-0001 (HIGH), CVE-2026-0002 (HIGH), CVE-2026-0003 (HIGH), CVE-2026-0004 (HIGH), CVE-2026-0005 (HIGH), CVE-2026-0006 (HIGH), CVE-2026-0007 (HIGH), CVE-2026-0008 (HIGH), CVE-2026-0009 (HIGH) and 2 more"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateViolationDetail(tc.v); got != tc.want {
				t.Errorf("gateViolationDetail = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLifecycleTimelineFiltersToReadableRepositoriesAndCapsNewest(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	events := []lifecycle.Event{
		{Stage: "dev", Repository: "team-a", Action: lifecycle.ActionApprove, Actor: "user:alice", Reason: "first", At: t0},
		{Stage: "dev", Repository: "team-b", Action: lifecycle.ActionApprove, Actor: "user:bob", Reason: "hidden", At: t0.Add(time.Minute)},
		{Stage: "dev", Repository: "team-a", Action: lifecycle.ActionRevoke, Actor: "user:admin", Reason: "bad", At: t0.Add(2 * time.Minute)},
	}
	visible := map[string]bool{"team-a": true}
	rows, total := lifecycleTimeline(events, visible, 1)
	if total != 2 {
		t.Fatalf("total = %d, want 2 visible events", total)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want the cap of 1", len(rows))
	}
	got := rows[0]
	if got.Label != "revoked" || got.Class != "revoke" || got.Stage != "dev" || got.Repository != "team-a" ||
		got.RepoHref != "/ui/r/team-a" || got.Actor != "user:admin" || got.Reason != "bad" || !got.At.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("newest visible event = %+v", got)
	}

	rows, total = lifecycleTimeline(events, visible, 10)
	if total != 2 || len(rows) != 2 {
		t.Fatalf("unlimited = %d rows, total %d, want 2", len(rows), total)
	}
	if rows[0].Label != "revoked" || rows[1].Label != "approved" || rows[1].Class != "approve" || rows[1].Reason != "first" {
		t.Errorf("timeline order = %+v, want newest first", rows)
	}
	for _, row := range rows {
		if row.Repository == "team-b" {
			t.Errorf("timeline names an unreadable repository: %+v", row)
		}
	}

	if rows, total := lifecycleTimeline(nil, visible, 10); len(rows) != 0 || total != 0 {
		t.Errorf("empty timeline = %d rows, total %d", len(rows), total)
	}
}

func TestNewNextStageCarriesBlockers(t *testing.T) {
	assessment := lifecycle.Assessment{
		Stage:   "prod",
		Missing: []string{"signature"},
		Violations: []lifecycle.GateViolation{{
			Rule: "scan.max_severity=high", Platform: "linux/amd64",
			Findings: []lifecycle.Finding{{ID: "CVE-2026-0001", Severity: "CRITICAL"}},
		}},
	}
	got := newNextStage("prod", assessment)
	if !got.Blocked || got.Name != "prod" || len(got.Missing) != 1 || got.Missing[0] != "signature" {
		t.Fatalf("next stage = %+v", got)
	}
	if len(got.Violations) != 1 || got.Violations[0].Rule != "scan.max_severity=high" ||
		got.Violations[0].Platform != "linux/amd64" ||
		got.Violations[0].Detail != "findings above the ceiling: CVE-2026-0001 (CRITICAL)" {
		t.Errorf("violations = %+v", got.Violations)
	}
	ready := newNextStage("dev", lifecycle.Assessment{Stage: "dev"})
	if ready.Blocked {
		t.Errorf("an empty assessment is blocked: %+v", ready)
	}
}
