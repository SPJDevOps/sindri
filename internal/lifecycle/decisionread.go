package lifecycle

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

// decisionScanLimit bounds how many log rows one ListDecisionRuns call
// examines, so a log of millions of rows cannot make a page slow.
const decisionScanLimit = 5000

// DecisionFilter narrows ListDecisionRuns. Admin lifts the placement scope and
// shows every row. Without it the scope always applies: only digests placed in
// a repository of RepoIDs are shown, and nil or empty RepoIDs mean no rows.
type DecisionFilter struct {
	Admin       bool
	RepoIDs     []string
	Digest      *model.Digest
	Decision    string // "", "approved", or "denied"
	Environment string // "" for all
	Before      *DecisionCursor
	Limit       int // runs
}

// DecisionCursor is a position in the log: rows strictly older than it.
type DecisionCursor struct {
	At time.Time
	ID int64
}

// DecisionRun is consecutive identical decisions, newest first.
type DecisionRun struct {
	Digest                       model.Digest
	Environment                  string
	Approved                     bool
	Reason                       string
	Subject                      string
	Cluster, Namespace, Workload string // "" when the caller did not say
	Count                        int64
	FirstAt, LastAt              time.Time
	// Repository is the first readable repository, by name, that places the
	// digest ("" when none does): where the page links the digest.
	Repository string
	// Oldest is the run's oldest row, the cursor for the next page.
	Oldest DecisionCursor
	// CallerHidden is set when the reader may not read every repository that
	// places the digest: deduplication means another tenant may have asked
	// about it, so Subject, Cluster, Namespace, and Workload are cleared and
	// CallerKind says only "cluster" or "ci".
	CallerHidden bool
	CallerKind   string
}

// Caller kinds a hidden run shows instead of its caller.
const (
	CallerKindCluster = "cluster"
	CallerKindCI      = "ci"
)

// currentPlacements returns every repository id that places each digest now,
// in one query.
func (s *Service) currentPlacements(ctx context.Context, digests []string) (map[string]map[uuid.UUID]bool, error) {
	out := map[string]map[uuid.UUID]bool{}
	if len(digests) == 0 {
		return out, nil
	}
	rows, err := s.q.PlacingRepositoryIDsForDigests(ctx, digests)
	if err != nil {
		return nil, fmt.Errorf("finding every repository that places the digests: %w", err)
	}
	for _, r := range rows {
		id, err := uuid.Parse(r.RepoID)
		if err != nil {
			return nil, fmt.Errorf("parsing repository id %q: %w", r.RepoID, err)
		}
		if out[r.Digest] == nil {
			out[r.Digest] = map[uuid.UUID]bool{}
		}
		out[r.Digest][id] = true
	}
	return out, nil
}

// callerHidden decides whether a reader may not see who asked: some repository
// that places the digest now, or placed it when the decision was recorded, is
// outside the reader's. A decision recorded with no known placement is hidden
// too (fail closed). An administrator sees everything.
func callerHidden(admin bool, readable map[uuid.UUID]bool, current map[uuid.UUID]bool, recorded []uuid.UUID, unknown bool) bool {
	if admin {
		return false
	}
	if unknown {
		return true
	}
	for id := range current {
		if !readable[id] {
			return true
		}
	}
	for _, id := range recorded {
		if !readable[id] {
			return true
		}
	}
	return false
}

func readableSet(ids []uuid.UUID) map[uuid.UUID]bool {
	m := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func callerKind(cluster string) string {
	if cluster != "" {
		return CallerKindCluster
	}
	return CallerKindCI
}

// UnknownEnvironmentLabel stands in for an environment that is not configured.
// Such a name is whatever string a caller sent, so it is shown only to a reader
// who may see the caller, and never in a summary.
const UnknownEnvironmentLabel = "an unknown environment"

// Message is RefusalMessage for this run.
func (r DecisionRun) Message() string {
	return RefusalMessage(Decision{Digest: r.Digest, Environment: r.Environment, Reason: r.Reason})
}

// ListDecisionRuns returns up to f.Limit runs and whether more exist. A caller
// that is not an administrator passes the repositories it may read in
// f.RepoIDs (possibly none), and sees only digests placed in one of them (invariant I2).
func (s *Service) ListDecisionRuns(ctx context.Context, f DecisionFilter) (runs []DecisionRun, more bool, err error) {
	if f.Limit <= 0 {
		return nil, false, fmt.Errorf("listing decision runs: limit must be positive, got %d", f.Limit)
	}
	repoIDs, err := parseRepoIDs(f.RepoIDs)
	if err != nil {
		return nil, false, err
	}
	params := db.ListAdmissionDecisionRunsParams{
		Scoped:    !f.Admin,
		RepoIds:   repoIDs,
		ScanLimit: decisionScanLimit,
		RunLimit:  int32(f.Limit) + 1, //nolint:gosec // a page size, far below int32
	}
	if f.Digest != nil {
		params.Digest = pgtype.Text{String: f.Digest.String(), Valid: true}
	}
	if f.Decision != "" {
		params.Decision = pgtype.Text{String: f.Decision, Valid: true}
	}
	if f.Environment != "" {
		params.Environment = pgtype.Text{String: f.Environment, Valid: true}
	}
	if f.Before != nil {
		params.BeforeAt = pgtype.Timestamptz{Time: f.Before.At, Valid: true}
		params.BeforeID = pgtype.Int8{Int64: f.Before.ID, Valid: true}
	}
	rows, err := s.q.ListAdmissionDecisionRuns(ctx, params)
	if err != nil {
		return nil, false, fmt.Errorf("listing decision runs: %w", err)
	}

	if len(rows) > f.Limit {
		rows, more = rows[:f.Limit], true
	} else if len(rows) > 1 && rows[0].Scanned >= decisionScanLimit {
		// The scan stopped at its limit, so the oldest run may continue
		// beyond it. Drop it and say there is more; a lone run is kept and
		// shown in parts.
		rows, more = rows[:len(rows)-1], true
	} else if len(rows) == 1 && rows[0].Scanned >= decisionScanLimit {
		more = true
	}

	digests := make([]string, 0, len(rows))
	for _, r := range rows {
		digests = append(digests, r.Digest)
	}
	placing := map[string]string{}
	if len(digests) > 0 {
		pr, err := s.q.FirstPlacingRepositoryForDigests(ctx, db.FirstPlacingRepositoryForDigestsParams{
			Digests: digests, Scoped: params.Scoped, RepoIds: repoIDs,
		})
		if err != nil {
			return nil, false, fmt.Errorf("finding placing repositories: %w", err)
		}
		for _, p := range pr {
			placing[p.Digest] = p.RepoName
		}
	}

	var current map[string]map[uuid.UUID]bool
	if !f.Admin {
		if current, err = s.currentPlacements(ctx, digests); err != nil {
			return nil, false, err
		}
	}
	readable := readableSet(repoIDs)

	runs = make([]DecisionRun, 0, len(rows))
	for _, r := range rows {
		d, err := model.ParseDigest(r.Digest)
		if err != nil {
			return nil, false, fmt.Errorf("decision log holds malformed digest %q: %w", r.Digest, err)
		}
		run := DecisionRun{
			Digest:      d,
			Environment: r.Environment,
			Approved:    r.Decision == "approved",
			Reason:      r.Reason,
			Subject:     r.Subject,
			Cluster:     r.Cluster.String,
			Namespace:   r.Namespace.String,
			Workload:    r.Workload.String,
			Count:       r.N,
			FirstAt:     r.FirstAt,
			LastAt:      r.LastAt,
			Repository:  placing[r.Digest],
			Oldest:      DecisionCursor{At: r.OldestAt, ID: r.OldestID},
		}
		if callerHidden(f.Admin, readable, current[r.Digest], r.PlacedIds, r.PlacedUnknown) {
			if run.Reason == ReasonUnknownEnvironment {
				run.Environment = UnknownEnvironmentLabel
			}
			run.CallerHidden, run.CallerKind = true, callerKind(run.Cluster)
			run.Subject, run.Cluster, run.Namespace, run.Workload = "", "", "", ""
		}
		runs = append(runs, run)
	}
	return mergeHiddenRuns(runs), more, nil
}

// mergeHiddenRuns joins neighbours that differed only by a caller the reader
// may not see, so hiding does not leak the number of distinct callers. A run
// split across a page boundary may still show twice, once on each page.
func mergeHiddenRuns(runs []DecisionRun) []DecisionRun {
	out := runs[:0]
	for _, r := range runs {
		if n := len(out); n > 0 && r.CallerHidden {
			p := &out[n-1]
			if p.CallerHidden && p.Digest == r.Digest && p.Environment == r.Environment &&
				p.Approved == r.Approved && p.Reason == r.Reason && p.CallerKind == r.CallerKind {
				p.Count += r.Count
				p.FirstAt = r.FirstAt
				p.Oldest = r.Oldest
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

func parseRepoIDs(ids []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil {
			return nil, fmt.Errorf("parsing repository id %q: %w", id, err)
		}
		out = append(out, u)
	}
	return out, nil
}

// Admitted is one caller group whose latest decision on a digest is an
// approval.
type Admitted struct {
	Cluster, Environment, Subject string // Subject set only when Cluster is ""
	LastAt                        time.Time
	// CallerHidden replaces Cluster and Subject with CallerKind, for a reader
	// who may not read every repository that places the digest.
	CallerHidden bool
	CallerKind   string
}

// Refused is the denials of a digest for one environment and reason.
type Refused struct {
	Environment, Reason string
	Count               int64
	LastAt              time.Time
}

// Message is RefusalMessage for that digest and environment.
func (r Refused) Message(d model.Digest) string {
	return RefusalMessage(Decision{Digest: d, Environment: r.Environment, Reason: r.Reason})
}

// DecisionSummary is for an artifact page, whose caller has already passed
// the placement check: groups whose latest decision is an approval, and
// denials since `since` grouped by environment and reason. A caller who is not
// an administrator and may not read every repository that places d (repoIDs
// are the ones they may read) gets approvals without who asked, grouped by
// environment and caller kind. Refusals name no caller and are unchanged.
//
// Refusals are read from the same window, in at most 20 groups, and every
// unknown_environment refusal is one group (see the query).
//
// Approvals are read from the digest's newest 5000 decisions only, so a
// digest asked about on every pod create costs a bounded read. A caller group
// that does not appear in those 5000 drops out of "admitted to", and who is
// shown is decided over the rows in that window.
func (s *Service) DecisionSummary(ctx context.Context, d model.Digest, since time.Time, admin bool, repoIDs []string) (admitted []Admitted, refused []Refused, err error) {
	ids, err := parseRepoIDs(repoIDs)
	if err != nil {
		return nil, nil, err
	}
	readable := readableSet(ids)
	var current map[uuid.UUID]bool
	if !admin {
		all, err := s.currentPlacements(ctx, []string{d.String()})
		if err != nil {
			return nil, nil, err
		}
		current = all[d.String()]
	}
	arows, err := s.q.AdmissionDecisionSummaryAdmitted(ctx, d.String())
	if err != nil {
		return nil, nil, fmt.Errorf("summarizing approvals of %s: %w", d, err)
	}
	type group struct{ env, kind string }
	merged := map[group]int{}
	for _, r := range arows {
		if callerHidden(admin, readable, current, r.PlacedIds, r.PlacedUnknown) {
			g := group{r.Environment, callerKind(r.Cluster)}
			if i, ok := merged[g]; ok {
				if r.At.After(admitted[i].LastAt) {
					admitted[i].LastAt = r.At
				}
				continue
			}
			merged[g] = len(admitted)
			admitted = append(admitted, Admitted{Environment: r.Environment, LastAt: r.At, CallerHidden: true, CallerKind: g.kind})
			continue
		}
		a := Admitted{Cluster: r.Cluster, Environment: r.Environment, LastAt: r.At}
		if !r.HasCluster {
			a.Subject = r.Subject
		}
		admitted = append(admitted, a)
	}
	rrows, err := s.q.AdmissionDecisionSummaryRefused(ctx, db.AdmissionDecisionSummaryRefusedParams{
		Digest: d.String(), Since: since,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("summarizing refusals of %s: %w", d, err)
	}
	for _, r := range rrows {
		// The query collapses every unknown_environment refusal into one group
		// with no environment. The artifact page is a summary, so even an
		// administrator sees the generic label here: the string is
		// caller-supplied text, and /ui/decisions has the details.
		env := UnknownEnvironmentLabel
		if !r.Collapsed {
			env = r.Environment
		}
		refused = append(refused, Refused{Environment: env, Reason: r.Reason, Count: r.N, LastAt: r.LastAt})
	}
	return admitted, refused, nil
}
