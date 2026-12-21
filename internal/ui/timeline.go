package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

// timelineLimit bounds how many lifecycle events the artifact page lists. It
// is a variable so a test can lower it.
var timelineLimit = 50

// maxBlockerFindings matches the lifecycle error's named-finding cap; the
// Vulnerabilities panel below carries the full list.
const maxBlockerFindings = 10

// nextStageView is the next stage to promote into, with what blocks it.
type nextStageView struct {
	Name       string
	Blocked    bool
	Missing    []string
	Violations []gateViolationView
}

// gateViolationView is one gate refusal, with its findings already formatted
// for the page.
type gateViolationView struct {
	Rule     string
	Platform string
	Detail   string
}

// lifecycleEventView is one ledger event as the timeline renders it.
type lifecycleEventView struct {
	Stage      string
	Repository string
	RepoHref   string
	Label      string
	Class      string
	Actor      string
	Reason     string
	At         time.Time
}

// nextLifecycleStage returns the first stage, in position order, that repo
// allows and the subject is not currently approved at. A revoked stage counts
// as not approved, so a withdrawn stage is the one to fix first. No stage is
// returned when the repository allows none or every allowed stage is approved.
func nextLifecycleStage(stages []lifecycle.Stage, repo model.Repository, states []lifecycle.State) (lifecycle.Stage, bool) {
	approved := make(map[string]bool, len(states))
	for _, st := range states {
		if st.Repository == repo.Name {
			approved[st.Stage] = st.Action == lifecycle.ActionApprove
		}
	}
	for _, stage := range stages {
		if !repo.Lifecycle.AllowsStage(stage.Name) {
			continue
		}
		if !approved[stage.Name] {
			return stage, true
		}
	}
	return lifecycle.Stage{}, false
}

// newNextStage builds the next-stage view from a read-only assessment.
func newNextStage(name string, a lifecycle.Assessment) *nextStageView {
	v := &nextStageView{Name: name, Blocked: a.Blocked(), Missing: a.Missing}
	for _, violation := range a.Violations {
		v.Violations = append(v.Violations, gateViolationView{
			Rule:     violation.Rule,
			Platform: violation.Platform,
			Detail:   gateViolationDetail(violation),
		})
	}
	return v
}

// gateViolationDetail is how one refusal reads in the next-stage list: its
// reason, or the findings above the ceiling, capped like GateError names them.
func gateViolationDetail(v lifecycle.GateViolation) string {
	if v.Reason != "" {
		return v.Reason
	}
	named := len(v.Findings)
	if named > maxBlockerFindings {
		named = maxBlockerFindings
	}
	parts := make([]string, 0, named)
	for _, f := range v.Findings[:named] {
		parts = append(parts, f.ID+" ("+f.Severity+")")
	}
	detail := "findings above the ceiling: " + strings.Join(parts, ", ")
	if more := len(v.Findings) - named; more > 0 {
		detail += fmt.Sprintf(" and %d more", more)
	}
	return detail
}

// lifecycleTimeline filters events to repositories the caller may read and
// returns the newest first, at most limit of them, with the total visible.
func lifecycleTimeline(events []lifecycle.Event, visible map[string]bool, limit int) ([]lifecycleEventView, int) {
	filtered := make([]lifecycle.Event, 0, len(events))
	for _, ev := range events {
		if visible[ev.Repository] {
			filtered = append(filtered, ev)
		}
	}
	total := len(filtered)
	if limit < 0 {
		limit = 0
	}
	rows := make([]lifecycleEventView, 0, min(total, limit))
	for i := total - 1; i >= 0 && len(rows) < limit; i-- {
		ev := filtered[i]
		label, class := "approved", "approve"
		if ev.Action == lifecycle.ActionRevoke {
			label, class = "revoked", "revoke"
		}
		rows = append(rows, lifecycleEventView{
			Stage:      ev.Stage,
			Repository: ev.Repository,
			RepoHref:   repoHref(ev.Repository),
			Label:      label,
			Class:      class,
			Actor:      ev.Actor,
			Reason:     ev.Reason,
			At:         ev.At,
		})
	}
	return rows, total
}
