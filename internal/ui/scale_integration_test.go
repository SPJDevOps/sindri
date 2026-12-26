//go:build integration

package ui

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/testsupport"
)

// The scale tests render every kind of page against testsupport.SeedLarge: 500
// repositories, 50,000 packages, and lifecycle, evidence, and scan history on
// top. They guard two things that a page with ten rows never shows: that a
// page is quick, and that the number of queries it makes does not grow with
// the data (an N+1 is invisible at ten rows and a stall at five hundred).

// queryCounter is a pgx.QueryTracer that counts the queries started.
type queryCounter struct{ n atomic.Int64 }

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type scalePage struct {
	name string
	user string
	path string
	// maxQueries is the ceiling on queries for one request. It is a constant:
	// a page may query more than once, but never once per row it lists.
	maxQueries int64
	// hdr is extra request headers, and budget overrides the page budget when
	// positive (the live search dropdown has a tighter target).
	hdr    []string
	budget time.Duration
}

func scalePages(info testsupport.SeedInfo) []scalePage {
	pkg := func(repo, name string) string {
		return "/ui/r/" + repo + "/-/package?" + url.Values{"name": {name}}.Encode()
	}
	artifact := func(repo, image, digest string) string {
		q := url.Values{"digest": {digest}}
		if image != "" {
			q.Set("image", image)
		}
		return "/ui/r/" + repo + "/-/artifact?" + q.Encode()
	}
	search := func(q string) string {
		return "/ui/-/search?" + url.Values{"q": {q}}.Encode()
	}
	return []scalePage{
		{"home", "admin", "/ui/", 6, nil, 0},
		{"repositories", "admin", "/ui/repos", 6, nil, 0},
		{"repositories, filtered by text and type", "admin", "/ui/repos?q=oci-00&type=hosted", 6, nil, 0},
		{"repositories, a later page", "admin", "/ui/repos?page=3", 6, nil, 0},
		{"repositories, table view", "admin", "/ui/repos?view=table", 6, nil, 0},
		{"repositories, tiles of the first page", "admin", "/ui/repos?view=tiles", 6, nil, 0},
		{"hosted repository", "admin", "/ui/r/" + info.HostedOCI, 8, nil, 0},
		{"hosted repository, filtered and sorted", "admin", "/ui/r/" + info.HostedOCI + "?q=pkg-00&sort=published", 8, nil, 0},
		{"hosted repository, a later page", "admin", "/ui/r/" + info.HostedOCI + "?page=3", 8, nil, 0},
		{"repository of 50 images of 200 tags", "admin", "/ui/r/" + info.ManyImagesRepo, 8, nil, 0},
		{"repository of 50 images of 200 tags, as alice", "alice", "/ui/r/" + info.ManyImagesRepo, 8, nil, 0},
		{"hosted pypi repository", "admin", "/ui/r/" + info.PyPIRepo, 8, nil, 0},
		{"hosted npm repository", "admin", "/ui/r/" + info.NPMRepo, 9, nil, 0},
		{"proxy repository", "admin", "/ui/r/" + info.ProxyOCI, 7, nil, 0},
		{"virtual repository", "admin", "/ui/r/" + info.VirtualOCI, 4, nil, 0},
		{"oci package", "admin", pkg(info.HostedOCI, info.OCIImage), 6, nil, 0},
		{"oci package of 2,000 tags", "admin", pkg(info.HostedOCI, info.HugeTagImage), 6, nil, 0},
		{"oci package of 2,000 tags, a later page", "admin", pkg(info.HostedOCI, info.HugeTagImage) + "&cursor=v1.1000", 6, nil, 0},
		{"pypi package", "admin", pkg(info.PyPIRepo, info.PyPIPackage), 6, nil, 0},
		{"npm package", "admin", pkg(info.NPMRepo, info.NPMPackage), 8, nil, 0},
		{"oci artifact", "admin", artifact(info.HostedOCI, info.OCIImage, info.OCIDigest), 29, nil, 0},
		{"pypi artifact", "admin", artifact(info.PyPIRepo, info.PyPIPackage, info.PyPIDigest), 22, nil, 0},
		{"npm artifact", "admin", artifact(info.NPMRepo, info.NPMPackage, info.NPMDigest), 22, nil, 0},
		// A caller who is not an administrator goes through the readability
		// filters, which an administrator skips: alice reads every seeded
		// repository but the restricted ones, and seeder may also write.
		{"home, filtered", "alice", "/ui/", 6, nil, 0},
		{"repositories, filtered", "alice", "/ui/repos", 6, nil, 0},
		{"repositories, filtered by text and type, as alice", "alice", "/ui/repos?q=oci-00&type=hosted", 6, nil, 0},
		{"repositories, a later page, as alice", "alice", "/ui/repos?page=2&view=table", 6, nil, 0},
		{"hosted repository, filtered", "alice", "/ui/r/" + info.HostedOCI, 8, nil, 0},
		{"virtual repository, filtered", "alice", "/ui/r/" + info.VirtualOCI, 4, nil, 0},
		{"oci package, filtered", "alice", pkg(info.HostedOCI, info.OCIImage), 6, nil, 0},
		{"oci package of 2,000 tags, as alice", "alice", pkg(info.HostedOCI, info.HugeTagImage), 6, nil, 0},
		{"oci artifact, filtered", "alice", artifact(info.HostedOCI, info.OCIImage, info.OCIDigest), 29, nil, 0},
		{"oci artifact, writer", "seeder", artifact(info.HostedOCI, info.OCIImage, info.OCIDigest), 29, nil, 0},
		{"pypi artifact, writer", "seeder", artifact(info.PyPIRepo, info.PyPIPackage, info.PyPIDigest), 22, nil, 0},
		{"decisions", "admin", "/ui/decisions", 4, nil, 0},
		{"decisions, as a reader", "alice", "/ui/decisions", 6, nil, 0},
		{"system", "admin", "/ui/system", 3, nil, 0},
		{"notifications", "admin", "/ui/system/notifications", 3, nil, 0},
		// Search over the seeded package, tag, and version names. The live
		// dropdown is held to the 150ms response target, after the 200ms
		// typing debounce the header's hx-trigger applies.
		{"search full results", "admin", search("pkg-00"), 3, nil, 0},
		{"search full results, filtered", "alice", search("pkg-00"), 3, nil, 0},
		{"search dropdown", "alice", search("pkg-00"), 3, []string{"HX-Request", "true"}, 150 * time.Millisecond},
		{"search digest dropdown", "alice", search(info.OCIDigest), 3, []string{"HX-Request", "true"}, 150 * time.Millisecond},
	}
}

// seedInfo names the rows of the seeded template, set when the template is
// built. Every name is deterministic, so it holds for every clone.
var seedInfo testsupport.SeedInfo

// seededEnv is newEnvTraced on top of the large seed. The seed takes tens of
// seconds to write, so it is written once per test binary into a template
// database, base rows included, and each test gets a clone of its own.
func seededEnv(t *testing.T) (*env, *queryCounter, testsupport.SeedInfo) {
	t.Helper()
	counter := &queryCounter{}
	start := time.Now()
	database := testsupport.TemplateDB(t, "ui-seeded", counter, func(ctx context.Context, database *db.DB) error {
		_, reg, lc, _ := services(database)
		// npmjs is pointed at each test's own upstream after cloning.
		if err := createBaseRows(ctx, reg, lc, "http://upstream.invalid"); err != nil {
			return err
		}
		info, err := testsupport.Seed(ctx, database.Pool())
		seedInfo = info
		return err
	})
	t.Logf("seeded database ready in %s", time.Since(start).Round(time.Millisecond))
	return envOn(t, database, true), counter, seedInfo
}

func TestScale_PagesRenderWithinTheBudget(t *testing.T) {
	const (
		requests = 20
		budget   = 200 * time.Millisecond
	)
	e, _, info := seededEnv(t)
	for _, pg := range scalePages(info) {
		t.Run(pg.name, func(t *testing.T) {
			if r := e.get(pg.user, pg.path, pg.hdr...); r.status != http.StatusOK { // warm-up, and a check the page exists
				t.Fatalf("GET %s: %d", pg.path, r.status)
			}
			times := make([]time.Duration, 0, requests)
			for range requests {
				start := time.Now()
				if r := e.get(pg.user, pg.path, pg.hdr...); r.status != http.StatusOK {
					t.Fatalf("GET %s: %d", pg.path, r.status)
				}
				times = append(times, time.Since(start))
			}
			slices.Sort(times)
			p95 := times[(requests*95+99)/100-1]
			limit := budget
			if pg.budget > 0 {
				limit = pg.budget
			}
			t.Logf("p95 %s (median %s, max %s)", p95.Round(time.Microsecond), times[requests/2].Round(time.Microsecond), times[requests-1].Round(time.Microsecond))
			if p95 > limit {
				t.Errorf("p95 of %s is %s, over the %s budget", pg.path, p95, limit)
			}
		})
	}
}

func TestScale_QueryCountDoesNotGrowWithRows(t *testing.T) {
	e, counter, info := seededEnv(t)
	for _, pg := range scalePages(info) {
		t.Run(pg.name, func(t *testing.T) {
			if pg.maxQueries == 0 {
				t.Fatalf("no query ceiling set for %s", pg.name)
			}
			before := counter.n.Load()
			if r := e.get(pg.user, pg.path, pg.hdr...); r.status != http.StatusOK {
				t.Fatalf("GET %s: %d", pg.path, r.status)
			}
			got := counter.n.Load() - before
			t.Logf("%d queries (ceiling %d)", got, pg.maxQueries)
			if got > pg.maxQueries {
				t.Errorf("%s made %d queries, ceiling %d: a page's queries must not grow with the rows it lists", pg.path, got, pg.maxQueries)
			}
		})
	}
}

// The non-administrator rows above only measure the filtered paths if the
// filters are really in play: alice must not see a restricted repository,
// and seeder must be offered the Manage commands a writer gets.
func TestScale_NonAdminRowsExerciseTheFilters(t *testing.T) {
	e, _, info := seededEnv(t)
	restricted := "seed/oci-0005" // hosted, and every fifth hosted repository is restricted
	for _, path := range []string{"/ui/", "/ui/repos"} {
		if r := e.get("admin", path); !strings.Contains(r.body, restricted) {
			t.Fatalf("admin's %s does not name %s; the seed's restricted repositories moved", path, restricted)
		}
		if r := e.get("alice", path); strings.Contains(r.body, restricted) {
			t.Errorf("alice's %s names the restricted repository %s", path, restricted)
		}
	}
	page := "/ui/r/" + info.HostedOCI + "/-/artifact?" + url.Values{"digest": {info.OCIDigest}, "image": {info.OCIImage}}.Encode()
	if r := e.get("seeder", page); !strings.Contains(r.body, "/promote") && !strings.Contains(r.body, "/revoke") {
		t.Error("seeder's artifact page offers no promote or revoke command")
	}
	if r := e.get("alice", page); strings.Contains(r.body, "/promote") || strings.Contains(r.body, "/revoke") {
		t.Error("alice, who may not write, is offered a promote or revoke command")
	}
}

// The repository list moved from /ui/ to /ui/repos when /ui/ became the home
// page (SIN-102). Every link the list builds for itself, and the header link
// that names it, must land on the list again rather than on the home page:
// the scale rows above time /ui/repos, so a link back to /ui/ would leave the
// list's pages, filters, and views reachable only by typing the URL.
func TestScale_RepositoryListLinksStayOnTheList(t *testing.T) {
	e, _, _ := seededEnv(t)
	const list = `class="filter-form"` // only the list renders its filter form
	first := e.get("admin", "/ui/repos")
	if !strings.Contains(first.body, list) {
		t.Fatal("/ui/repos does not render the repository list")
	}
	if strings.Contains(first.body, `href="/ui/?`) {
		t.Error("the repository list links to /ui/?…, which is the home page")
	}
	for _, tc := range []struct {
		name, from, pattern string
	}{
		{"the header's Repositories link", "/ui/repos", `href="(/ui/[^"]*)"[^>]*>Repositories<`},
		{"the next page", "/ui/repos", `href="([^"]+)" rel="next"`},
		{"the other view", "/ui/repos", `href="([^"]*view=(?:table|tiles)[^"]*)"`},
		{"the clear-filter link", "/ui/repos?q=no-such-repository", `<a href="([^"]+)">Clear the filter`},
		{"a repository page's breadcrumb", "/ui/r/seed/oci-0001", `href="(/ui/[^"]*)">repositories<`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := regexp.MustCompile(tc.pattern).FindStringSubmatch(e.get("admin", tc.from).body)
			if m == nil {
				t.Fatalf("%s has no link matching %s", tc.from, tc.pattern)
			}
			if r := e.get("admin", m[1]); r.status != http.StatusOK || !strings.Contains(r.body, list) {
				t.Errorf("%s leads to %s, which is not the repository list (status %d)", tc.name, m[1], r.status)
			}
		})
	}
}

// Home lists the caller's writable repositories first, then the rest, and
// each only once: a writable repository is readable too, so listing both
// sets in full names it twice. seeder may write every seeded repository but
// not hub, which every authenticated caller may read.
func TestScale_HomeListsEachRepositoryOnceWritableFirst(t *testing.T) {
	e, _, _ := seededEnv(t)
	body := e.get("seeder", "/ui/").body
	writable, readOnly := `href="/ui/r/seed/oci-0001"`, `href="/ui/r/hub"`
	for _, link := range []string{writable, readOnly} {
		if n := strings.Count(body, link); n != 1 {
			t.Errorf("seeder's home links %s %d times, want once", link, n)
		}
	}
	if w, r := strings.Index(body, writable), strings.Index(body, readOnly); w < 0 || r < 0 || w > r {
		t.Errorf("seeder's home lists the read-only hub (at %d) before the writable seed/oci-0001 (at %d)", r, w)
	}
}

// Seeded scans are written as the worker writes them, so the gate accepts them
// and the pages read the seeded digests as scanned. A per-platform scan with no
// platforms list, or any scan with no vulnerabilities list, would be refused.
func TestScale_SeededScansAreOnesTheGateAccepts(t *testing.T) {
	e, _, _ := seededEnv(t)
	var scans, refused int
	if err := e.pool.QueryRow(t.Context(), `
		SELECT count(*), count(*) FILTER (WHERE
			jsonb_typeof(metadata->'vulnerabilities') IS DISTINCT FROM 'array'
			OR (coalesce(metadata->>'platform', '') <> ''
			    AND coalesce(CASE WHEN jsonb_typeof(metadata->'platforms') = 'array' THEN jsonb_array_length(metadata->'platforms') END, 0) = 0))
		FROM evidence WHERE type = 'scan' AND metadata->>'producer' = 'sindri'`).Scan(&scans, &refused); err != nil {
		t.Fatalf("counting seeded scans: %v", err)
	}
	if scans == 0 || refused != 0 {
		t.Errorf("%d seeded Sindri scans, %d of them ones the gate refuses", scans, refused)
	}
}

// The decisions rows measure a page over a populated log only if the seed
// wrote one.
func TestScale_SeededDecisionsExist(t *testing.T) {
	e, _, info := seededEnv(t)
	var n int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM admission_decisions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != info.Decisions || n < 70000 {
		t.Errorf("admission_decisions holds %d rows, seed reports %d, want at least 70000", n, info.Decisions)
	}
	// The artifact pages measure the Deployments section only over a history.
	var hot, clusters int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*), count(DISTINCT cluster) FROM admission_decisions
		WHERE digest = $1 AND placed_in IS NOT NULL AND cardinality(placed_in) > 0`, info.OCIDigest).Scan(&hot, &clusters); err != nil {
		t.Fatal(err)
	}
	if hot < 20000 || clusters < 3 {
		t.Errorf("the seeded OCI artifact has %d placed decisions from %d clusters, want at least 20000 from 3", hot, clusters)
	}
	if r := e.get("admin", "/ui/r/"+info.HostedOCI+"/-/artifact?"+url.Values{"digest": {info.OCIDigest}, "image": {info.OCIImage}}.Encode()); !strings.Contains(r.body, "cluster-0") {
		t.Error("the seeded OCI artifact page does not list its clusters under Deployments")
	}
	if r := e.get("alice", "/ui/decisions"); !strings.Contains(r.body, "<tr") {
		t.Error("alice's decisions page lists no rows over the seeded log")
	}
}
