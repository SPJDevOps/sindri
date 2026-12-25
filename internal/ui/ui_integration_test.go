//go:build integration

package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/testsupport"
	"github.com/spj/sindri/web"
)

// who maps an X-Test-User header to a principal. GuardUI's own sign-in is
// tested in package auth and end to end in cmd/sindri; here the question is
// what each caller may see, which is the real auth.Authorize.
var who = map[string]auth.Principal{
	"alice": {Subject: "user:alice", Kind: auth.KindUser, Groups: []string{"team:a"}},
	"bob":   {Subject: "user:bob", Kind: auth.KindUser, Groups: []string{"team:b"}},
	"admin": {Subject: "user:admin", Kind: auth.KindUser, Admin: true},
	// seeder may write every repository testsupport.SeedLarge creates, and
	// read all but the restricted ones, so it sees the filtered list and the
	// Manage commands.
	"seeder": {Subject: "user:seeder", Kind: auth.KindUser, Groups: []string{"team:seed"}},
}

type env struct {
	t    *testing.T
	cas  *cas.Store
	h    *handler
	reg  *registry.Registry
	lc   *lifecycle.Service
	ev   *evidence.Service
	srv  http.Handler
	pool *pgxpool.Pool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvTraced(t, nil)
}

// newEnvTraced is newEnv with tracer seeing every query the pages make.
func newEnvTraced(t *testing.T, tracer pgx.QueryTracer) *env {
	t.Helper()
	return envOn(t, testsupport.MigratedDBTraced(t, tracer), false)
}

// envOn wires the UI over database. Unless seeded is set, it first writes the
// base rows every test starts from; a seeded database is a clone of a
// template that holds them already (see seededEnv).
func envOn(t *testing.T, database *db.DB, seeded bool) *env {
	t.Helper()
	store, reg, lc, ev := services(database)
	h, err := newHandler(Options{Registry: reg, Lifecycle: lc, Evidence: ev, NotifyDB: database, SignOut: true})
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	// Mounted the way server.Options.UI is: under /ui, behind a principal.
	root := chi.NewRouter()
	root.Mount(Prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := who[r.Header.Get("X-Test-User")]; ok {
			r = r.WithContext(auth.WithPrincipal(r.Context(), p))
		}
		h.router.ServeHTTP(w, r)
	}))
	e := &env{t: t, cas: store, h: h, reg: reg, lc: lc, ev: ev, srv: root, pool: database.Pool()}

	// The npm proxy's upstream fails the test on any request: the UI reads what
	// is cached and never reaches out.
	silentUpstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the UI contacted the upstream: %s %s", r.Method, r.URL)
	}))
	t.Cleanup(silentUpstream.Close)

	if seeded {
		// The template was built before this test's upstream existed.
		tag, err := e.pool.Exec(t.Context(),
			`UPDATE remotes SET upstream_url = $1 WHERE repo_id = (SELECT id FROM repositories WHERE name = 'npmjs')`,
			silentUpstream.URL)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("pointing npmjs at this test's upstream: %d rows, %v", tag.RowsAffected(), err)
		}
		return e
	}
	if err := createBaseRows(t.Context(), reg, lc, silentUpstream.URL); err != nil {
		t.Fatalf("%v", err)
	}
	return e
}

// services builds the stores and services the UI reads through.
func services(database *db.DB) (*cas.Store, *registry.Registry, *lifecycle.Service, *evidence.Service) {
	store := cas.New(memstore.New(), cas.WithReserver(db.NewBlobReserver(database, "memory")))
	return store, registry.New(database, store, "memory"), lifecycle.New(database), evidence.New(database, store, "memory")
}

// createBaseRows writes the repositories and stages every test starts from,
// with npmjs proxying upstream.
func createBaseRows(ctx context.Context, reg *registry.Registry, lc *lifecycle.Service, upstream string) error {
	for _, repo := range []registry.CreateRepositoryParams{
		{Name: "team-a", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI, Access: model.Access{Read: []string{"team:a"}}},
		{Name: "team-b", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI, Access: model.Access{Read: []string{"team:b"}}},
		{Name: "py", Type: model.RepoTypeHosted, Protocol: model.ProtocolPyPI, Access: model.Access{Read: []string{"team:a"}}},
		{Name: "npm", Type: model.RepoTypeHosted, Protocol: model.ProtocolNPM, Access: model.Access{Read: []string{"team:a"}}},
		{Name: "npm-other", Type: model.RepoTypeHosted, Protocol: model.ProtocolNPM, Access: model.Access{Read: []string{"team:a"}}},
		{Name: "npmjs", Type: model.RepoTypeProxy, Protocol: model.ProtocolNPM, UpstreamURL: upstream, TTLSeconds: 60,
			Access: model.Access{Read: []string{auth.Authenticated}}},
		{Name: "npm-all", Type: model.RepoTypeVirtual, Protocol: model.ProtocolNPM, Members: []string{"npm", "npmjs"},
			Access: model.Access{Read: []string{"team:a"}}},
		{Name: "hub", Type: model.RepoTypeProxy, Protocol: model.ProtocolOCI, UpstreamURL: "https://registry-1.docker.io", TTLSeconds: 60,
			Access: model.Access{Read: []string{auth.Authenticated}}},
		{Name: "all", Type: model.RepoTypeVirtual, Protocol: model.ProtocolOCI, Members: []string{"team-a", "team-b", "hub"},
			Access: model.Access{Read: []string{"team:a"}}},
	} {
		if _, err := reg.CreateRepository(ctx, repo); err != nil {
			return fmt.Errorf("CreateRepository %s: %w", repo.Name, err)
		}
	}
	if _, err := lc.SetStages(ctx, []lifecycle.StageSpec{{Name: "dev"}, {Name: "prod"}}); err != nil {
		return fmt.Errorf("SetStages: %w", err)
	}
	return nil
}

type resp struct {
	status int
	header http.Header
	body   string
}

func (e *env) get(user, path string, hdr ...string) resp {
	e.t.Helper()
	req := httptest.NewRequestWithContext(e.t.Context(), http.MethodGet, path, nil)
	req.Header.Set("X-Test-User", user)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	// Unescaped, so assertions read like the page does: html/template writes
	// "+" and quotes as entities.
	return resp{rec.Code, rec.Header(), html.UnescapeString(rec.Body.String())}
}

// push places an image manifest with one layer under tag and returns its
// digest.
func (e *env) push(repo, image, tag, seed string) model.Digest {
	e.t.Helper()
	ctx := e.t.Context()
	layer := []byte("layer " + seed)
	up, err := e.reg.CommitBlobUpload(ctx, repo, e.upload(layer), model.Digest{})
	if err != nil {
		e.t.Fatalf("CommitBlobUpload: %v", err)
	}
	man := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig, Digest: digestOf(up.Digest), Size: up.Size,
	}}
	man.SchemaVersion = 2
	body, _ := json.Marshal(man)
	placed, err := e.reg.PutManifest(ctx, repo, image, tag, ocispec.MediaTypeImageManifest, body,
		model.Provenance{SourceType: "oci-push", SourceRef: "https://git.example.com/" + seed})
	if err != nil {
		e.t.Fatalf("PutManifest: %v", err)
	}
	return placed.Digest
}

// upload stages b in the CAS, ready for CommitBlobUpload.
func (e *env) upload(b []byte) *cas.Upload {
	e.t.Helper()
	up, err := e.cas.NewUpload(e.t.Context())
	if err != nil {
		e.t.Fatalf("NewUpload: %v", err)
	}
	if _, err := up.Append(e.t.Context(), bytes.NewReader(b)); err != nil {
		e.t.Fatalf("Append: %v", err)
	}
	return up
}

func digestOf(d model.Digest) godigest.Digest { return godigest.Digest(d.String()) }

func TestUI_RepositoryListShowsOnlyReadable(t *testing.T) {
	e := newEnv(t)
	tests := []struct {
		user        string
		see, notSee []string
	}{
		{"alice", []string{"team-a", "py", "hub", "all"}, []string{"team-b"}},
		{"bob", []string{"team-b", "hub"}, []string{"team-a", "py", "all"}},
		{"admin", []string{"team-a", "team-b", "py", "hub", "all"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.user, func(t *testing.T) {
			r := e.get(tc.user, "/ui/repos")
			if r.status != http.StatusOK {
				t.Fatalf("GET /ui/repos/: %d", r.status)
			}
			for _, name := range tc.see {
				if !strings.Contains(r.body, `href="/ui/r/`+name+`"`) {
					t.Errorf("%s does not see %s", tc.user, name)
				}
			}
			for _, name := range tc.notSee {
				if strings.Contains(r.body, `/ui/r/`+name+`"`) || strings.Contains(r.body, ">"+name+"<") {
					t.Errorf("%s sees %s, which they may not read", tc.user, name)
				}
			}
		})
	}
}

// The list reads every virtual repository's members in one query, so the
// readability filter is the page's own: a tile counts only members the caller
// may read, as the virtual repository's page lists only those.
func TestUI_RepositoryListNamesOnlyReadableVirtualMembers(t *testing.T) {
	e := newEnv(t)
	r := e.get("alice", "/ui/repos")
	if r.status != http.StatusOK {
		t.Fatalf("GET /ui/repos/: %d", r.status)
	}
	// "all" has three members; alice may read two of them.
	if !strings.Contains(r.body, "resolves 2 members") {
		t.Errorf("the virtual tile does not count alice's readable members:\n%s", r.body)
	}
	if strings.Contains(r.body, "resolves 3 members") {
		t.Errorf("the virtual tile counts a member alice may not read:\n%s", r.body)
	}
	if strings.Contains(r.body, "team-b") {
		t.Errorf("the repository list names team-b to alice:\n%s", r.body)
	}
}

func TestUI_UnreadableRepositoryPagesAre404(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-b", "app", "1.0", "b")
	for _, path := range []string{
		"/ui/r/team-b",
		"/ui/r/team-b/-/package?name=app",
		"/ui/r/team-b/-/artifact?digest=" + d.String(),
		"/ui/r/no-such-repo",
	} {
		r := e.get("alice", path)
		if r.status != http.StatusNotFound {
			t.Errorf("alice GET %s: %d, want 404", path, r.status)
		}
		if strings.Contains(r.body, d.String()) {
			t.Errorf("alice GET %s shows the digest", path)
		}
	}
	// The same pages work for someone who may read them.
	if r := e.get("bob", "/ui/r/team-b/-/artifact?digest="+d.String()); r.status != http.StatusOK {
		t.Fatalf("bob GET artifact: %d", r.status)
	}
}

// A repository that does not exist and one the caller may not read must be
// indistinguishable: not only the status but every byte of the body and every
// header. The comparison is on the raw response, because escaping could hide a
// difference that a browser would still show. Nothing in the page may echo the
// requested name either, which is also what makes the bodies equal.
func TestUI_NotFoundIsByteIdenticalForMissingAndUnreadableRepositories(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-b", "app", "1.0", "identical")
	raw := func(path string) (int, http.Header, string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set("X-Test-User", "alice")
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		return rec.Code, rec.Header(), rec.Body.String()
	}
	missingStatus, missingHdr, missingBody := raw("/ui/r/no-such-repo")
	if missingStatus != http.StatusNotFound || !strings.Contains(missingBody, "may not exist, or this account may not be allowed to read it") {
		t.Fatalf("a missing repository: %d\n%s", missingStatus, missingBody)
	}
	for _, path := range []string{
		"/ui/r/team-b",
		"/ui/r/team-b/-/package?name=app",
		"/ui/r/team-b/-/artifact?digest=" + d.String(),
		"/ui/r/no-such-repo/-/package?name=app",
		"/ui/r/team-a/-/no-such-page",
		"/ui/no-such-page",
	} {
		status, hdr, body := raw(path)
		if status != missingStatus {
			t.Errorf("%s: status %d, want %d", path, status, missingStatus)
		}
		if body != missingBody {
			t.Errorf("%s: the body differs from the one for a missing repository (%d and %d bytes)\n--- got\n%s\n--- want\n%s", path, len(body), len(missingBody), body, missingBody)
		}
		for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "Vary", "Content-Security-Policy"} {
			if hdr.Get(h) != missingHdr.Get(h) {
				t.Errorf("%s: header %s is %q, want %q", path, h, hdr.Get(h), missingHdr.Get(h))
			}
		}
	}
}

// Invariant I2 on the UI: the artifact page is scoped to a repository and
// checks placement. A digest pushed only to team-b is not visible through
// team-a, even to someone who may read both, and even though dedup means its
// bytes are physically present.
func TestUI_ArtifactPageRequiresPlacementInTheRepository(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-b", "app", "1.0", "only-in-b")
	r := e.get("admin", "/ui/r/team-a/-/artifact?digest="+d.String())
	if r.status != http.StatusNotFound {
		t.Fatalf("artifact through a repository it is not placed in: %d, want 404\n%s", r.status, r.body)
	}
	if r := e.get("admin", "/ui/r/team-b/-/artifact?digest="+d.String()); r.status != http.StatusOK {
		t.Fatalf("artifact through its own repository: %d", r.status)
	}
}

func TestUI_ArtifactPageHidesOwnersAndStatesInUnreadableRepositories(t *testing.T) {
	e := newEnv(t)
	// One manifest, pushed to both teams and promoted in each.
	d := e.push("team-a", "app", "1.0", "shared")
	if d2 := e.push("team-b", "app", "1.0", "shared"); d2 != d {
		t.Fatalf("the same manifest has two digests: %s %s", d, d2)
	}
	for _, repo := range []string{"team-a", "team-b"} {
		if _, err := e.lc.Promote(t.Context(), lifecycle.ChangeParams{
			Digest: d, Repository: repo, Stage: "dev", Actor: "user:" + repo, Reason: "test",
		}); err != nil {
			t.Fatalf("Promote in %s: %v", repo, err)
		}
	}

	r := e.get("alice", "/ui/r/team-a/-/artifact?digest="+d.String())
	if r.status != http.StatusOK {
		t.Fatalf("alice GET artifact: %d", r.status)
	}
	if strings.Contains(r.body, "team-b") {
		t.Fatal("alice's artifact page names team-b, which she may not read")
	}
	if !strings.Contains(r.body, "repository:team-a") || !strings.Contains(r.body, "approved") {
		t.Fatal("alice's artifact page lacks her own owner and state")
	}
}

func TestUI_ArtifactPageShowsLifecycleEvidenceAndProvenance(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "story")
	if _, err := e.ev.Attach(t.Context(), evidence.AttachParams{
		Subject: d, Type: model.EvidenceSBOM, MediaType: "application/spdx+json",
		Body: strings.NewReader(`{"spdxVersion":"SPDX-2.3"}`), Size: 26, Actor: "user:ci",
	}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, err := e.lc.Promote(t.Context(), lifecycle.ChangeParams{
		Digest: d, Repository: "team-a", Stage: "prod", Actor: "user:alice", Reason: "release",
	}); err != nil {
		t.Fatalf("Promote: %v", err)
	}

	r := e.get("alice", "/ui/r/team-a/-/artifact?image=app&digest="+d.String())
	for _, want := range []string{
		d.String(), "oci-manifest", "repository:team-a",
		"application/spdx+json", "user:ci", // evidence metadata
		"https://git.example.com/story", // provenance
		"approved", "not promoted",      // prod approved, dev not
		"Contents", `"schemaVersion": 2`, // the layers and the manifest
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("artifact page lacks %q", want)
		}
	}
	if strings.Contains(r.body, "SPDX-2.3") {
		t.Error("the artifact page shows an evidence document's contents; it must show metadata only")
	}
}

func TestUI_ProxyRepositoryIsMarkedAsUpstreamContent(t *testing.T) {
	e := newEnv(t)
	r := e.get("alice", "/ui/repos")
	if !regexp.MustCompile(`class="tile upstream" href="/ui/r/hub"`).MatchString(r.body) {
		t.Fatal("the proxy tile is not marked as upstream content")
	}
	if !strings.Contains(r.body, "caches registry-1.docker.io") || strings.Contains(r.body, "https://registry-1.docker.io") {
		t.Fatal("the proxy tile does not name its upstream's host alone")
	}
	page := e.get("alice", "/ui/r/hub")
	if !strings.Contains(page.body, "callout upstream") || !strings.Contains(page.body, "never be promoted") {
		t.Fatal("the proxy page does not say its content is external")
	}
}

func TestUI_VirtualRepositoryListsOnlyReadableMembers(t *testing.T) {
	e := newEnv(t)
	r := e.get("alice", "/ui/r/all")
	if r.status != http.StatusOK {
		t.Fatalf("GET virtual: %d", r.status)
	}
	if !strings.Contains(r.body, `href="/ui/r/team-a"`) || !strings.Contains(r.body, `href="/ui/r/hub"`) {
		t.Fatal("the virtual page lacks members alice may read")
	}
	if strings.Contains(r.body, "team-b") {
		t.Fatal("the virtual page names team-b to alice")
	}
}

func TestUI_PyPIPackagePageGroupsFilesByVersion(t *testing.T) {
	e := newEnv(t)
	for _, v := range []string{"1.0", "2.0"} {
		if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
			Repo: "py", Package: "demo", Version: v, Filename: "demo-" + v + ".tar.gz",
			Body: strings.NewReader("sdist " + v), Size: int64(len("sdist " + v)),
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	r := e.get("alice", "/ui/r/py/-/package?name=demo")
	if r.status != http.StatusOK || !strings.Contains(r.body, "demo-1.0.tar.gz") || !strings.Contains(r.body, "demo-2.0.tar.gz") {
		t.Fatalf("PyPI package page: %d\n%s", r.status, r.body)
	}
}

func TestUI_PyPIPackagePageMarksOnlyAFullyYankedVersion(t *testing.T) {
	e := newEnv(t)
	for _, f := range []struct{ version, filename string }{
		{"1.0", "demo-1.0.tar.gz"}, {"2.0", "demo-2.0.tar.gz"}, {"2.0", "demo-2.0-py3-none-any.whl"},
	} {
		if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
			Repo: "py", Package: "demo", Version: f.version, Filename: f.filename,
			Body: strings.NewReader(f.filename), Size: int64(len(f.filename)),
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	if err := e.reg.YankVersion(t.Context(), "py", "demo", "2.0", "2.0 leaks a token", "user:alice"); err != nil {
		t.Fatalf("YankVersion: %v", err)
	}
	r := e.get("alice", "/ui/r/py/-/package?name=demo")
	if r.status != http.StatusOK {
		t.Fatalf("PyPI package page: %d\n%s", r.status, r.body)
	}
	if n := strings.Count(r.body, `<span class="pill revoke">yanked</span>`); n != 1 {
		t.Fatalf("page has %d yanked pills, want 1 (only 2.0 is yanked):\n%s", n, r.body)
	}
	if !strings.Contains(r.body, "2.0 leaks a token") {
		t.Fatalf("page does not show the yank reason:\n%s", r.body)
	}
}

// publishNPM places name@version in a hosted npm repository the way the adapter
// does, moving tag.
func (e *env) publishNPM(repo, name, version, tag string) model.Digest {
	e.t.Helper()
	if tag == "" {
		tag = "latest"
	}
	body := "tarball of " + name + "@" + version
	file, err := e.reg.Publish(e.t.Context(), registry.PublishParams{
		Repo: repo, Package: name, Version: version,
		Filename:  name[strings.LastIndex(name, "/")+1:] + "-" + version + ".tgz",
		MediaType: "application/octet-stream",
		Body:      strings.NewReader(body), Size: int64(len(body)),
		ExclusiveVersion: true, DistTag: tag, Actor: "user:alice",
		Provenance: model.Provenance{SourceType: model.ProvenanceNPMPublish},
	})
	if err != nil {
		e.t.Fatalf("Publish %s@%s: %v", name, version, err)
	}
	return file.Digest
}

var artifactLink = regexp.MustCompile(`href="(/ui/r/[^"]*/-/artifact\?[^"]*)"`)

func TestUI_NPMPackagePageShowsVersionsFilesDistTagsAndDeprecation(t *testing.T) {
	e := newEnv(t)
	d := e.publishNPM("npm", "@acme/ui", "1.0.0", "")
	e.publishNPM("npm", "@acme/ui", "2.0.0-beta.1", "beta")
	msg := "use 2.x, 1.0.0 leaks a handle"
	if err := e.reg.SetDeprecations(t.Context(), "npm", "@acme/ui", map[string]*string{"1.0.0": &msg}); err != nil {
		t.Fatalf("SetDeprecations: %v", err)
	}

	repo := e.get("alice", "/ui/r/npm")
	link := regexp.MustCompile(`href="(/ui/r/npm/-/package\?[^"]*)"`).FindStringSubmatch(repo.body)
	if repo.status != http.StatusOK || link == nil || !strings.Contains(repo.body, "@acme/ui") {
		t.Fatalf("repository page lists no link to the scoped package: %d\n%s", repo.status, repo.body)
	}
	page := e.get("alice", link[1])
	if page.status != http.StatusOK {
		t.Fatalf("package page via its listed link: %d\n%s", page.status, page.body)
	}
	for _, want := range []string{
		"@acme/ui", `<span class="pill">beta</span>`, "2.0.0-beta.1", `<span class="pill">latest</span>`, "1.0.0",
		"ui-1.0.0.tgz", "ui-2.0.0-beta.1.tgz", "deprecated", msg,
	} {
		if !strings.Contains(page.body, want) {
			t.Errorf("package page lacks %q\n%s", want, page.body)
		}
	}
	if strings.Contains(page.body, "No tags") {
		t.Error("package page falls through to the OCI tag listing")
	}
	if strings.Contains(page.body, "Dist-tags") {
		t.Error("the separate dist-tags section is back; dist-tags are pills on their versions")
	}

	var file string
	for _, m := range artifactLink.FindAllStringSubmatch(page.body, -1) {
		if strings.Contains(m[1], url.QueryEscape(d.String())) {
			file = m[1]
		}
	}
	if file == "" {
		t.Fatalf("package page links no file artifact for %s\n%s", d, page.body)
	}
	art := e.get("alice", file)
	if art.status != http.StatusOK || !strings.Contains(art.body, "npm-tarball") {
		t.Fatalf("artifact page: %d\n%s", art.status, art.body)
	}
	back := regexp.MustCompile(`href="(/ui/r/npm/-/package\?[^"]*)"`).FindStringSubmatch(art.body)
	if back == nil || e.get("alice", back[1]).status != http.StatusOK {
		t.Fatalf("the artifact page's package crumb does not lead back: %v\n%s", back, art.body)
	}
}

func TestUI_NPMProxyPageListsWhatIsCachedWithNoDistTags(t *testing.T) {
	e := newEnv(t)
	body := []byte("cached tarball")
	info, err := e.cas.PutBytes(t.Context(), body)
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	if _, err := e.reg.PlaceCachedFile(t.Context(), registry.PlaceCachedFileParams{
		Repo: "npmjs", Package: "@acme/ui", Version: "1.0.0", Filename: "ui-1.0.0.tgz", Blob: info,
	}); err != nil {
		t.Fatalf("PlaceCachedFile: %v", err)
	}

	repo := e.get("bob", "/ui/r/npmjs")
	link := regexp.MustCompile(`href="(/ui/r/npmjs/-/package\?[^"]*)"`).FindStringSubmatch(repo.body)
	if repo.status != http.StatusOK || link == nil {
		t.Fatalf("proxy repository page: %d\n%s", repo.status, repo.body)
	}
	page := e.get("bob", link[1])
	if page.status != http.StatusOK || !strings.Contains(page.body, "@acme/ui") ||
		!strings.Contains(page.body, "ui-1.0.0.tgz") || !strings.Contains(page.body, `class="pill upstream"`) {
		t.Fatalf("proxy package page: %d\n%s", page.status, page.body)
	}
	if strings.Contains(page.body, "Dist-tags") {
		t.Error("a proxy package page invents dist-tags")
	}
	file := artifactLink.FindStringSubmatch(page.body)
	if file == nil {
		t.Fatalf("no file link\n%s", page.body)
	}
	if art := e.get("bob", file[1]); art.status != http.StatusOK || !strings.Contains(art.body, "Fetched from an upstream") {
		t.Fatalf("proxy artifact page: %d\n%s", art.status, art.body)
	}
}

func TestUI_NPMVirtualAndUnreadableAndEmptiedPackagesAre404(t *testing.T) {
	e := newEnv(t)
	e.publishNPM("npm", "demo", "1.0.0", "")
	e.publishNPM("npm", "gone", "1.0.0", "")
	if err := e.reg.DeleteFile(t.Context(), "npm", "gone", "1.0.0", "gone-1.0.0.tgz", "alice"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}

	tests := []struct {
		name, user, path string
		want             int
	}{
		{"HostedPackageForItsReader", "alice", "/ui/r/npm/-/package?name=demo", http.StatusOK},
		{"HostedPackageForSomeoneWhoCannotReadTheRepository", "bob", "/ui/r/npm/-/package?name=demo", http.StatusNotFound},
		{"VirtualRepositoryPackage", "alice", "/ui/r/npm-all/-/package?name=demo", http.StatusNotFound},
		{"EmptiedPackage", "alice", "/ui/r/npm/-/package?name=gone", http.StatusNotFound},
		{"UnknownPackage", "alice", "/ui/r/npm/-/package?name=nothing", http.StatusNotFound},
		{"UnknownScopedPackage", "alice", "/ui/r/npm/-/package?name=%40acme%2Fnothing", http.StatusNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if r := e.get(tc.user, tc.path); r.status != tc.want {
				t.Fatalf("GET %s as %s = %d, want %d\n%s", tc.path, tc.user, r.status, tc.want, r.body)
			}
		})
	}
	if repo := e.get("alice", "/ui/r/npm"); strings.Contains(repo.body, "gone") || !strings.Contains(repo.body, "demo") {
		t.Fatalf("an emptied npm package is listed, or a live one is not:\n%s", repo.body)
	}
}

// The same bytes are physically present for every repository, so the artifact
// page must check that this repository placed them (I2).
func TestUI_NPMArtifactPageRequiresPlacementInTheRepository(t *testing.T) {
	e := newEnv(t)
	d := e.publishNPM("npm", "@acme/ui", "1.0.0", "")
	e.publishNPM("npm-other", "@acme/other", "1.0.0", "")

	for _, repo := range []string{"npm-other", "npmjs"} {
		r := e.get("alice", "/ui/r/"+repo+"/-/artifact?digest="+d.String()+"&image=%40acme%2Fui")
		if r.status != http.StatusNotFound {
			t.Errorf("artifact page of a digest placed in npm, through %s: %d, want 404", repo, r.status)
		}
	}
	if r := e.get("bob", "/ui/r/npm/-/artifact?digest="+d.String()); r.status != http.StatusNotFound {
		t.Errorf("artifact page in an unreadable repository: %d, want 404", r.status)
	}
}

// A deleted name stays claimed (SIN-49) but has nothing to show.
func TestUI_EmptiedPackageIsNotShown(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"demo", "other"} {
		if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
			Repo: "py", Package: name, Version: "1.0", Filename: name + "-1.0.tar.gz",
			Body: strings.NewReader("sdist " + name), Size: int64(len("sdist " + name)),
		}); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	if err := e.reg.DeleteFile(t.Context(), "py", "demo", "1.0", "demo-1.0.tar.gz", "alice"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}

	repo := e.get("alice", "/ui/r/py")
	if repo.status != http.StatusOK || strings.Contains(repo.body, "demo") || !strings.Contains(repo.body, "other") {
		t.Fatalf("repository page: %d\n%s", repo.status, repo.body)
	}
	if page := e.get("alice", "/ui/r/py/-/package?name=demo"); page.status != http.StatusNotFound {
		t.Fatalf("package page of an emptied name = %d, want 404", page.status)
	}
}

// OCI images have tags and no versions rows; hiding emptied names must not hide
// them.
func TestUI_OCIImageWithoutVersionsIsListed(t *testing.T) {
	e := newEnv(t)
	e.push("team-a", "team/app", "1.0", "x")
	if r := e.get("alice", "/ui/r/team-a"); r.status != http.StatusOK || !strings.Contains(r.body, "team/app") {
		t.Fatalf("repository page: %d\n%s", r.status, r.body)
	}
}

// The repository page pages its rows with plain links, and an htmx request for
// a later page gets only the results.
func TestUI_PackagePagerReturnsOnlyResultsForHTMX(t *testing.T) {
	e := newEnv(t)
	for i := range pageSize + 5 {
		e.push("team-a", "img"+string(rune('a'+i/26))+string(rune('a'+i%26)), "1.0", "x")
	}
	rowOf := regexp.MustCompile(`<tr><td><a class="mono" href="/ui/r/team-a/-/package`)
	first := e.get("alice", "/ui/r/team-a")
	if got := len(rowOf.FindAllString(first.body, -1)); got != pageSize {
		t.Fatalf("first page has %d rows, want %d", got, pageSize)
	}
	next := regexp.MustCompile(`href="([^"]+)" rel="next"`).FindStringSubmatch(first.body)
	if next == nil {
		t.Fatal("a repository with more than one page of images has no next-page link")
	}
	later := e.get("alice", next[1], "HX-Request", "true")
	if later.status != http.StatusOK {
		t.Fatalf("next page: %d", later.status)
	}
	if strings.Contains(later.body, "<html") || strings.Contains(later.body, "site-header") || strings.Contains(later.body, "filter-form") {
		t.Fatal("an htmx request for a later page returned more than the results")
	}
	if got := len(rowOf.FindAllString(later.body, -1)); got != 5 {
		t.Fatalf("second page has %d rows, want the 5 left", got)
	}
	if !strings.Contains(later.header.Get("Vary"), "HX-Request") {
		t.Fatal("pages that differ by HX-Request must say so in Vary")
	}
	if huge := e.get("alice", "/ui/r/team-a?page=99999999999999999"); huge.status != http.StatusOK || !strings.Contains(huge.body, "Page 2 of 2") {
		t.Fatalf("a huge page number should show the last page, got %d", huge.status)
	}
	if past := e.get("alice", "/ui/r/team-a?page=99"); past.status != http.StatusOK || !strings.Contains(past.body, "Page 2 of 2") {
		t.Fatalf("a page past the end should show the last one: %d", past.status)
	}
}

func TestUI_EveryResponseCarriesCSPAndNoStore(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "h")
	for _, path := range []string{
		"/ui/repos", "/ui/r/team-a", "/ui/r/team-a/-/package?name=app",
		"/ui/r/team-a/-/artifact?digest=" + d.String(), "/ui/r/nope", "/ui/elsewhere",
	} {
		r := e.get("alice", path)
		if got := r.header.Get("Content-Security-Policy"); got != contentSecurityPolicy {
			t.Errorf("%s: CSP %q", path, got)
		}
		if got := r.header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", path, got)
		}
		for _, h := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
			if r.header.Get(h) == "" {
				t.Errorf("%s: missing %s", path, h)
			}
		}
	}
}

func TestUI_StaticAssetsAreVersionedAndImmutable(t *testing.T) {
	e := newEnv(t)
	for _, file := range []string{"sindri.css", "htmx.min.js", "fonts/Geist-Variable.woff2"} {
		r := e.get("alice", "/ui/static/"+web.Version+"/"+file)
		if r.status != http.StatusOK || r.body == "" {
			t.Fatalf("%s: %d", file, r.status)
		}
		if !strings.Contains(r.header.Get("Cache-Control"), "immutable") {
			t.Errorf("%s: Cache-Control %q", file, r.header.Get("Cache-Control"))
		}
		if r.header.Get("Content-Security-Policy") == "" {
			t.Errorf("%s: no CSP", file)
		}
	}
	// A page from a replica of another version (a rolling update) is not left
	// unstyled: the current bytes come back, uncached.
	if r := e.get("alice", "/ui/static/0000000000/sindri.css"); r.status != http.StatusOK || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("an asset under another version: %d, Cache-Control %q, want 200 and no-store", r.status, r.header.Get("Cache-Control"))
	}
	if r := e.get("alice", "/ui/static/0000000000/nope.css"); r.status != http.StatusNotFound {
		t.Fatalf("an unknown asset under another version: %d, want 404", r.status)
	}
	if r := e.get("alice", "/ui/static/"+web.Version+"/../web.go"); r.status == http.StatusOK {
		t.Fatal("a path outside the static directory was served")
	}
}

// Every route the UI registers must appear in this table with the access it
// grants. A new page added without a row fails here, which is the point: an
// unauthorized page is a security bug, not an omission (ADR 18).
func TestUI_EveryRouteHasAnAuthorizationCase(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-b", "app", "1.0", "walk")
	cases := map[string]struct {
		path      string
		forbidden bool // alice must get 404
		adminOnly bool // everyone but an administrator, and nobody signed in, gets 404
	}{
		"/":                     {path: "/ui/"},
		"/repos":                {path: "/ui/repos"},
		"/decisions":            {path: "/ui/decisions"},
		"/-/environments":            {path: "/ui/-/environments"},
		"/-/search":             {path: "/ui/-/search?q=app"},
		"/r/*":                  {path: "/ui/r/team-b/-/artifact?digest=" + d.String(), forbidden: true},
		"/static/{version}/*":   {path: "/ui/static/" + web.Version + "/sindri.css"},
		"/system":               {path: "/ui/system", adminOnly: true},
		"/system/notifications": {path: "/ui/system/notifications", adminOnly: true},
	}
	var routes []string
	if err := chi.Walk(e.h.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == http.MethodGet {
			routes = append(routes, route)
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("no routes walked")
	}
	for _, route := range routes {
		c, ok := cases[route]
		if !ok {
			t.Errorf("route %s has no authorization case; add one to this table", route)
			continue
		}
		if c.adminOnly {
			for _, user := range []string{"alice", "bob", ""} {
				if r := e.get(user, c.path); r.status != http.StatusNotFound {
					t.Errorf("%s as %q: %d, want 404", c.path, user, r.status)
				}
			}
			if r := e.get("admin", c.path); r.status != http.StatusOK {
				t.Errorf("%s as admin: %d, want 200", c.path, r.status)
			}
			continue
		}
		r := e.get("alice", c.path)
		if c.forbidden && r.status != http.StatusNotFound {
			t.Errorf("%s as alice: %d, want 404", c.path, r.status)
		}
		if r := e.get("bob", c.path); r.status != http.StatusOK {
			t.Errorf("%s as bob: %d, want 200", c.path, r.status)
		}
	}
}

// HEAD reaches the same handlers as GET; net/http drops the body.
func TestUI_HeadIsServed(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(e.srv)
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, srv.URL+"/ui/repos", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-User", "alice")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("HEAD /ui/: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /ui/: %d", res.StatusCode)
	}
	if b, _ := io.ReadAll(res.Body); len(b) != 0 {
		t.Fatal("HEAD returned a body")
	}
}

// SIN-116: a row written before credentials were refused in upstream.url keeps
// working, but no page renders the secret.
func TestUI_UpstreamURLCredentialsAreNeverRendered(t *testing.T) {
	e := newEnv(t)
	_, err := e.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "legacy", Type: model.RepoTypeProxy, Protocol: model.ProtocolOCI,
		UpstreamURL: "https://registry.example.com", TTLSeconds: 60,
		Access: model.Access{Read: []string{auth.Authenticated}},
	})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if _, err := e.pool.Exec(t.Context(),
		`UPDATE remotes SET upstream_url = 'https://alice:s3cret@registry.example.com' WHERE repo_id = (SELECT id FROM repositories WHERE name = 'legacy')`); err != nil {
		t.Fatalf("seeding userinfo: %v", err)
	}
	for _, path := range []string{"/ui/repos", "/ui/r/legacy"} {
		r := e.get("alice", path)
		if r.status != http.StatusOK {
			t.Fatalf("%s: status %d", path, r.status)
		}
		for _, leak := range []string{"s3cret", "alice:"} {
			if strings.Contains(r.body, leak) {
				t.Errorf("%s renders %q", path, leak)
			}
		}
		if !strings.Contains(r.body, "registry.example.com") {
			t.Errorf("%s no longer names the upstream host", path)
		}
	}
}

// addRepos creates repositories readable by the groups given.
func (e *env) addRepos(repos ...registry.CreateRepositoryParams) {
	e.t.Helper()
	for _, repo := range repos {
		if _, err := e.reg.CreateRepository(e.t.Context(), repo); err != nil {
			e.t.Fatalf("CreateRepository %s: %v", repo.Name, err)
		}
	}
}

// Every number on the list is of what the caller may read: a group's count,
// the total, and "N of M". A restricted repository must not move any of them,
// or the count would confirm that it exists.
func TestUI_RepositoryListCountsExcludeWhatTheCallerMayNotRead(t *testing.T) {
	e := newEnv(t)
	open := model.Access{Read: []string{auth.Authenticated}}
	secret := model.Access{Read: []string{"team:b"}}
	e.addRepos(
		registry.CreateRepositoryParams{Name: "acme/open", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI, Access: open},
		registry.CreateRepositoryParams{Name: "acme/secret", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI, Access: secret},
		registry.CreateRepositoryParams{Name: "acme/secret-two", Type: model.RepoTypeHosted, Protocol: model.ProtocolPyPI, Access: secret},
		registry.CreateRepositoryParams{Name: "vault/only", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI, Access: secret},
	)
	// The default environment has nine repositories; alice may read all but
	// team-b, and bob reads team-b, hub, and the acme ones he is granted.
	tests := []struct {
		name     string
		user     string
		path     string
		contains []string
		absent   []string
	}{
		{"alice's group count", "alice", "/ui/repos?view=table",
			[]string{`<span class="mono">acme</span> <span class="pill">1</span>`, "9 repositories"},
			[]string{"acme/secret", "vault", "13 repositories", ">3<"}},
		{"alice's filtered count", "alice", "/ui/repos?q=acme",
			[]string{"1 of 9 repositories match"}, []string{"acme/secret", "of 13"}},
		{"alice finds nothing by a hidden name", "alice", "/ui/repos?q=secret",
			[]string{"No repository matches this filter"}, []string{"acme/secret", "1 of"}},
		{"alice finds nothing in a hidden namespace", "alice", "/ui/repos?q=vault",
			[]string{"No repository matches this filter"}, []string{"vault/only"}},
		{"alice's type filter", "alice", "/ui/repos?type=hosted&q=acme",
			[]string{"1 of 9 repositories match"}, []string{"acme/secret"}},
		{"admin counts them all", "admin", "/ui/repos?q=acme&view=table",
			[]string{"3 of 13 repositories match", `<span class="mono">acme</span> <span class="pill">3</span>`, "acme/secret-two"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := e.get(tc.user, tc.path)
			if r.status != http.StatusOK {
				t.Fatalf("GET %s: %d", tc.path, r.status)
			}
			for _, want := range tc.contains {
				if !strings.Contains(r.body, want) {
					t.Errorf("GET %s lacks %q", tc.path, want)
				}
			}
			for _, bad := range tc.absent {
				if strings.Contains(r.body, bad) {
					t.Errorf("GET %s contains %q, which names or counts a repository %s may not read", tc.path, bad, tc.user)
				}
			}
		})
	}
}

// The filter's inputs are untrusted: anything unknown is ignored and the page
// still renders.
func TestUI_RepositoryListIgnoresHostileFilterInput(t *testing.T) {
	e := newEnv(t)
	for _, path := range []string{
		"/ui/repos?page=99999999999999999999",
		"/ui/repos?page=-3&type=%00&protocol=maven&view=grid",
		"/ui/repos?q=" + strings.Repeat("%F0%9F%94%A5", 500),
		"/ui/repos?q=%ff%fe&q=second&type=hosted&type=proxy",
	} {
		r := e.get("alice", path)
		if r.status != http.StatusOK {
			t.Errorf("GET %s: %d, want 200", path, r.status)
		}
	}
	// e.get unescapes entities, so the escaping is checked on the raw body.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ui/repos?q=%3Cscript%3Ealert(1)%3C/script%3E", nil)
	req.Header.Set("X-Test-User", "alice")
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "<script>alert") {
		t.Error("the filter text is echoed unescaped")
	}
	r := e.get("alice", "/ui/repos?q="+strings.Repeat("a", 5000))
	if n := strings.Count(r.body, strings.Repeat("a", maxFilterLen+1)); n != 0 {
		t.Errorf("the text filter was echoed past %d characters", maxFilterLen)
	}
}

func TestUI_RepositoryListSwapsOnlyTheResultsForHTMX(t *testing.T) {
	e := newEnv(t)
	part := e.get("alice", "/ui/repos?q=team", "HX-Request", "true")
	if strings.Contains(part.body, "<html") || strings.Contains(part.body, "filter-form") || !strings.Contains(part.body, "team-a") {
		t.Errorf("an htmx request did not get just the results:\n%s", part.body)
	}
	if !strings.Contains(part.header.Get("Vary"), "HX-Request") {
		t.Errorf("Vary = %q, want HX-Request", part.header.Get("Vary"))
	}
	restore := e.get("alice", "/ui/repos?q=team", "HX-Request", "true", "HX-History-Restore-Request", "true")
	if !strings.Contains(restore.body, "<html") || !strings.Contains(restore.body, "filter-form") {
		t.Error("a history restore did not get the whole page")
	}
}

// The table's figures come from one aggregate query: packages and the newest
// version.
func TestUI_RepositoryTableShowsPackagesAndLastPublish(t *testing.T) {
	e := newEnv(t)
	e.push("team-a", "app", "1.0", "one")
	e.push("team-a", "other", "1.0", "two")
	e.publishNPM("npm", "left-pad", "1.0.0", "latest")
	row := func(body, name string) string {
		m := regexp.MustCompile(`(?s)<tr[^>]*>\s*<td><a class="mono" href="/ui/r/` + regexp.QuoteMeta(name) + `">.*?</tr>`).FindString(body)
		if m == "" {
			t.Fatalf("no table row for %s in:\n%s", name, body)
		}
		return m
	}
	body := e.get("admin", "/ui/repos?view=table").body
	if got := row(body, "team-a"); !strings.Contains(got, `<td class="num">2</td>`) {
		t.Errorf("team-a row does not show two packages:\n%s", got)
	}
	if got := row(body, "npm"); !strings.Contains(got, `<td class="num">1</td>`) || !strings.Contains(got, "<time ") {
		t.Errorf("npm row does not show one package and a publish time:\n%s", got)
	}
	if got := row(body, "py"); !strings.Contains(got, `<td class="num">0</td>`) || !strings.Contains(got, "<td>-</td>") {
		t.Errorf("an empty repository's row does not show zero and a dash:\n%s", got)
	}
	if got := row(body, "all"); strings.Contains(got, `<td class="num">0</td>`) || !strings.Contains(got, `<td class="num">-</td>`) {
		t.Errorf("a virtual repository's row shows figures it does not have:\n%s", got)
	}
	if got := row(body, "hub"); !strings.Contains(got, `class="upstream"`) || !strings.Contains(got, "caches registry-1.docker.io") {
		t.Errorf("the proxy row is not marked as upstream content:\n%s", got)
	}
}
