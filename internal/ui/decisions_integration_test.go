//go:build integration

package ui

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

// decisionSeed is n identical decisions, newest at base.
type decisionSeed struct {
	d        model.Digest
	env      string
	approved bool
	// unknownEnv records the denial as unknown_environment, as the API does for
	// an environment no stage has.
	unknownEnv bool
	subject    string
	cluster    string
	n          int
	base       time.Time
}

func (e *env) logDecisions(seeds ...decisionSeed) {
	e.t.Helper()
	var rows []db.InsertAdmissionDecisionsParams
	for _, s := range seeds {
		decision, reason := "denied", lifecycle.ReasonNotApproved
		if s.unknownEnv {
			reason = lifecycle.ReasonUnknownEnvironment
		}
		if s.approved {
			decision, reason = "approved", lifecycle.ReasonApproved
		}
		if s.env == "" {
			s.env = "prod"
		}
		if s.subject == "" {
			s.subject = "svc"
		}
		if s.base.IsZero() {
			s.base = time.Now().Add(-time.Hour)
		}
		for i := range s.n {
			p := db.InsertAdmissionDecisionsParams{
				At: s.base.Add(-time.Duration(i) * time.Second), Digest: s.d.String(), Environment: s.env,
				Decision: decision, Reason: reason, Subject: s.subject,
			}
			if s.cluster != "" {
				p.Cluster = pgtype.Text{String: s.cluster, Valid: true}
			}
			rows = append(rows, p)
		}
	}
	// Record where each digest is placed, as the recorder does at flush time.
	placed := map[string][]uuid.UUID{}
	for _, r := range rows {
		if _, ok := placed[r.Digest]; ok {
			continue
		}
		prs, err := db.New(e.pool).PlacingRepositoryIDsForDigests(e.t.Context(), []string{r.Digest})
		if err != nil {
			e.t.Fatalf("PlacingRepositoryIDsForDigests: %v", err)
		}
		ids := []uuid.UUID{}
		for _, pr := range prs {
			ids = append(ids, uuid.MustParse(pr.RepoID))
		}
		placed[r.Digest] = ids
	}
	for i := range rows {
		rows[i].PlacedIn = placed[rows[i].Digest]
	}
	if _, err := db.New(e.pool).InsertAdmissionDecisions(e.t.Context(), rows); err != nil {
		e.t.Fatalf("InsertAdmissionDecisions: %v", err)
	}
}

func refusal(d model.Digest, env string) string {
	return lifecycle.RefusalMessage(lifecycle.Decision{Digest: d, Environment: env, Reason: lifecycle.ReasonNotApproved})
}

func TestDecisions_ReaderSeesOnlyDecisionsAboutDigestsTheyMayRead(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dec-a")
	b := e.push("team-b", "app", "1.0", "dec-b")
	e.logDecisions(decisionSeed{d: a, n: 1}, decisionSeed{d: b, n: 1})

	r := e.get("alice", "/ui/decisions")
	if r.status != http.StatusOK {
		t.Fatalf("status %d", r.status)
	}
	if !strings.Contains(r.body, refusal(a, "prod")) {
		t.Errorf("alice does not see the team-a refusal:\n%s", r.body)
	}
	if strings.Contains(r.body, b.String()) || strings.Contains(r.body, short12(b)) {
		t.Errorf("alice sees the team-b digest")
	}
	r = e.get("alice", "/ui/decisions?digest="+url.QueryEscape(b.String()))
	if r.status != http.StatusOK || !strings.Contains(r.body, "No decisions") || strings.Contains(r.body, "<tr") {
		t.Errorf("the digest filter on an unreadable digest: %d\n%s", r.status, r.body)
	}
}

func short12(d model.Digest) string { return shortDigest(d.String()) }

func TestDecisions_AUserWhoCanReadNothingSeesTheEmptyState(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dec-none")
	e.logDecisions(decisionSeed{d: a, n: 2})
	// "nobody" is signed in but belongs to no group that reads anything.
	who["nobody"] = auth.Principal{Subject: "user:nobody", Kind: auth.KindUser, Groups: []string{"team:none"}}
	t.Cleanup(func() { delete(who, "nobody") })

	r := e.get("nobody", "/ui/decisions")
	if r.status != http.StatusOK {
		t.Fatalf("status %d", r.status)
	}
	if !strings.Contains(r.body, "No decisions recorded yet") || strings.Contains(r.body, short12(a)) {
		t.Errorf("a user who reads nothing must see the empty state:\n%s", r.body)
	}
}

func TestDecisions_AdminSeesADigestPlacedNowhere(t *testing.T) {
	e := newEnv(t)
	d := digestFrom("f")
	e.logDecisions(decisionSeed{d: d, n: 1})
	r := e.get("admin", "/ui/decisions")
	if !strings.Contains(r.body, refusal(d, "prod")) {
		t.Errorf("admin does not see a decision about an unplaced digest:\n%s", r.body)
	}
	if strings.Contains(r.body, `/-/artifact?`) {
		t.Errorf("an unplaced digest must not be linked")
	}
	if r := e.get("alice", "/ui/decisions"); strings.Contains(r.body, short12(d)) {
		t.Errorf("alice sees an unplaced digest")
	}
}

func digestFrom(c string) model.Digest {
	d, err := model.ParseDigest("sha256:" + strings.Repeat(c, 64))
	if err != nil {
		panic(err)
	}
	return d
}

func TestDecisions_ADenialShowsTheRefusalSentenceAndACount(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dec-count")
	e.logDecisions(decisionSeed{d: a, n: 4})
	r := e.get("alice", "/ui/decisions")
	if got := strings.Count(r.body, refusal(a, "prod")); got != 1 {
		t.Errorf("the sentence appears %d times, want 1:\n%s", got, r.body)
	}
	if !strings.Contains(r.body, "×4") {
		t.Errorf("no ×4 in:\n%s", r.body)
	}
	if !strings.Contains(r.body, `/ui/r/team-a/-/artifact?`) {
		t.Errorf("the digest does not link to its artifact page")
	}
}

func TestDecisions_MalformedFiltersFallBackSafely(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dec-bad")
	e.logDecisions(decisionSeed{d: a, n: 1})
	tests := []struct {
		name, query string
		wantRow     bool
		wantEmpty   bool
	}{
		{"unknown decision shows all", "?decision=bogus", true, false},
		{"malformed digest shows the empty state", "?digest=nope", false, true},
		{"unknown environment shows an empty list", "?env=nowhere", false, false},
		{"unparsable cursor is ignored", "?before=garbage", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := e.get("alice", "/ui/decisions"+tc.query)
			if r.status != http.StatusOK {
				t.Fatalf("status %d", r.status)
			}
			if got := strings.Contains(r.body, refusal(a, "prod")); got != tc.wantRow {
				t.Errorf("row shown = %v, want %v", got, tc.wantRow)
			}
			if got := strings.Contains(r.body, "No decisions"); got != (tc.wantEmpty || !tc.wantRow) {
				t.Errorf("empty state shown = %v", got)
			}
		})
	}
}

var moreHref = regexp.MustCompile(`data-more="[^"]+" hx-get="([^"]+)"`)

func TestDecisions_LoadMoreContinuesAfterTheLastRun(t *testing.T) {
	e := newEnv(t)
	// 60 runs: alternating environments break each run, one row each.
	var seeds []decisionSeed
	base := time.Now().Add(-2 * time.Hour)
	for i := range 60 {
		d := e.push("team-a", "app", fmt.Sprintf("v%d", i), fmt.Sprintf("more-%d", i))
		seeds = append(seeds, decisionSeed{d: d, n: 1, base: base.Add(-time.Duration(i) * time.Minute)})
	}
	e.logDecisions(seeds...)

	first := e.get("alice", "/ui/decisions")
	if got := strings.Count(first.body, "<tr class=\"denied\">"); got != pageSize {
		t.Fatalf("first page has %d rows, want %d", got, pageSize)
	}
	m := moreHref.FindStringSubmatch(first.body)
	if m == nil {
		t.Fatalf("no load-more link on the first page")
	}
	part := e.get("alice", m[1], "HX-Request", "true")
	if part.status != http.StatusOK {
		t.Fatalf("partial status %d", part.status)
	}
	if got := strings.Count(part.body, "<tr class=\"denied\">"); got != 10 {
		t.Errorf("the partial has %d rows, want 10", got)
	}
	if strings.Contains(part.body, "<html") || strings.Contains(part.body, "hx-get") {
		t.Errorf("the partial is a whole page or offers more:\n%s", part.body)
	}
}

func TestDecisions_ApprovalShowsCallerAndIsNotRed(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dec-ok")
	e.logDecisions(decisionSeed{d: a, n: 1, approved: true, cluster: "kind-a"})
	r := e.get("alice", "/ui/decisions?decision=approved")
	if !strings.Contains(r.body, "kind-a") || strings.Contains(r.body, `<tr class="denied">`) {
		t.Errorf("approval row wrong:\n%s", r.body)
	}
	if r := e.get("alice", "/ui/decisions?decision=denied"); strings.Contains(r.body, "kind-a") {
		t.Errorf("the denied filter shows an approval")
	}
}

func TestDecisions_ACallerIsHiddenWhenTheDigestIsAlsoPlacedInAnUnreadableRepository(t *testing.T) {
	e := newEnv(t)
	// One layer pushed to both repositories gives one blob digest placed in each.
	a := e.push("team-a", "app", "1.0", "shared-base")
	b := e.push("team-b", "app", "1.0", "shared-base")
	if a != b {
		t.Fatalf("setup: %s != %s", a, b)
	}
	e.logDecisions(
		decisionSeed{d: a, n: 2, cluster: "k-b", subject: "ci:b"},
		decisionSeed{d: a, n: 1, cluster: "k-b", subject: "ci:b", base: time.Now().Add(-3 * time.Hour)},
	)
	r := e.get("alice", "/ui/decisions")
	if strings.Contains(r.body, "k-b") || strings.Contains(r.body, "ci:b") {
		t.Errorf("alice sees team-b's caller:\n%s", r.body)
	}
	if !strings.Contains(r.body, "a cluster") || !strings.Contains(r.body, "×3") {
		t.Errorf("alice does not see the generic caller and merged count:\n%s", r.body)
	}
	if r := e.get("admin", "/ui/decisions"); !strings.Contains(r.body, "k-b") {
		t.Errorf("admin does not see the caller")
	}
}

var htmlTags = regexp.MustCompile(`<[^>]*>`)

// text is a page's visible words: tags gone, whitespace collapsed.
func text(body string) string {
	return strings.Join(strings.Fields(htmlTags.ReplaceAllString(body, "")), " ")
}

func TestArtifact_DeploymentsSaysWhereADigestWasAdmitted(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dep-ok")
	e.logDecisions(decisionSeed{d: a, n: 1, approved: true, cluster: "kind-a"})
	r := e.get("alice", artifactHref("team-a", "", a))
	got := text(r.body)
	if !strings.Contains(got, "admitted to kind-a for prod, last asked") {
		t.Errorf("no admitted line in:\n%s", got)
	}
	if !strings.Contains(r.body, "/ui/decisions?digest=") {
		t.Errorf("no link to the digest's decisions")
	}
}

func TestArtifact_DeploymentsCountsTodaysRefusals(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dep-no")
	now := time.Now().UTC()
	// Today's denials sit just after midnight UTC, yesterday's just before.
	today := midnightUTC(now).Add(10 * time.Second)
	if today.After(now) {
		t.Skip("too close to midnight UTC")
	}
	e.logDecisions(
		decisionSeed{d: a, n: 4, base: today},
		decisionSeed{d: a, n: 1, base: midnightUTC(now).Add(-time.Hour)},
	)
	r := e.get("alice", artifactHref("team-a", "", a))
	got := text(r.body)
	if !strings.Contains(got, "refused 4 times today for prod") || !strings.Contains(got, refusal(a, "prod")) {
		t.Errorf("no refusal count in:\n%s", got)
	}
}

func TestArtifact_DeploymentsOmitsAClusterWhoseLatestAnswerIsADenial(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dep-flip")
	e.logDecisions(
		decisionSeed{d: a, n: 1, approved: true, cluster: "kind-a", base: time.Now().Add(-2 * time.Hour)},
		decisionSeed{d: a, n: 1, cluster: "kind-a", base: time.Now().Add(-time.Hour)},
	)
	r := e.get("alice", artifactHref("team-a", "", a))
	if strings.Contains(text(r.body), "admitted to kind-a") {
		t.Errorf("a cluster whose latest answer is a denial is still shown as admitted")
	}
}

func TestArtifact_NoDeploymentsSectionWithoutDecisions(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dep-none")
	r := e.get("alice", artifactHref("team-a", "", a))
	if r.status != http.StatusOK || strings.Contains(r.body, "Deployments") {
		t.Errorf("status %d, or a Deployments section without decisions", r.status)
	}
}

func TestArtifact_DeploymentsHidesACallerFromAReaderOfOnlyOneSide(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "dep-shared")
	b := e.push("team-b", "app", "1.0", "dep-shared")
	if a != b {
		t.Fatalf("setup: %s != %s", a, b)
	}
	e.logDecisions(decisionSeed{d: a, n: 1, approved: true, cluster: "k-b"})
	r := e.get("alice", artifactHref("team-a", "", a))
	if r.status != http.StatusOK {
		t.Fatalf("status %d", r.status)
	}
	if strings.Contains(r.body, "k-b") {
		t.Errorf("alice sees the caller:\n%s", text(r.body))
	}
	if !strings.Contains(text(r.body), "admitted to a cluster for prod") {
		t.Errorf("no generic line in:\n%s", text(r.body))
	}
	if got := text(e.get("admin", artifactHref("team-a", "", a)).body); !strings.Contains(got, "admitted to k-b for prod") {
		t.Errorf("admin does not see the caller:\n%s", got)
	}
}

func TestArtifact_DeploymentsExplainsARefusalOfADigestWithNoLifecycleSubject(t *testing.T) {
	e := newEnv(t)
	e.push("team-a", "app", "1.0", "dep-nosubject")
	// The manifest's config blob is placed in team-a but carries no lifecycle
	// identity: no subject names it.
	var raw string
	if err := e.pool.QueryRow(t.Context(), `SELECT rb.digest FROM repository_blobs rb
		WHERE NOT EXISTS (SELECT 1 FROM subjects s WHERE s.digest = rb.digest) ORDER BY rb.digest LIMIT 1`).Scan(&raw); err != nil {
		t.Fatalf("finding a blob without a subject: %v", err)
	}
	a, err := model.ParseDigest(raw)
	if err != nil {
		t.Fatal(err)
	}
	e.logDecisions(decisionSeed{d: a, n: 2})
	r := e.get("alice", artifactHref("team-a", "", a))
	if r.status != http.StatusOK {
		t.Fatalf("status %d", r.status)
	}
	got := text(r.body)
	if strings.Contains(got, "Lifecycle state of this artifact") {
		t.Fatalf("setup: the page still has identity")
	}
	if !strings.Contains(got, "refused 2 times today for prod") || !strings.Contains(got, refusal(a, "prod")) {
		t.Errorf("no refusal explanation in:\n%s", got)
	}
}

func TestDecisions_AnotherTenantsUnknownEnvironmentIsNotShown(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "unk-shared")
	b := e.push("team-b", "app", "1.0", "unk-shared")
	if a != b {
		t.Fatalf("setup: %s != %s", a, b)
	}
	const secret = "team-b-secret-env"
	e.logDecisions(decisionSeed{d: a, n: 3, env: secret, unknownEnv: true, cluster: "k-b", subject: "ci:b"})
	for name, path := range map[string]string{
		"decisions page": "/ui/decisions",
		"artifact page":  artifactHref("team-a", "", a),
	} {
		r := e.get("alice", path)
		if strings.Contains(r.body, secret) {
			t.Errorf("alice's %s shows team-b's environment:\n%s", name, text(r.body))
		}
		if !strings.Contains(text(r.body), "an unknown environment") {
			t.Errorf("alice's %s has no generic label:\n%s", name, text(r.body))
		}
	}
	if r := e.get("admin", "/ui/decisions"); !strings.Contains(r.body, secret) {
		t.Errorf("admin does not see the real environment on the decisions page")
	}
	if r := e.get("admin", artifactHref("team-a", "", a)); strings.Contains(r.body, secret) {
		t.Errorf("the artifact page is a summary and shows no caller-supplied environment, even to an admin")
	}
}
