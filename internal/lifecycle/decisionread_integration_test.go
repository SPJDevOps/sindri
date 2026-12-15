//go:build integration

package lifecycle_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/testsupport"
)

type decisionFixture struct {
	t    *testing.T
	db   *db.DB
	svc  *lifecycle.Service
	base time.Time
}

func newDecisionFixture(t *testing.T) *decisionFixture {
	t.Helper()
	database := testsupport.MigratedDB(t)
	return &decisionFixture{t: t, db: database, svc: lifecycle.New(database),
		base: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func hexDigest(c string) model.Digest {
	d, err := model.ParseDigest("sha256:" + strings.Repeat(c, 64))
	if err != nil {
		panic(err)
	}
	return d
}

func (f *decisionFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool().Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *decisionFixture) repo(name string) string {
	f.t.Helper()
	var id string
	err := f.db.Pool().QueryRow(context.Background(),
		`INSERT INTO repositories (name, type, protocol, managed_by) VALUES ($1, 'hosted', 'oci', 'api') RETURNING id::text`,
		name).Scan(&id)
	if err != nil {
		f.t.Fatalf("inserting repository %s: %v", name, err)
	}
	return id
}

func (f *decisionFixture) blob(d model.Digest) {
	f.t.Helper()
	f.exec(`INSERT INTO blobs (digest, size, storage_backend) VALUES ($1, 1, 's3') ON CONFLICT DO NOTHING`, d.String())
}

// placeByBlob places d in a repository through repository_blobs.
func (f *decisionFixture) placeByBlob(repoID string, d model.Digest) {
	f.t.Helper()
	f.blob(d)
	f.exec(`INSERT INTO repository_blobs (repo_id, digest) VALUES ($1::uuid, $2)`, repoID, d.String())
}

// placeByTag places d in a repository through a tag.
func (f *decisionFixture) placeByTag(repoID string, d model.Digest) {
	f.t.Helper()
	f.blob(d)
	f.exec(`INSERT INTO packages (repo_id, normalized_name, display_name) VALUES ($1::uuid, 'img', 'img') ON CONFLICT DO NOTHING`, repoID)
	f.exec(`INSERT INTO tags (repo_id, package_id, name, target_digest)
	        SELECT $1::uuid, id, 'latest', $2 FROM packages WHERE repo_id = $1::uuid AND normalized_name = 'img'`, repoID, d.String())
}

// placeByFile places d in a repository through a file, returning nothing; the
// file can be marked gone with goneFile.
func (f *decisionFixture) placeByFile(repoID string, d model.Digest) {
	f.t.Helper()
	f.blob(d)
	f.exec(`INSERT INTO packages (repo_id, normalized_name, display_name) VALUES ($1::uuid, 'pkg', 'pkg') ON CONFLICT DO NOTHING`, repoID)
	f.exec(`INSERT INTO versions (package_id, version) SELECT id, '1' FROM packages WHERE repo_id = $1::uuid AND normalized_name = 'pkg' ON CONFLICT DO NOTHING`, repoID)
	f.exec(`INSERT INTO files (version_id, blob_digest, filename)
	        SELECT v.id, $2, 'f.whl' FROM versions v JOIN packages p ON p.id = v.package_id WHERE p.repo_id = $1::uuid`, repoID, d.String())
}

func (f *decisionFixture) goneFile(d model.Digest) {
	f.t.Helper()
	f.exec(`UPDATE files SET upstream_gone_at = now() WHERE blob_digest = $1`, d.String())
}

type logRow struct {
	d         model.Digest
	env       string
	approved  bool
	reason    string
	subject   string
	cluster   string
	offsetSec int // seconds after the fixture's base time
	// placedIn overrides the recorded placement (hexless repo ids); nullPlaced
	// records none (unknown). By default the row records where the digest is
	// placed when it is logged, as the recorder does.
	placedIn   []string
	nullPlaced bool
}

// currentPlacement is every repository id that places d now.
func (f *decisionFixture) currentPlacement(d model.Digest) []uuid.UUID {
	f.t.Helper()
	rows, err := f.db.Queries().PlacingRepositoryIDsForDigests(context.Background(), []string{d.String()})
	if err != nil {
		f.t.Fatal(err)
	}
	ids := []uuid.UUID{}
	for _, r := range rows {
		ids = append(ids, uuid.MustParse(r.RepoID))
	}
	return ids
}

func (f *decisionFixture) log(rows ...logRow) {
	f.t.Helper()
	params := make([]db.InsertAdmissionDecisionsParams, 0, len(rows))
	for _, r := range rows {
		decision := "denied"
		if r.approved {
			decision = "approved"
		}
		if r.reason == "" {
			r.reason = lifecycle.ReasonNotApproved
			if r.approved {
				r.reason = lifecycle.ReasonApproved
			}
		}
		if r.env == "" {
			r.env = "prod"
		}
		if r.subject == "" {
			r.subject = "svc"
		}
		p := db.InsertAdmissionDecisionsParams{
			At: f.base.Add(time.Duration(r.offsetSec) * time.Second), Digest: r.d.String(),
			Environment: r.env, Decision: decision, Reason: r.reason, Subject: r.subject,
		}
		switch {
		case r.nullPlaced:
		case r.placedIn != nil:
			p.PlacedIn = []uuid.UUID{}
			for _, id := range r.placedIn {
				p.PlacedIn = append(p.PlacedIn, uuid.MustParse(id))
			}
		default:
			p.PlacedIn = f.currentPlacement(r.d)
		}
		if r.cluster != "" {
			p.Cluster = pgtype.Text{String: r.cluster, Valid: true}
		}
		params = append(params, p)
	}
	if _, err := f.db.Queries().InsertAdmissionDecisions(context.Background(), params); err != nil {
		f.t.Fatalf("inserting decisions: %v", err)
	}
}

func digestsOf(runs []lifecycle.DecisionRun) []string {
	var out []string
	for _, r := range runs {
		out = append(out, r.Digest.String()[7:9])
	}
	return out
}

func TestListDecisionRuns_CollapsesConsecutiveIdenticalDecisions(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	f.log(
		logRow{d: d, offsetSec: 1}, logRow{d: d, offsetSec: 2}, logRow{d: d, offsetSec: 3},
		logRow{d: d, approved: true, offsetSec: 4},
		logRow{d: d, offsetSec: 5}, logRow{d: d, offsetSec: 6},
	)
	runs, more, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: true, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if more {
		t.Error("more = true, want false")
	}
	var counts []int64
	for _, r := range runs {
		counts = append(counts, r.Count)
	}
	if fmt.Sprint(counts) != "[2 1 3]" {
		t.Fatalf("counts = %v, want [2 1 3]", counts)
	}
	if !runs[1].Approved || runs[0].Approved {
		t.Errorf("approved flags wrong: %+v", runs)
	}
	if !runs[0].LastAt.After(runs[0].FirstAt) {
		t.Errorf("run 0 first %v last %v", runs[0].FirstAt, runs[0].LastAt)
	}
	if got := runs[0].Message(); got != lifecycle.RefusalMessage(lifecycle.Decision{Digest: d, Environment: "prod", Reason: lifecycle.ReasonNotApproved}) {
		t.Errorf("Message = %q", got)
	}
}

func TestListDecisionRuns_ADifferentCallerOrReasonBreaksARun(t *testing.T) {
	d := hexDigest("a")
	tests := []struct {
		name string
		rows []logRow
	}{
		{"cluster", []logRow{{d: d, cluster: "a", offsetSec: 1}, {d: d, cluster: "b", offsetSec: 2}}},
		{"reason", []logRow{{d: d, reason: lifecycle.ReasonNotApproved, offsetSec: 1}, {d: d, reason: lifecycle.ReasonUnknownEnvironment, offsetSec: 2}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDecisionFixture(t)
			f.log(tt.rows...)
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: true, Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != 2 {
				t.Fatalf("got %d runs, want 2", len(runs))
			}
		})
	}
}

func TestListDecisionRuns_NonAdminSeesOnlyDigestsPlacedInReadableRepositories(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("a-repo"), f.repo("b-repo")
	x, y, z := hexDigest("a"), hexDigest("b"), hexDigest("c")
	f.placeByBlob(a, x)
	f.placeByTag(b, y)
	f.log(logRow{d: x, offsetSec: 1}, logRow{d: y, offsetSec: 2}, logRow{d: z, offsetSec: 3})

	tests := []struct {
		name    string
		admin   bool
		repoIDs []string
		want    []string
	}{
		{"scoped to A", false, []string{a}, []string{"aa"}},
		{"administrator", true, nil, []string{"cc", "bb", "aa"}},
		{"empty RepoIDs", false, []string{}, nil},
		{"nil RepoIDs is not an administrator", false, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: tt.admin, RepoIDs: tt.repoIDs, Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(digestsOf(runs)); got != fmt.Sprint(tt.want) {
				t.Fatalf("digests = %s, want %v", got, tt.want)
			}
		})
	}
}

func TestListDecisionRuns_AnUpstreamGoneFileIsNoLongerAPlacement(t *testing.T) {
	f := newDecisionFixture(t)
	a := f.repo("a-repo")
	x := hexDigest("a")
	f.placeByFile(a, x)
	f.log(logRow{d: x, offsetSec: 1})
	ctx := context.Background()

	runs, _, err := f.svc.ListDecisionRuns(ctx, lifecycle.DecisionFilter{RepoIDs: []string{a}, Limit: 50})
	if err != nil || len(runs) != 1 {
		t.Fatalf("before gone: runs=%d err=%v, want 1", len(runs), err)
	}
	f.goneFile(x)
	runs, _, err = f.svc.ListDecisionRuns(ctx, lifecycle.DecisionFilter{RepoIDs: []string{a}, Limit: 50})
	if err != nil || len(runs) != 0 {
		t.Fatalf("after gone: runs=%d err=%v, want 0", len(runs), err)
	}
}

func TestListDecisionRuns_PagesWithoutRepeatingARun(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	var rows []logRow
	for i := 0; i < 60; i++ {
		rows = append(rows, logRow{d: d, approved: i%2 == 0, offsetSec: i + 1})
	}
	f.log(rows...)
	ctx := context.Background()

	page1, more, err := f.svc.ListDecisionRuns(ctx, lifecycle.DecisionFilter{Admin: true, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 50 || !more {
		t.Fatalf("page 1: %d runs, more=%v; want 50, true", len(page1), more)
	}
	cur := page1[49].Oldest
	page2, more, err := f.svc.ListDecisionRuns(ctx, lifecycle.DecisionFilter{Admin: true, Limit: 50, Before: &cur})
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 10 || more {
		t.Fatalf("page 2: %d runs, more=%v; want 10, false", len(page2), more)
	}
	seen := map[int64]bool{}
	for _, r := range page1 {
		seen[r.Oldest.ID] = true
	}
	for _, r := range page2 {
		if seen[r.Oldest.ID] {
			t.Errorf("run with oldest row %d appears on both pages", r.Oldest.ID)
		}
	}
}

func TestListDecisionRuns_FiltersByDecisionEnvironmentAndDigest(t *testing.T) {
	f := newDecisionFixture(t)
	x, y := hexDigest("a"), hexDigest("b")
	f.log(
		logRow{d: x, env: "prod", offsetSec: 1},
		logRow{d: x, env: "staging", approved: true, offsetSec: 2},
		logRow{d: y, env: "prod", approved: true, offsetSec: 3},
	)
	tests := []struct {
		name string
		f    lifecycle.DecisionFilter
		want int
	}{
		{"denied", lifecycle.DecisionFilter{Decision: "denied"}, 1},
		{"approved", lifecycle.DecisionFilter{Decision: "approved"}, 2},
		{"environment", lifecycle.DecisionFilter{Environment: "staging"}, 1},
		{"digest", lifecycle.DecisionFilter{Digest: &y}, 1},
		{"digest and decision", lifecycle.DecisionFilter{Digest: &x, Decision: "approved"}, 1},
		{"no filter", lifecycle.DecisionFilter{}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.f.Admin, tt.f.Limit = true, 50
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), tt.f)
			if err != nil {
				t.Fatal(err)
			}
			if len(runs) != tt.want {
				t.Fatalf("got %d runs, want %d", len(runs), tt.want)
			}
		})
	}
}

func TestListDecisionRuns_LinksTheFirstReadablePlacingRepository(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("a-repo"), f.repo("b-repo")
	x := hexDigest("a")
	f.placeByBlob(b, x)
	f.placeByBlob(a, x)
	f.log(logRow{d: x, offsetSec: 1})

	tests := []struct {
		name    string
		admin   bool
		repoIDs []string
		want    string
	}{
		{"only b readable", false, []string{b}, "b-repo"},
		{"administrator", true, nil, "a-repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: tt.admin, RepoIDs: tt.repoIDs, Limit: 50})
			if err != nil || len(runs) != 1 {
				t.Fatalf("runs=%d err=%v", len(runs), err)
			}
			if runs[0].Repository != tt.want {
				t.Fatalf("Repository = %q, want %q", runs[0].Repository, tt.want)
			}
		})
	}
}

func TestListDecisionRuns_LeavesRepositoryEmptyWhenNothingPlacesTheDigest(t *testing.T) {
	f := newDecisionFixture(t)
	f.log(logRow{d: hexDigest("a"), offsetSec: 1})
	runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: true, Limit: 50})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
	if runs[0].Repository != "" {
		t.Fatalf("Repository = %q, want empty", runs[0].Repository)
	}
}

func TestDecisionSummary_AdmittedOnlyWhereTheLatestDecisionApproves(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	f.log(
		logRow{d: d, cluster: "k1", approved: true, offsetSec: 1},
		logRow{d: d, cluster: "k1", offsetSec: 2},
		logRow{d: d, cluster: "k2", approved: true, offsetSec: 3},
		logRow{d: d, subject: "ci:build", approved: true, offsetSec: 4},
	)
	admitted, refused, err := f.svc.DecisionSummary(context.Background(), d, f.base, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range admitted {
		got = append(got, fmt.Sprintf("%s|%s|%s", a.Cluster, a.Subject, a.Environment))
	}
	if fmt.Sprint(got) != "[|ci:build|prod k2||prod]" {
		t.Fatalf("admitted = %q", got)
	}
	if len(refused) != 1 || refused[0].Environment != "prod" || refused[0].Reason != lifecycle.ReasonNotApproved || refused[0].Count != 1 {
		t.Fatalf("refused = %+v", refused)
	}
	if refused[0].Message(d) != lifecycle.RefusalMessage(lifecycle.Decision{Digest: d, Environment: "prod", Reason: lifecycle.ReasonNotApproved}) {
		t.Errorf("Message = %q", refused[0].Message(d))
	}
}

func TestDecisionSummary_ReadsOnlyTheNewestDecisions(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	f.log(logRow{d: d, cluster: "old", approved: true, offsetSec: 1})
	f.bulkLog(d, 10, 5000, false) // 5000 newer rows push "old" out of the window
	f.log(logRow{d: d, cluster: "recent", approved: true, offsetSec: 6000})
	admitted, _, err := f.svc.DecisionSummary(context.Background(), d, f.base, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range admitted {
		got = append(got, a.Cluster)
	}
	if fmt.Sprint(got) != "[recent]" {
		t.Fatalf("admitted clusters = %q, want only recent (old is beyond the newest 5000 decisions)", got)
	}
}

func TestDecisionSummary_CountsRefusalsSinceTheCutoffOnly(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	f.log(
		logRow{d: d, offsetSec: 1}, logRow{d: d, offsetSec: 2},
		logRow{d: d, offsetSec: 100}, logRow{d: d, offsetSec: 101}, logRow{d: d, offsetSec: 102},
	)
	_, refused, err := f.svc.DecisionSummary(context.Background(), d, f.base.Add(50*time.Second), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 1 || refused[0].Count != 3 {
		t.Fatalf("refused = %+v, want one group of 3", refused)
	}
}

// bulkLog inserts n rows of one digest at offsets start..start+n-1 seconds,
// cheaply, in one statement. approvedWhenEven alternates the decision by
// offset parity; otherwise every row is denied.
func (f *decisionFixture) bulkLog(d model.Digest, start, n int, alternate bool) {
	f.t.Helper()
	f.exec(`INSERT INTO admission_decisions (at, digest, environment, decision, reason, subject)
	        SELECT $1::timestamptz + make_interval(secs => g), $2, 'prod',
	               CASE WHEN $4 AND g % 2 = 0 THEN 'approved' ELSE 'denied' END,
	               CASE WHEN $4 AND g % 2 = 0 THEN 'approved' ELSE 'not_approved' END,
	               'svc'
	        FROM generate_series($3::int, $3::int + $5::int - 1) g`,
		f.base, d.String(), start, alternate, n)
}

func pageAll(t *testing.T, f *decisionFixture, limit int) (pages [][]lifecycle.DecisionRun) {
	t.Helper()
	var cur *lifecycle.DecisionCursor
	for i := 0; i < 20; i++ {
		runs, more, err := f.svc.ListDecisionRuns(context.Background(),
			lifecycle.DecisionFilter{Admin: true, Limit: limit, Before: cur})
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, runs)
		if !more {
			return pages
		}
		c := runs[len(runs)-1].Oldest
		cur = &c
	}
	t.Fatal("paging did not reach the end in 20 pages")
	return nil
}

func TestListDecisionRuns_PagingPastTheScanLimitNeverRepeatsARunAndReachesTheEnd(t *testing.T) {
	f := newDecisionFixture(t)
	f.bulkLog(hexDigest("a"), 1, 6000, true) // 6000 runs of one row each
	pages := pageAll(t, f, 5500)
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	seen := map[int64]bool{}
	total := 0
	for _, p := range pages {
		for _, r := range p {
			if seen[r.Oldest.ID] {
				t.Fatalf("run with oldest row %d repeated", r.Oldest.ID)
			}
			seen[r.Oldest.ID] = true
			total += int(r.Count)
		}
	}
	if len(seen) != 6000 || total != 6000 {
		t.Fatalf("saw %d runs covering %d rows, want 6000 and 6000", len(seen), total)
	}
}

func TestListDecisionRuns_ALoneRunLongerThanTheScanIsShownInParts(t *testing.T) {
	f := newDecisionFixture(t)
	f.bulkLog(hexDigest("a"), 1, 6000, false)
	pages := pageAll(t, f, 50)
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	if len(pages[0]) != 1 || pages[0][0].Count != 5000 {
		t.Fatalf("page 1 = %d runs, first count %d; want one run of 5000", len(pages[0]), pages[0][0].Count)
	}
	if len(pages[1]) != 1 || pages[1][0].Count != 1000 {
		t.Fatalf("page 2 = %d runs; want one run of 1000", len(pages[1]))
	}
}

func TestListDecisionRuns_APartialRunAtTheScanBoundaryMovesWholeToTheNextPage(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	f.bulkLog(d, 1, 2000, false)   // oldest: one run of 2000 denials
	f.bulkLog(d, 2002, 4000, true) // newer: 4000 runs of one row; the oldest approves
	pages := pageAll(t, f, 5500)
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	if len(pages[0]) != 4000 {
		t.Fatalf("page 1 has %d runs, want 4000 (partial run dropped)", len(pages[0]))
	}
	if len(pages[1]) != 1 || pages[1][0].Count != 2000 {
		t.Fatalf("page 2 = %d runs, first count %d; want the whole run of 2000", len(pages[1]), pages[1][0].Count)
	}
}

// sharedDigest places one digest in repositories a and b and logs decisions
// from cluster k-b (subject ci:b) in two runs separated by a decision from
// another cluster that is also hidden from a reader of a alone.
func TestDecisionRuns_CallerIsHiddenWhenAnUnreadableRepositoryAlsoPlacesTheDigest(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	d, only := hexDigest("d"), hexDigest("e")
	f.placeByBlob(a, d)
	f.placeByTag(b, d)
	f.placeByBlob(a, only)
	f.log(
		logRow{d: d, cluster: "k-b", subject: "ci:b", offsetSec: 1},
		logRow{d: d, cluster: "k-b", subject: "ci:b", offsetSec: 2},
		logRow{d: d, cluster: "k-c", subject: "ci:c", offsetSec: 3},
		logRow{d: only, cluster: "k-a", subject: "ci:a", offsetSec: 4},
	)
	list := func(admin bool, repos ...string) []lifecycle.DecisionRun {
		runs, _, err := f.svc.ListDecisionRuns(context.Background(),
			lifecycle.DecisionFilter{Admin: admin, RepoIDs: repos, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return runs
	}
	byDigest := func(runs []lifecycle.DecisionRun, d model.Digest) (out []lifecycle.DecisionRun) {
		for _, r := range runs {
			if r.Digest == d {
				out = append(out, r)
			}
		}
		return out
	}

	hidden := byDigest(list(false, a), d)
	if len(hidden) != 1 {
		t.Fatalf("reader of a: %d runs for the shared digest, want 1 merged: %+v", len(hidden), hidden)
	}
	r := hidden[0]
	if !r.CallerHidden || r.CallerKind != "cluster" || r.Cluster != "" || r.Subject != "" || r.Namespace != "" || r.Workload != "" {
		t.Errorf("caller not hidden: %+v", r)
	}
	if r.Count != 3 || !r.FirstAt.Equal(f.base.Add(1*time.Second)) || !r.LastAt.Equal(f.base.Add(3*time.Second)) {
		t.Errorf("merged run count/first/last = %d %v %v", r.Count, r.FirstAt, r.LastAt)
	}
	if !r.Oldest.At.Equal(f.base.Add(1 * time.Second)) {
		t.Errorf("Oldest cursor %v, want the older run's", r.Oldest)
	}
	for name, runs := range map[string][]lifecycle.DecisionRun{"reader of a and b": list(false, a, b), "admin": list(true)} {
		got := byDigest(runs, d)
		if len(got) != 2 || got[0].CallerHidden || got[0].Cluster != "k-c" || got[1].Cluster != "k-b" || got[1].Subject != "ci:b" || got[1].Count != 2 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if got := byDigest(list(false, a), only); len(got) != 1 || got[0].CallerHidden || got[0].Cluster != "k-a" {
		t.Errorf("a digest placed only in a must show its caller to a reader of a: %+v", got)
	}
}

func TestDecisionSummary_HidesWhoAskedWhenAnUnreadableRepositoryAlsoPlacesTheDigest(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	d := hexDigest("d")
	f.placeByBlob(a, d)
	f.placeByBlob(b, d)
	f.log(
		logRow{d: d, cluster: "k-b", approved: true, offsetSec: 1},
		logRow{d: d, cluster: "k-c", approved: true, offsetSec: 2},
		logRow{d: d, subject: "ci:b", approved: true, offsetSec: 3},
		logRow{d: d, cluster: "k-x", approved: true, offsetSec: 4},
		logRow{d: d, cluster: "k-x", offsetSec: 5},
	)
	admitted, refused, err := f.svc.DecisionSummary(context.Background(), d, f.base, false, []string{a})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range admitted {
		if x.Cluster != "" || x.Subject != "" || !x.CallerHidden {
			t.Errorf("caller leaked: %+v", x)
		}
		got = append(got, x.CallerKind+"|"+x.Environment+"|"+x.LastAt.Sub(f.base).String())
	}
	if fmt.Sprint(got) != "[ci|prod|3s cluster|prod|2s]" {
		t.Errorf("admitted = %v (k-x is refused last, so it is not admitted)", got)
	}
	if len(refused) != 1 {
		t.Errorf("refused = %+v", refused)
	}
	full, _, err := f.svc.DecisionSummary(context.Background(), d, f.base, false, []string{a, b})
	if err != nil || len(full) != 3 || full[0].CallerHidden {
		t.Errorf("a reader of both sees callers: %+v %v", full, err)
	}
}

func (f *decisionFixture) removePlacements(repoID string) {
	f.t.Helper()
	f.exec(`DELETE FROM repository_blobs WHERE repo_id = $1::uuid`, repoID)
	f.exec(`DELETE FROM tags WHERE repo_id = $1::uuid`, repoID)
}

func TestListDecisionRuns_ACallerStaysHiddenAfterTheUnreadablePlacementIsRemoved(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	d := hexDigest("d")
	f.placeByBlob(a, d)
	f.placeByTag(b, d)
	// Recorded through the real sink, while both repositories placed d.
	err := lifecycle.NewDecisionSink(f.db, nil).InsertDecisions(context.Background(), []lifecycle.DecisionRecord{{
		At: f.base, Digest: d.String(), Environment: "prod", Decision: "denied", Reason: lifecycle.ReasonNotApproved,
		Caller: lifecycle.DecisionCaller{Subject: "ci:b", Cluster: "k-b"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	f.removePlacements(b)

	runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{RepoIDs: []string{a}, Limit: 10})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%d err=%v", len(runs), err)
	}
	if r := runs[0]; !r.CallerHidden || r.Cluster != "" || r.Subject != "" {
		t.Errorf("the caller leaked after team-b's placement was removed: %+v", r)
	}
	summaryRuns, _, _ := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{RepoIDs: []string{a, b}, Limit: 10})
	if len(summaryRuns) != 1 || summaryRuns[0].CallerHidden || summaryRuns[0].Cluster != "k-b" {
		t.Errorf("a reader of both must see the caller: %+v", summaryRuns)
	}
}

func TestListDecisionRuns_ARowWithNoRecordedPlacementIsHiddenFromANonAdmin(t *testing.T) {
	f := newDecisionFixture(t)
	a := f.repo("team-a")
	d := hexDigest("d")
	f.placeByBlob(a, d)
	f.log(logRow{d: d, cluster: "k-a", nullPlaced: true, offsetSec: 1})
	runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{RepoIDs: []string{a}, Limit: 10})
	if err != nil || len(runs) != 1 || !runs[0].CallerHidden || runs[0].Cluster != "" {
		t.Fatalf("non-admin: %+v %v", runs, err)
	}
	runs, _, err = f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: true, Limit: 10})
	if err != nil || len(runs) != 1 || runs[0].CallerHidden || runs[0].Cluster != "k-a" {
		t.Fatalf("admin: %+v %v", runs, err)
	}
}

func TestDecisionSummary_ACallerStaysHiddenAfterTheUnreadablePlacementIsRemovedOrUnrecorded(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	d, u := hexDigest("d"), hexDigest("e")
	f.placeByBlob(a, d)
	f.placeByTag(b, d)
	f.placeByBlob(a, u)
	f.log(
		logRow{d: d, cluster: "k-b", approved: true, offsetSec: 1},
		logRow{d: u, cluster: "k-u", approved: true, nullPlaced: true, offsetSec: 2},
	)
	f.removePlacements(b)
	for _, tc := range []struct {
		name string
		d    model.Digest
	}{{"placement removed", d}, {"placement unrecorded", u}} {
		admitted, _, err := f.svc.DecisionSummary(context.Background(), tc.d, f.base, false, []string{a})
		if err != nil || len(admitted) != 1 || !admitted[0].CallerHidden || admitted[0].Cluster != "" || admitted[0].Subject != "" {
			t.Errorf("%s: %+v %v", tc.name, admitted, err)
		}
		admitted, _, err = f.svc.DecisionSummary(context.Background(), tc.d, f.base, true, nil)
		if err != nil || len(admitted) != 1 || admitted[0].CallerHidden || admitted[0].Cluster == "" {
			t.Errorf("%s as admin: %+v %v", tc.name, admitted, err)
		}
	}
}

func TestDecisionSink_RecordsWhereTheDigestIsPlaced(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	placed, unplaced := hexDigest("d"), hexDigest("e")
	f.placeByBlob(a, placed)
	f.placeByTag(b, placed)
	rec := func(d model.Digest) lifecycle.DecisionRecord {
		return lifecycle.DecisionRecord{At: f.base, Digest: d.String(), Environment: "prod", Decision: "denied",
			Reason: lifecycle.ReasonNotApproved, Caller: lifecycle.DecisionCaller{Subject: "svc"}}
	}
	if err := lifecycle.NewDecisionSink(f.db, nil).InsertDecisions(context.Background(), []lifecycle.DecisionRecord{rec(placed), rec(unplaced)}); err != nil {
		t.Fatal(err)
	}
	get := func(d model.Digest) (ids []string, isNull bool) {
		var arr []string
		if err := f.db.Pool().QueryRow(context.Background(),
			`SELECT placed_in::text[] FROM admission_decisions WHERE digest = $1`, d.String()).Scan(&arr); err != nil {
			t.Fatal(err)
		}
		return arr, arr == nil
	}
	ids, isNull := get(placed)
	if isNull || len(ids) != 2 || (ids[0] != a || ids[1] != b) && (ids[0] != b || ids[1] != a) {
		t.Errorf("placed digest records %v (null=%v), want {a,b}", ids, isNull)
	}
	ids, isNull = get(unplaced)
	if isNull || len(ids) != 0 {
		t.Errorf("unplaced digest records %v (null=%v), want an empty array", ids, isNull)
	}
}

func TestListDecisionRuns_ACallerStaysHiddenWhenTheDigestWasPlacedNowhereAtDecisionTime(t *testing.T) {
	f := newDecisionFixture(t)
	a := f.repo("team-a")
	d, s := hexDigest("d"), hexDigest("e")
	// Asked about before anyone pushed it: recorded as placed nowhere ('{}').
	f.log(logRow{d: d, cluster: "k-b", offsetSec: 1, placedIn: []string{}})
	f.placeByBlob(a, d)
	// A sibling row of the same run, recorded after the push, must not mask it.
	f.placeByBlob(a, s)
	f.log(
		logRow{d: s, cluster: "k-b", offsetSec: 1, placedIn: []string{}},
		logRow{d: s, cluster: "k-b", offsetSec: 2},
	)
	for _, dg := range []model.Digest{d, s} {
		runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{RepoIDs: []string{a}, Digest: &dg, Limit: 10})
		if err != nil || len(runs) != 1 || !runs[0].CallerHidden || runs[0].Cluster != "" {
			t.Fatalf("reader of team-a, %s: %+v %v", dg, runs, err)
		}
		runs, _, err = f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Admin: true, Digest: &dg, Limit: 10})
		if err != nil || len(runs) != 1 || runs[0].CallerHidden || runs[0].Cluster != "k-b" {
			t.Fatalf("admin, %s: %+v %v", dg, runs, err)
		}
	}
}

func TestDecisionSummary_ACallerStaysHiddenWhenTheDigestWasPlacedNowhereAtDecisionTime(t *testing.T) {
	f := newDecisionFixture(t)
	a := f.repo("team-a")
	d := hexDigest("d")
	f.log(logRow{d: d, cluster: "k-b", approved: true, offsetSec: 1, placedIn: []string{}})
	f.placeByBlob(a, d)
	// A later approval from the same caller group, recorded after the push.
	f.log(logRow{d: d, cluster: "k-b", approved: true, offsetSec: 2})
	admitted, _, err := f.svc.DecisionSummary(context.Background(), d, f.base, false, []string{a})
	if err != nil || len(admitted) != 1 || !admitted[0].CallerHidden || admitted[0].Cluster != "" {
		t.Errorf("reader of team-a: %+v %v", admitted, err)
	}
	admitted, _, err = f.svc.DecisionSummary(context.Background(), d, f.base, true, nil)
	if err != nil || len(admitted) != 1 || admitted[0].CallerHidden || admitted[0].Cluster != "k-b" {
		t.Errorf("admin: %+v %v", admitted, err)
	}
}

func TestDecisionSummary_CollapsesEveryUnknownEnvironmentIntoOneGroup(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	var rows []logRow
	for i := range 40 {
		rows = append(rows, logRow{d: d, env: fmt.Sprintf("flood-%d", i), reason: lifecycle.ReasonUnknownEnvironment, offsetSec: i + 1})
	}
	rows = append(rows, logRow{d: d, env: "prod", offsetSec: 100})
	f.log(rows...)
	for _, admin := range []bool{true, false} {
		_, refused, err := f.svc.DecisionSummary(context.Background(), d, f.base, admin, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(refused) != 2 {
			t.Fatalf("admin=%v: refused = %+v, want the prod group and one collapsed group", admin, refused)
		}
		var unknown lifecycle.Refused
		for _, r := range refused {
			if r.Reason == lifecycle.ReasonUnknownEnvironment {
				unknown = r
			}
		}
		if unknown.Count != 40 || unknown.Environment != lifecycle.UnknownEnvironmentLabel {
			t.Errorf("admin=%v: unknown group = %+v, want 40 under the generic label", admin, unknown)
		}
		if m := unknown.Message(d); strings.Contains(m, "flood-") {
			t.Errorf("message leaks the caller's string: %s", m)
		}
	}
}

func TestListDecisionRuns_AHiddenCallersUnknownEnvironmentIsNotShownToANonAdmin(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	d := hexDigest("d")
	f.placeByBlob(a, d)
	f.placeByBlob(b, d)
	f.log(logRow{d: d, env: "team-b-secret-env", reason: lifecycle.ReasonUnknownEnvironment, cluster: "k-b", offsetSec: 1})
	list := func(admin bool, repos ...string) lifecycle.DecisionRun {
		runs, _, err := f.svc.ListDecisionRuns(context.Background(),
			lifecycle.DecisionFilter{Admin: admin, RepoIDs: repos, Limit: 10})
		if err != nil || len(runs) != 1 {
			t.Fatalf("runs = %+v, err %v", runs, err)
		}
		return runs[0]
	}
	hidden := list(false, a)
	if hidden.Environment != lifecycle.UnknownEnvironmentLabel || strings.Contains(hidden.Message(), "team-b-secret-env") ||
		!strings.Contains(hidden.Message(), "not approved for an unknown environment") {
		t.Errorf("non-admin run = %q / %q", hidden.Environment, hidden.Message())
	}
	if got := list(true); got.Environment != "team-b-secret-env" {
		t.Errorf("admin sees %q, want the real value", got.Environment)
	}
	if got := list(false, a, b); got.Environment != "team-b-secret-env" {
		t.Errorf("a fully entitled reader sees %q, want the real value", got.Environment)
	}
}

func TestListDecisionRuns_AnEnvironmentFilterIsNoOracleForUnknownEnvironments(t *testing.T) {
	f := newDecisionFixture(t)
	a, b := f.repo("team-a"), f.repo("team-b")
	d := hexDigest("d")
	f.placeByBlob(a, d)
	f.placeByBlob(b, d)
	f.log(
		logRow{d: d, env: "secret-env", reason: lifecycle.ReasonUnknownEnvironment, cluster: "k-b", offsetSec: 1},
		logRow{d: d, env: "prod", approved: true, offsetSec: 2},
	)
	list := func(admin bool, env string) ([]lifecycle.DecisionRun, bool) {
		runs, more, err := f.svc.ListDecisionRuns(context.Background(),
			lifecycle.DecisionFilter{Admin: admin, RepoIDs: []string{a}, Environment: env, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return runs, more
	}
	guess, gmore := list(false, "secret-env")
	never, nmore := list(false, "never-used")
	if len(guess) != 0 || gmore || len(never) != 0 || nmore {
		t.Errorf("guess = %+v/%v, never-used = %+v/%v; want both empty", guess, gmore, never, nmore)
	}
	if runs, _ := list(true, "secret-env"); len(runs) != 1 || runs[0].Environment != "secret-env" {
		t.Errorf("admin filter = %+v, want the run", runs)
	}
	if runs, _ := list(false, "prod"); len(runs) != 1 || runs[0].Environment != "prod" {
		t.Errorf("non-admin prod filter = %+v, want the prod run", runs)
	}
}
