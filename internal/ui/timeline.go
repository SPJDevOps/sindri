package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

// timelinePageSize is how many timeline entries the artifact page shows
// before "load more". It is a variable so a test can lower it.
var timelinePageSize = 20

// nextStageView is the next stage to promote into, with each gate's result.
type nextStageView struct {
	Name    string
	Blocked bool
	// Refusal is the one-sentence reason promotion is blocked, such as
	// "Blocked for prod: CVE-2026-1234 is CRITICAL and the ceiling is high".
	Refusal string
	Gates   []gateView
}

// gateView is one gate of the next stage, passed or failed, with the reason
// shown when it fails.
type gateView struct {
	Rule   string
	Passed bool
	Detail string
}

// stageRailItem is one stage on the artifact's ordered stage rail.
type stageRailItem struct {
	Name  string
	State string // "approve", "revoke", or "" (not yet)
}

// lifecycleEventView is one timeline entry as the page renders it.
type lifecycleEventView struct {
	Kind       string
	Label      string
	Class      string // "approve", "revoke", or "" (neutral)
	Stage      string
	Repository string
	RepoHref   string
	Actor      string
	Reason     string
	At         time.Time
}

// timelineFragment is what the "load more" partial renders.
type timelineFragment struct {
	Timeline     []lifecycleEventView
	TimelineMore string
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
	v := &nextStageView{Name: name, Blocked: a.Blocked()}
	for _, g := range a.Gates {
		gv := gateView{Rule: g.Rule, Passed: g.Passed}
		if !g.Passed {
			switch {
			case g.Missing != "":
				gv.Detail = "evidence is missing"
			case len(g.Violations) > 0:
				parts := make([]string, 0, len(g.Violations))
				for _, violation := range g.Violations {
					parts = append(parts, gateViolationDetail(violation))
				}
				gv.Detail = strings.Join(parts, "; ")
			}
		}
		v.Gates = append(v.Gates, gv)
	}
	// Assessments built without per-gate outcomes (older callers and tests)
	// still render their blockers rather than an empty list.
	if len(v.Gates) == 0 && a.Blocked() {
		for _, missing := range a.Missing {
			v.Gates = append(v.Gates, gateView{Rule: missing, Detail: "evidence is missing"})
		}
		for _, violation := range a.Violations {
			v.Gates = append(v.Gates, gateView{Rule: violation.Rule, Detail: gateViolationDetail(violation)})
		}
	}
	if v.Blocked {
		v.Refusal = refusalSentence(name, a)
	}
	return v
}

// refusalSentence is the one-line refusal the page leads with. For a severity
// gate it names the first finding and the ceiling, as
// "Blocked for prod: CVE-2026-1234 is CRITICAL and the ceiling is high".
func refusalSentence(stage string, a lifecycle.Assessment) string {
	for _, v := range a.Violations {
		if len(v.Findings) == 0 {
			continue
		}
		f := worstFinding(v.Findings)
		ceiling := strings.TrimPrefix(v.Rule, "scan.max_severity=")
		s := fmt.Sprintf("Blocked for %s: %s is %s and the ceiling is %s", stage, f.ID, f.Severity, ceiling)
		if more := len(v.Findings) - 1; more > 0 {
			s += fmt.Sprintf(" (and %d more)", more)
		}
		return s
	}
	for _, v := range a.Violations {
		if v.Reason != "" {
			return fmt.Sprintf("Blocked for %s: %s", stage, v.Reason)
		}
	}
	if len(a.Missing) > 0 {
		return fmt.Sprintf("Blocked for %s: %s evidence is required", stage, a.Missing[0])
	}
	return fmt.Sprintf("Blocked for %s", stage)
}

// gateViolationDetail is how one refusal reads under its gate: its platform,
// its reason, or the findings above the ceiling, capped like GateError names
// them.
func gateViolationDetail(v lifecycle.GateViolation) string {
	var detail string
	if v.Reason != "" {
		detail = v.Reason
	} else {
		named := len(v.Findings)
		if named > lifecycle.MaxNamedFindings {
			named = lifecycle.MaxNamedFindings
		}
		parts := make([]string, 0, named)
		for _, f := range v.Findings[:named] {
			parts = append(parts, f.ID+" "+f.Severity)
		}
		detail = "findings above the ceiling: " + strings.Join(parts, ", ")
		if more := len(v.Findings) - named; more > 0 {
			detail += fmt.Sprintf(" and %d more", more)
		}
	}
	if v.Platform != "" {
		detail = v.Platform + ": " + detail
	}
	return detail
}

// encodeTimelineCursor is "<unix-nanos>.<rank>.<sort-id>".
func encodeTimelineCursor(c lifecycle.TimelineCursor) string {
	return strconv.FormatInt(c.At.UnixNano(), 10) + "." + strconv.FormatInt(int64(c.Rank), 10) + "." + c.ID
}

// parseTimelineCursor reads encodeTimelineCursor's form. A string that is not
// one reports false, and the page starts from the newest entry.
func parseTimelineCursor(s string) (lifecycle.TimelineCursor, bool) {
	parts := strings.SplitN(s, ".", 3)
	if len(parts) != 3 || parts[2] == "" {
		return lifecycle.TimelineCursor{}, false
	}
	nanos, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return lifecycle.TimelineCursor{}, false
	}
	rank, err := strconv.ParseInt(parts[1], 10, 32)
	if err != nil {
		return lifecycle.TimelineCursor{}, false
	}
	return lifecycle.TimelineCursor{At: time.Unix(0, nanos).UTC(), Rank: int32(rank), ID: parts[2]}, true
}

// timelineHref is the address of one page of the artifact timeline.
func timelineHref(repoName string, d model.Digest, image string, before *lifecycle.TimelineCursor) string {
	q := url.Values{"digest": {d.String()}}
	if image != "" {
		q.Set("image", image)
	}
	if before != nil {
		q.Set("before", encodeTimelineCursor(*before))
	}
	return repoHref(repoName) + "/-/timeline?" + q.Encode()
}

// loadTimeline reads one page of the timeline for the repositories the caller
// may read. It returns the rows and the "load more" address when more exist.
func (h *handler) loadTimeline(ctx context.Context, repoName string, d model.Digest, image string, repos []string, before *lifecycle.TimelineCursor) ([]lifecycleEventView, string, error) {
	events, err := h.opts.Lifecycle.Timeline(ctx, lifecycle.TimelineParams{
		Digest:       d,
		Repositories: repos,
		Before:       before,
		Limit:        timelinePageSize + 1,
	})
	if err != nil {
		return nil, "", err
	}
	more := len(events) > timelinePageSize
	if more {
		events = events[:timelinePageSize]
	}
	rows := make([]lifecycleEventView, 0, len(events))
	for _, ev := range events {
		rows = append(rows, timelineViewOf(ev))
	}
	moreHref := ""
	if more && len(events) > 0 {
		last := events[len(events)-1]
		moreHref = timelineHref(repoName, d, image, &lifecycle.TimelineCursor{At: last.At, Rank: last.Rank, ID: last.SortID})
	}
	return rows, moreHref, nil
}

// timelineViewOf turns one timeline event into what the page renders. Only
// approved is green and only revoked is red; evidence, scans, and publishes
// stay neutral.
func timelineViewOf(ev lifecycle.TimelineEvent) lifecycleEventView {
	v := lifecycleEventView{
		Kind: string(ev.Kind),
		At:   ev.At,
	}
	if ev.Repository != "" {
		v.Repository = ev.Repository
		v.RepoHref = repoHref(ev.Repository)
	}
	switch ev.Kind {
	case lifecycle.TimelineApprove:
		v.Label, v.Class, v.Stage = "approved", "approve", ev.Stage
		v.Actor, v.Reason = ev.Actor, ev.Reason
	case lifecycle.TimelineRevoke:
		v.Label, v.Class, v.Stage = "revoked", "revoke", ev.Stage
		v.Actor, v.Reason = ev.Actor, ev.Reason
	case lifecycle.TimelinePublished:
		v.Label = "published"
		v.Reason = ev.EvidenceType
	case lifecycle.TimelineEvidence:
		v.Label = "evidence attached"
		if ev.EvidenceType == string(model.EvidenceSignature) && ev.Actor == "sindri" {
			v.Label = "signature verified"
		}
		v.Actor = ev.Actor
		v.Reason = ev.EvidenceType
		if ev.MediaType != "" {
			v.Reason += " " + ev.MediaType
		}
	case lifecycle.TimelineScan:
		v.Label, v.Reason = scanTimeline(ev)
		v.Actor = ev.Actor
	}
	return v
}

// scanTimeline labels a Sindri scan and summarises what it found. A scan that
// reported new vulnerabilities is a re-scan and says which ones are new.
func scanTimeline(ev lifecycle.TimelineEvent) (label, reason string) {
	label = "scanned"
	var meta scanMetadata
	if err := json.Unmarshal(ev.Metadata, &meta); err != nil {
		return label, ev.MediaType
	}
	var parts []string
	if meta.Platform != "" {
		parts = append(parts, meta.Platform)
	}
	if counts := severityCounts(meta.SeverityCounts); len(counts) == 0 {
		parts = append(parts, "no findings")
	} else {
		parts = append(parts, formatSeverityCounts(counts))
	}
	if len(meta.NewVulnerabilities) > 0 {
		label = "re-scanned"
		named := meta.NewVulnerabilities
		if len(named) > lifecycle.MaxNamedFindings {
			named = named[:lifecycle.MaxNamedFindings]
		}
		newPart := "new findings: " + strings.Join(named, ", ")
		if more := len(meta.NewVulnerabilities) - len(named); more > 0 {
			newPart += fmt.Sprintf(" and %d more", more)
		}
		parts = append(parts, newPart)
	}
	return label, strings.Join(parts, "; ")
}

func formatSeverityCounts(counts []severityCount) string {
	parts := make([]string, 0, len(counts))
	for _, c := range counts {
		parts = append(parts, fmt.Sprintf("%d %s", c.N, c.Severity))
	}
	return strings.Join(parts, ", ")
}

// worstFinding picks the most severe finding so the refusal names the finding
// that matters even when the scan report lists a lower one first. Ties keep
// the report's order.
func worstFinding(findings []lifecycle.Finding) lifecycle.Finding {
	best := findings[0]
	for _, f := range findings[1:] {
		if findingRank(f.Severity) > findingRank(best.Severity) {
			best = f
		}
	}
	return best
}

func findingRank(severity string) int {
	switch strings.ToUpper(severity) {
	case "CRITICAL":
		return 4
	case "HIGH":
		return 3
	case "MEDIUM":
		return 2
	case "LOW":
		return 1
	default:
		return 0
	}
}
