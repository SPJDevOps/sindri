package ui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

const environmentsHref = Prefix + "/-/environments"

func environmentsQuery(repo, pkg, diff string) string {
	q := url.Values{}
	if repo != "" {
		q.Set("repo", repo)
	}
	if pkg != "" {
		q.Set("package", pkg)
	}
	if diff != "" {
		q.Set("diff", diff)
	}
	if len(q) == 0 {
		return environmentsHref
	}
	return environmentsHref + "?" + q.Encode()
}

type environmentsPage struct {
	chrome
	Stages []stageData
	Repo   string
	Pkg    string
	Diff   bool
}

type stageData struct {
	Name     string
	Gates    string
	Approved int
	Changes  []eventInfo
	Summary  string
}

type eventInfo struct {
	Digest string
	Repo   string
	Stage  string
	Action string
	Actor  string
	Reason string
	At     time.Time
}

// stageGatesPlain renders a stage's gate rules as plain words, taken from
// configuration: "needs: sbom, scan.max_severity=high".
func stageGatesPlain(gates []lifecycle.GateRule) string {
	if len(gates) == 0 {
		return ""
	}
	parts := make([]string, 0, len(gates))
	for _, g := range gates {
		parts = append(parts, g.String())
	}
	return "needs: " + strings.Join(parts, ", ")
}

// environments serves the lifecycle page: one section per stage, in stage
// order, with the gates each stage requires, the artifacts currently approved
// in repositories the caller may read, and the stage's recent changes. The
// page reports; it never promotes (SIN-102).
func (h *handler) environments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principal(r)

	stages, err := h.opts.Lifecycle.ListStages(ctx)
	if err != nil {
		h.fail(w, r, fmt.Errorf("listing stages: %w", err))
		return
	}

	// Every number on this page is computed over readable repositories only:
	// an admin sees everything, everyone else passes the repositories they
	// may read, and nil means the same to Audit as "every repository".
	var repoIDs []string
	if !p.Admin {
		all, err := h.opts.Registry.AllRepositories(ctx)
		if err != nil {
			h.fail(w, r, fmt.Errorf("listing repositories: %w", err))
			return
		}
		for _, repo := range all {
			if readable(r, repo) {
				repoIDs = append(repoIDs, repo.ID)
			}
		}
	}

	values := r.URL.Query()
	page := environmentsPage{
		chrome: h.chrome(r, "Environments"),
		Stages: make([]stageData, 0, len(stages)),
		Repo:   values.Get("repo"),
		Pkg:    values.Get("package"),
		Diff:   values.Get("diff") == "1",
	}

	for _, s := range stages {
		events, err := h.opts.Lifecycle.Audit(ctx, lifecycle.AuditParams{
			RepositoryIDs: repoIDs,
			Stage:         s.Name,
			Limit:         lifecycle.MaxAuditPage,
		})
		if err != nil {
			h.fail(w, r, fmt.Errorf("reading changes for %s: %w", s.Name, err))
			return
		}

		// The ledger is append-only and Audit returns newest first, so the
		// first event of each (digest, repository) pair is the current state
		// of that subject in that repository at this stage.
		current := make(map[[2]string]lifecycle.Event)
		for _, ev := range events {
			key := [2]string{ev.Digest.String(), ev.Repository}
			if _, seen := current[key]; !seen {
				current[key] = ev
			}
		}

		approved := 0
		changes := make([]eventInfo, 0, len(events))
		for _, ev := range events {
			changes = append(changes, eventInfo{
				Digest: ev.Digest.String(),
				Repo:   ev.Repository,
				Stage:  s.Name,
				Action: string(ev.Action),
				Actor:  ev.Actor,
				Reason: ev.Reason,
				At:     ev.At,
			})
		}
		for _, ev := range current {
			if ev.Action == lifecycle.ActionApprove {
				approved++
			}
		}

		// Severity summary: the newest scan per approved subject, its
		// severity_counts summed over the stage's current approvals. A stage
		// whose subjects have no scan findings reads "clear" (SIN-102).
		summary := "clear"
		if approved > 0 {
			digests := make([]model.Digest, 0, len(current))
			for key := range current {
				if current[key].Action != lifecycle.ActionApprove {
					continue
				}
				if d, err := model.ParseDigest(key[0]); err == nil {
					digests = append(digests, d)
				}
			}
			summaries, err := h.opts.Lifecycle.Summaries(ctx, digests, repoIDs)
			if err != nil {
				h.fail(w, r, fmt.Errorf("summarising %s: %w", s.Name, err))
				return
			}
			counts := map[string]int{}
			for _, sum := range summaries {
				for _, raw := range sum.Scans {
					var scan struct {
						SeverityCounts map[string]int `json:"severity_counts"`
					}
					if json.Unmarshal(raw, &scan) == nil {
						for sev, n := range scan.SeverityCounts {
							counts[strings.ToLower(sev)] += n
						}
					}
					break // newest scan only
				}
			}
			if len(counts) > 0 {
				order := []string{"critical", "high", "medium", "low", "negligible", "unknown"}
				var parts []string
				for _, sev := range order {
					if n := counts[sev]; n > 0 {
						parts = append(parts, fmt.Sprintf("%d %s", n, sev))
					}
				}
				if len(parts) > 0 {
					summary = strings.Join(parts, ", ")
				}
			}
		}

		page.Stages = append(page.Stages, stageData{
			Name:     s.Name,
			Gates:    stageGatesPlain(s.Gates),
			Approved: approved,
			Changes:  changes,
			Summary:  summary,
		})
	}

	h.render(w, r, "environments", "", http.StatusOK, page)
}
