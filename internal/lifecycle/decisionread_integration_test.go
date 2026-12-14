//go:build integration

package lifecycle_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
	runs, more, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Limit: 50})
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
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Limit: 50})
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
		repoIDs []string
		want    []string
	}{
		{"scoped to A", []string{a}, []string{"aa"}},
		{"administrator", nil, []string{"cc", "bb", "aa"}},
		{"no readable repositories", []string{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{RepoIDs: tt.repoIDs, Limit: 50})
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

	page1, more, err := f.svc.ListDecisionRuns(ctx, lifecycle.DecisionFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(page1) != 50 || !more {
		t.Fatalf("page 1: %d runs, more=%v; want 50, true", len(page1), more)
	}
	cur := page1[49].Oldest
	page2, more, err := f.svc.ListDecisionRuns(ctx, lifecycle.DecisionFilter{Limit: 50, Before: &cur})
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
			tt.f.Limit = 50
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
		repoIDs []string
		want    string
	}{
		{"only b readable", []string{b}, "b-repo"},
		{"administrator", nil, "a-repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{RepoIDs: tt.repoIDs, Limit: 50})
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
	runs, _, err := f.svc.ListDecisionRuns(context.Background(), lifecycle.DecisionFilter{Limit: 50})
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
	admitted, refused, err := f.svc.DecisionSummary(context.Background(), d, f.base)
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

func TestDecisionSummary_CountsRefusalsSinceTheCutoffOnly(t *testing.T) {
	f := newDecisionFixture(t)
	d := hexDigest("a")
	f.log(
		logRow{d: d, offsetSec: 1}, logRow{d: d, offsetSec: 2},
		logRow{d: d, offsetSec: 100}, logRow{d: d, offsetSec: 101}, logRow{d: d, offsetSec: 102},
	)
	_, refused, err := f.svc.DecisionSummary(context.Background(), d, f.base.Add(50*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 1 || refused[0].Count != 3 {
		t.Fatalf("refused = %+v, want one group of 3", refused)
	}
}
