package ui

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

const decisionsHref = Prefix + "/decisions"

// decisionsLink is the Decisions page narrowed to one digest.
func decisionsLink(d model.Digest) string {
	return decisionsHref + "?digest=" + url.QueryEscape(d.String())
}

// decisionsQuery is the page's address for a set of filters.
func decisionsQuery(decision, environment, digest, before string) string {
	q := url.Values{}
	if decision != "" {
		q.Set("decision", decision)
	}
	if environment != "" {
		q.Set("env", environment)
	}
	if digest != "" {
		q.Set("digest", digest)
	}
	if before != "" {
		q.Set("before", before)
	}
	if len(q) == 0 {
		return decisionsHref
	}
	return decisionsHref + "?" + q.Encode()
}

// encodeDecisionCursor is "<unix-nanos>.<id>".
func encodeDecisionCursor(c lifecycle.DecisionCursor) string {
	return strconv.FormatInt(c.At.UnixNano(), 10) + "." + strconv.FormatInt(c.ID, 10)
}

// parseDecisionCursor reads encodeDecisionCursor's form. A string that is not
// one reports false, and the page ignores it.
func parseDecisionCursor(s string) (lifecycle.DecisionCursor, bool) {
	nanos, id, ok := strings.Cut(s, ".")
	if !ok {
		return lifecycle.DecisionCursor{}, false
	}
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return lifecycle.DecisionCursor{}, false
	}
	i, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return lifecycle.DecisionCursor{}, false
	}
	return lifecycle.DecisionCursor{At: time.Unix(0, n).UTC(), ID: i}, true
}

type decisionRow struct {
	At          time.Time
	Caller      string
	Digest      string
	Href        string // "" when the caller can read no repository that places it
	Environment string
	Denied      bool
	Answer      string
	Count       int64
}

type decisionsPage struct {
	chrome
	Rows            []decisionRow
	DecisionFilters []stateFilter
	EnvFilters      []stateFilter
	// Digest is the digest filter, when one was given and parsed.
	Digest string
	Clear  string
	// Filtered is set when any filter narrows the list.
	Filtered bool
	// Cursor is set on a page after the first.
	Cursor bool
	// More is where "load more" continues, or empty.
	More string
	// DocsAdmission links the admission guide, or is empty without a docs URL.
	DocsAdmission string
}

// midnightUTC is the start of t's day in UTC, where "today" begins for the
// refusal counts.
func midnightUTC(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// refusedLine is one environment and reason a digest was refused today.
type refusedLine struct {
	Environment string
	Count       int64
	Message     string
}

// admittedLine is one caller group the digest was admitted to.
type admittedLine struct {
	Environment string
	Where       string // the cluster, or "a cluster"
	Subject     string // set when there is no cluster to name
	LastAt      time.Time
}

// deploymentsPanel is the artifact page's Deployments section.
type deploymentsPanel struct {
	Admitted    []admittedLine
	Refused     []refusedLine
	HistoryHref string
}

// deployments builds the Deployments section for a digest the caller has
// already passed the placement check for. It is nil when there is nothing to
// say. A caller sees who asked only when they may read every repository that
// places the digest; lifecycle enforces that from the scope passed here, which
// is every repository the caller may read, not just this page's.
func (h *handler) deployments(r *http.Request, d model.Digest) (*deploymentsPanel, error) {
	ctx := r.Context()
	p := principal(r)
	var repoIDs []string
	if !p.Admin {
		all, err := h.opts.Registry.AllRepositories(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing repositories: %w", err)
		}
		for _, repo := range all {
			if readable(r, repo) {
				repoIDs = append(repoIDs, repo.ID)
			}
		}
	}
	admitted, refused, err := h.opts.Lifecycle.DecisionSummary(ctx, d, midnightUTC(time.Now()), p.Admin, repoIDs)
	if err != nil {
		return nil, fmt.Errorf("summarising decisions about %s: %w", d, err)
	}
	if len(admitted) == 0 && len(refused) == 0 {
		return nil, nil
	}
	panel := &deploymentsPanel{HistoryHref: decisionsLink(d)}
	for _, a := range admitted {
		line := admittedLine{Environment: a.Environment, LastAt: a.LastAt, Where: a.Cluster, Subject: a.Subject}
		if a.CallerHidden {
			line.Where, line.Subject = "", ""
			if a.CallerKind == lifecycle.CallerKindCluster {
				line.Where = "a cluster"
			} else {
				line.Subject = "CI"
			}
		}
		panel.Admitted = append(panel.Admitted, line)
	}
	for _, f := range refused {
		panel.Refused = append(panel.Refused, refusedLine{Environment: f.Environment, Count: f.Count, Message: f.Message(d)})
	}
	return panel, nil
}

func decisionCaller(run lifecycle.DecisionRun) string {
	if run.CallerHidden {
		if run.CallerKind == lifecycle.CallerKindCluster {
			return "a cluster"
		}
		return "CI"
	}
	var parts []string
	for _, p := range []string{run.Cluster, run.Namespace, run.Workload} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return run.Subject
	}
	return strings.Join(parts, " / ")
}

func (h *handler) decisions(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	decision := query.Get("decision")
	if decision != "approved" && decision != "denied" {
		decision = ""
	}
	environment := query.Get("env")
	cursor, hasCursor := parseDecisionCursor(query.Get("before"))

	data := decisionsPage{chrome: h.chrome(r, "Decisions", crumb{"decisions", ""})}
	if h.opts.DocsURL != "" {
		data.DocsAdmission = strings.TrimRight(h.opts.DocsURL, "/") + "/kubernetes-admission.html"
	}
	filter := lifecycle.DecisionFilter{Decision: decision, Environment: environment, Limit: pageSize}
	if hasCursor {
		filter.Before = &cursor
		data.Cursor = true
	}

	// A digest that does not parse is not a filter that matches nothing but
	// no question at all: the lifecycle service is not asked.
	validDigest := true
	if raw := query.Get("digest"); raw != "" {
		d, err := model.ParseDigest(raw)
		if err != nil {
			validDigest = false
		} else {
			filter.Digest = &d
			data.Digest = d.String()
			data.Clear = decisionsQuery(decision, environment, "", "")
		}
	}
	data.Filtered = decision != "" || environment != "" || query.Get("digest") != ""

	for _, f := range []struct{ label, value string }{{"all", ""}, {"denied", "denied"}, {"approved", "approved"}} {
		data.DecisionFilters = append(data.DecisionFilters, stateFilter{
			Label: f.label, Href: decisionsQuery(f.value, environment, data.Digest, ""), Active: f.value == decision})
	}
	stages, err := h.opts.Lifecycle.ListStages(r.Context())
	if err != nil {
		h.fail(w, r, fmt.Errorf("listing stages: %w", err))
		return
	}
	names := make([]string, 0, len(stages)+1)
	found := environment == ""
	for _, s := range stages {
		names = append(names, s.Name)
		found = found || s.Name == environment
	}
	if !found {
		names = append(names, environment)
	}
	data.EnvFilters = append(data.EnvFilters, stateFilter{Label: "all", Href: decisionsQuery(decision, "", data.Digest, ""), Active: environment == ""})
	for _, n := range names {
		data.EnvFilters = append(data.EnvFilters, stateFilter{Label: n, Href: decisionsQuery(decision, n, data.Digest, ""), Active: n == environment})
	}

	if validDigest {
		// An administrator is unscoped. Everyone else sees the decisions about
		// digests placed in a repository they may read, and nothing at all when
		// there is none (invariant I2).
		p := principal(r)
		filter.Admin = p.Admin
		if !p.Admin {
			all, err := h.opts.Registry.AllRepositories(r.Context())
			if err != nil {
				h.fail(w, r, fmt.Errorf("listing repositories: %w", err))
				return
			}
			for _, repo := range all {
				if readable(r, repo) {
					filter.RepoIDs = append(filter.RepoIDs, repo.ID)
				}
			}
		}
		runs, more, err := h.opts.Lifecycle.ListDecisionRuns(r.Context(), filter)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		for _, run := range runs {
			row := decisionRow{
				At: run.LastAt, Caller: decisionCaller(run), Digest: run.Digest.String(),
				Environment: run.Environment, Denied: !run.Approved, Count: run.Count,
			}
			if run.Repository != "" {
				row.Href = artifactHref(run.Repository, "", run.Digest)
			}
			row.Answer = run.Message()
			data.Rows = append(data.Rows, row)
		}
		if more && len(runs) > 0 {
			data.More = decisionsQuery(decision, environment, data.Digest, encodeDecisionCursor(runs[len(runs)-1].Oldest))
		}
	}
	h.render(w, r, "decisions", "decision-rows", http.StatusOK, data)
}
