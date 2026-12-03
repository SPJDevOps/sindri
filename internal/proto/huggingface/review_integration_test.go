//go:build integration

package huggingface

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

func apiFilePath(repo, pkg, version, file string) string {
	return "/api/v1/repositories/" + repo + "/packages/" + strings.ReplaceAll(pkg, "/", "%2F") +
		"/versions/" + version + "/files/" + strings.ReplaceAll(file, "/", "%2F")
}

func TestProxyHF_AFollowerOfASlowFillStreamsTheFileItselfInsteadOfWaitingForIt(t *testing.T) {
	f := newFixture(t, fixtureOptions{followerWait: 300 * time.Millisecond})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.hub.delayFirst = 3 * time.Second // the leader's answer; later ones are prompt
	path := proxyPath("/acme/widget/resolve/main/model.bin")

	var leader response
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		leader = f.get(path)
	}()
	// Wait until the leader is in the CDN, held there.
	for f.hub.count("cdn GET") == 0 {
		time.Sleep(20 * time.Millisecond)
	}

	start := time.Now()
	follower := f.get(path)
	took := time.Since(start)
	if follower.status != http.StatusOK || follower.err != nil || !bytes.Equal(follower.body, widgetFiles()[1].body) {
		t.Fatalf("follower = %d, %v, %d bytes", follower.status, follower.err, len(follower.body))
	}
	if took > 2*time.Second {
		t.Errorf("the follower took %s: it waited for the leader's whole download", took)
	}
	if n := f.hub.count("cdn GET"); n != 2 {
		t.Errorf("upstream fetches = %d, want 2: the leader's, and the follower's own after the wait", n)
	}
	if follower.header.Get("Content-Length") != "" {
		t.Error("an uncached follower stream carries a Content-Length")
	}
	wg.Wait()
	if leader.status != http.StatusOK || !bytes.Equal(leader.body, widgetFiles()[1].body) {
		t.Errorf("leader = %d, %d bytes", leader.status, len(leader.body))
	}
	// Only the leader cached: one placement, and the next read is the cache's.
	if got := f.cachedFiles(proxyRepo); got != 1 {
		t.Errorf("cached files = %d, want 1", got)
	}
	hit := f.wantStatus(f.get(path), http.StatusOK)
	if hit.header.Get("Content-Length") != "1024" {
		t.Errorf("the next read was not the cache's: Content-Length %q", hit.header.Get("Content-Length"))
	}
}

func TestProxyHF_AFollowerWhoseBytesFailVerificationIsAbortedAndCachesNothing(t *testing.T) {
	f := newFixture(t, fixtureOptions{followerWait: 100 * time.Millisecond})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.hub.delayFirst = 1500 * time.Millisecond
	f.hub.corrupt = "model.bin"
	path := proxyPath("/acme/widget/resolve/main/model.bin")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); f.get(path) }()
	for f.hub.count("cdn GET") == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if r := f.get(path); r.err == nil {
		t.Errorf("a follower's wrong bytes ended cleanly: %d, %d bytes", r.status, len(r.body))
	}
	wg.Wait()
	if n := f.cachedFiles(proxyRepo); n != 0 {
		t.Errorf("cached files = %d, want none", n)
	}
}

func TestProxyHF_TheGenericFileRouteAndTheHubRouteBothRefuseCachedContentOnceAllowGatedIsCleared(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.create(registry.CreateRepositoryParams{
		Name: "hf-gated-ok", Type: model.RepoTypeProxy, UpstreamURL: f.hub.hub.URL, CredentialsRef: "hub-cred",
		TTLSeconds: 3600, NegativeTTL: 300, AllowGated: true,
	})
	gated := f.hub.add(model.HFModels, "acme/gemma", hubFile{path: "config.json", body: []byte(`{"gated":true}`)})
	gated.gated = "manual"
	hubFile := "/huggingface/hf-gated-ok/acme/gemma/resolve/main/config.json"
	generic := apiFilePath("hf-gated-ok", "models/acme/gemma", gated.commit, "config.json")

	if r := f.get(hubFile); r.status != http.StatusOK {
		t.Fatalf("gated file with allowGated on = %d %s, want 200", r.status, r.body)
	}
	if n := f.cachedFiles("hf-gated-ok"); n != 1 {
		t.Fatalf("cached files = %d, want the gated file cached", n)
	}
	f.exec(`UPDATE remotes SET allow_gated = false WHERE repo_id = (SELECT id FROM repositories WHERE name = 'hf-gated-ok')`)

	if r := f.get(hubFile); r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
		t.Errorf("Hub route after clearing allowGated = %d %q, want 404 RepoNotFound", r.status, r.header.Get("X-Error-Code"))
	}
	if r := f.get(generic); r.status != http.StatusNotFound || strings.Contains(string(r.body), "gated") {
		t.Errorf("generic file route after clearing allowGated = %d %s, want 404", r.status, r.body)
	}
	// And with allowGated on, the generic route does not serve a proxy's files either.
	f.exec(`UPDATE remotes SET allow_gated = true WHERE repo_id = (SELECT id FROM repositories WHERE name = 'hf-gated-ok')`)
	if r := f.get(generic); r.status != http.StatusNotFound {
		t.Errorf("generic file route of a Hugging Face proxy = %d, want 404: the adapter is the one door", r.status)
	}
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.data.Pool().Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func TestProxyHF_AnAdminPurgesACachedNestedFileThroughTheAPIAndTheNextReadFetchesItAgain(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	repo := f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	nested := proxyPath("/acme/widget/resolve/main/onnx/model.onnx")
	f.wantStatus(f.get(nested), http.StatusOK)
	if n := f.cachedFiles(proxyRepo); n != 1 {
		t.Fatalf("cached files = %d, want 1", n)
	}
	del := f.do(adminToken, http.MethodDelete, apiFilePath(proxyRepo, "models/acme/widget", repo.commit, "onnx/model.onnx"), nil)
	if del.status != http.StatusNoContent {
		t.Fatalf("purging a nested cached file = %d %s, want 204", del.status, del.body)
	}
	if n := f.cachedFiles(proxyRepo); n != 0 {
		t.Errorf("cached files = %d after the purge, want 0", n)
	}
	f.wantStatus(f.get(nested), http.StatusOK)
	if n := f.hub.count("hub GET /api/resolve-cache/"); n != 2 {
		t.Errorf("upstream file fetches = %d, want 2: the purge made the file a miss again", n)
	}
	if r := f.do(readerToken, http.MethodDelete, apiFilePath(proxyRepo, "models/acme/widget", repo.commit, "onnx/model.onnx"), nil); r.status == http.StatusNoContent {
		t.Error("a caller without write access purged a cached file")
	}
}

func TestHuggingFace_AHostedCommitsFilesCannotBeDeletedThroughTheAPI(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	res := seedHosted(f)
	r := f.do(adminToken, http.MethodDelete, apiFilePath(hostedRepo, "models/acme/widget", res.Commit, "config.json"), nil)
	if r.status != http.StatusBadRequest {
		t.Errorf("DELETE of a hosted commit's file = %d %s, want 400", r.status, r.body)
	}
	f.wantStatus(f.get(hostedPath("/acme/widget/resolve/main/config.json")), http.StatusOK)
}

func TestHuggingFace_AHostedCommitIsPromotedThroughAnEvidenceGateAndPlacedOnlyInItsOwnRepository(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	ctx := t.Context()
	f.create(registry.CreateRepositoryParams{Name: "hf-other", Type: model.RepoTypeHosted})
	res := seedHosted(f)
	// The same tree in another repository is its own placement; a different tree is not.
	if _, err := f.lc.SetStages(ctx, []lifecycle.StageSpec{
		{Name: "dev", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	f.commit("hf-other", "acme/widget", map[string]string{"other.txt": "elsewhere"})
	other := f.commitDigestOf("hf-other", "acme/widget")

	if err := f.reg.CheckPlacement(ctx, hostedRepo, res.Digest); err != nil {
		t.Fatalf("the commit's manifest is not placed in its own repository: %v", err)
	}
	if err := f.reg.CheckPlacement(ctx, "hf-other", res.Digest); !errors.Is(err, registry.ErrNotPlaced) {
		t.Errorf("the same digest in another repository: error = %v, want ErrNotPlaced (I2)", err)
	}
	if err := f.reg.CheckPlacement(ctx, hostedRepo, other); !errors.Is(err, registry.ErrNotPlaced) {
		t.Errorf("another repository's manifest in this one: error = %v, want ErrNotPlaced", err)
	}
	if names, _, err := f.reg.PlacedIn(ctx, res.Digest, []string{hostedRepo, "hf-other"}, 10); err != nil || len(names) != 1 || names[0] != hostedRepo {
		t.Errorf("PlacedIn = %v, %v, want only %s", names, err, hostedRepo)
	}

	change := lifecycle.ChangeParams{Digest: res.Digest, Repository: hostedRepo, Stage: "dev", Actor: "user:t", Reason: "t"}
	_, err := f.lc.Promote(ctx, change)
	var gate *lifecycle.GateError
	if !errors.As(err, &gate) {
		t.Fatalf("promotion with no evidence: error = %v, want the gate's refusal", err)
	}
	sbom := []byte(`{"spdxVersion":"SPDX-2.3"}`)
	if _, err := f.ev.Attach(ctx, attachParams(res.Digest, sbom)); err != nil {
		t.Fatalf("attaching evidence to the commit: %v", err)
	}
	if _, err := f.lc.Promote(ctx, change); err != nil {
		t.Fatalf("promotion with evidence: %v", err)
	}
	wrong := change
	wrong.Repository = "hf-other"
	if _, err := f.lc.Promote(ctx, wrong); !errors.Is(err, lifecycle.ErrNotPlaced) {
		t.Errorf("promoting the commit into a repository that does not hold it: error = %v, want ErrNotPlaced", err)
	}
}

func (f *fixture) commitDigestOf(repo, id string) model.Digest {
	f.t.Helper()
	var d string
	if err := f.data.Pool().QueryRow(f.t.Context(), `SELECT v.manifest_digest FROM versions v JOIN packages p ON p.id = v.package_id
		JOIN repositories r ON r.id = p.repo_id WHERE r.name = $1`, repo).Scan(&d); err != nil {
		f.t.Fatal(err)
	}
	dig, err := model.ParseDigest(d)
	if err != nil {
		f.t.Fatal(err)
	}
	return dig
}

// queryLog records the SQL of every query, so a test can say which ones ran.
type queryLog struct {
	mu  sync.Mutex
	sql []string
}

func (q *queryLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sql = append(q.sql, data.SQL)
	return ctx
}

func (q *queryLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (q *queryLog) reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sql = nil
}

func (q *queryLog) count(name string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, s := range q.sql {
		if strings.Contains(s, "name: "+name+" ") {
			n++
		}
	}
	return n
}

func TestHuggingFace_FileRequestsOfAManyFileCommitListNoRowsAndNeverTheWholeTree(t *testing.T) {
	log := &queryLog{}
	f := newFixture(t, fixtureOptions{tracer: log})
	files := map[string]string{}
	for i := range 300 {
		files["data/part-"+strings.Repeat("0", 3-len(fmtInt(i)))+fmtInt(i)+".txt"] = "row " + fmtInt(i)
	}
	f.commit(hostedRepo, "acme/big", files)
	f.create(registry.CreateRepositoryParams{Name: "hf-virtual-hosted-first", Type: model.RepoTypeVirtual, Members: []string{hostedRepo}})

	log.reset()
	for _, base := range []string{"/huggingface/" + hostedRepo, "/huggingface/hf-virtual-hosted-first"} {
		f.wantStatus(f.get(base+"/acme/big/resolve/main/data/part-007.txt"), http.StatusOK)
		f.wantStatus(f.do(adminToken, http.MethodHead, base+"/acme/big/resolve/main/data/part-250.txt", nil), http.StatusOK)
		f.wantStatus(f.get(base+"/acme/big/resolve/main/data/part-299.txt", "Range", "bytes=0-2"), http.StatusPartialContent)
	}
	if n := log.count("ListHFCommitFiles"); n != 0 {
		t.Errorf("file requests listed a commit's rows %d times, want 0", n)
	}
	if n := log.count("GetHFFile"); n == 0 {
		t.Error("the file requests never read a row, so this test measures nothing")
	}
	// The revision route is the one that lists.
	log.reset()
	f.wantStatus(f.get(hostedPath("/api/models/acme/big/revision/main")), http.StatusOK)
	if n := log.count("ListHFCommitFiles"); n != 1 {
		t.Errorf("the revision route listed rows %d times, want exactly once (the manifest check shares the read)", n)
	}
}

func fmtInt(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestProxyHF_FileRequestsReadNoMetadataBlobOnceTheTreeIsIndexed(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	var hubFiles []hubFile
	for i := range 200 {
		hubFiles = append(hubFiles, hubFile{path: "data/f" + fmtInt(i) + ".txt", body: []byte("body " + fmtInt(i))})
	}
	f.hub.add(model.HFModels, "acme/many", hubFiles...)
	warm := proxyPath("/acme/many/resolve/main/data/f1.txt")
	f.wantStatus(f.get(warm), http.StatusOK)
	f.wantStatus(f.get(proxyPath("/acme/many/resolve/main/data/f2.txt")), http.StatusOK)

	before := f.blobs.total()
	for _, name := range []string{"f1", "f2", "f1", "f2"} {
		r := f.wantStatus(f.get(proxyPath("/acme/many/resolve/main/data/"+name+".txt")), http.StatusOK)
		if r.header.Get("Content-Length") == "" {
			t.Fatalf("%s was not served from the cache", name)
		}
	}
	// Each cached read opens its file's blob and nothing else: the revision
	// document and the 200-entry tree come from the in-memory index.
	if got := f.blobs.total() - before; got != 4 {
		t.Errorf("blob reads for 4 cached file requests = %d, want 4 (the files themselves)", got)
	}
}

func TestProxyHF_EvictionRemovesAStaleCommitsCachedFilesWithItsTreeEntry(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/config.json")), http.StatusOK)
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/onnx/model.onnx")), http.StatusOK)
	if n := f.cachedFiles(proxyRepo); n != 2 {
		t.Fatalf("cached files = %d, want 2", n)
	}
	// Fresh entries are kept.
	if _, err := f.reg.EvictStaleCache(t.Context(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if n := f.cachedFiles(proxyRepo); n != 2 {
		t.Errorf("a fresh cache lost files: %d left", n)
	}
	f.exec(`UPDATE remote_cache SET fetched_at = now() - interval '5 hours'`)
	res, err := f.reg.EvictStaleCache(t.Context(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if res.Hits == 0 {
		t.Errorf("eviction = %+v, want the hit entries removed", res)
	}
	if n := f.cachedFiles(proxyRepo); n != 0 {
		t.Errorf("cached files = %d after eviction of their tree entry, want 0 (nested paths included)", n)
	}
	if n := f.count(`SELECT count(*) FROM remote_cache WHERE cache_key LIKE 'hf:%'`); n != 0 {
		t.Errorf("remote_cache entries left = %d, want 0", n)
	}
	// The next read fetches it all again.
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/onnx/model.onnx")), http.StatusOK)
}

func TestHuggingFace_RefsThroughAVirtualRepositoryListABranchOtherThanMain(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	if _, err := f.reg.CommitHF(t.Context(), registry.CommitHFParams{
		Repo: hostedRepo, Kind: model.HFModels, ID: "acme/widget", Branch: "dev", Actor: "t",
		Put: []registry.HFPut{{Path: "a", Body: strings.NewReader("a"), Size: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"/huggingface/" + hostedRepo, "/huggingface/" + virtualRepo} {
		r := f.wantStatus(f.get(base+"/api/models/acme/widget/refs"), http.StatusOK)
		if !strings.Contains(string(r.body), `"refs/heads/dev"`) {
			t.Errorf("refs through %s = %s, want the dev branch", base, r.body)
		}
	}
	// A repository nobody has is still not found.
	if r := f.get("/huggingface/" + virtualRepo + "/api/models/acme/none/refs"); r.status != http.StatusNotFound {
		t.Errorf("refs of an unknown repository = %d, want 404", r.status)
	}
}

func TestHuggingFace_ARepositoryNamedLikeAnAPIWordIsNotFoundAndNeverReadAsARoute(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	for _, path := range []string{"/api/models/acme/revision", "/api/models/acme/paths-info", "/api/models/acme/tag"} {
		r := f.get(hostedPath(path))
		if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
			t.Errorf("GET %s = %d %q, want 404 RepoNotFound", path, r.status, r.header.Get("X-Error-Code"))
		}
	}
	// With the API words reserved, this is the revision refs of the repository acme.
	r := f.get(hostedPath("/api/models/acme/revision/refs"))
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
		t.Errorf("revision refs of the repository acme = %d %q, want 404 RepoNotFound (no such repository)", r.status, r.header.Get("X-Error-Code"))
	}
}

func TestHuggingFace_APullRequestRefAnswers404EntryNotFound(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	for _, path := range []string{"/api/models/acme/widget/revision/refs%2Fpr%2F1", "/acme/widget/resolve/refs%2Fpr%2F1/config.json"} {
		r := f.get(hostedPath(path))
		if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "EntryNotFound" {
			t.Errorf("GET %s = %d %q, want 404 EntryNotFound", path, r.status, r.header.Get("X-Error-Code"))
		}
	}
}

func attachParams(subject model.Digest, body []byte) evidence.AttachParams {
	return evidence.AttachParams{
		Subject: subject, Type: model.EvidenceSBOM, MediaType: "application/spdx+json",
		Body: bytes.NewReader(body), Size: int64(len(body)), Actor: "user:t",
	}
}

// A digest names bytes whatever repository places them, so /v2 must not serve a
// blob or a manifest out of a repository that is not an OCI one: a PyPI file, or
// a Hugging Face commit's manifest, is placed in its repository but is not an
// image layer or an OCI manifest. A virtual repository skips such members.
func TestOCI_BlobRouteRefusesANonOCIRepository(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	ctx := t.Context()
	body := "a python distribution"
	if _, err := f.reg.CreateRepository(ctx, registry.CreateRepositoryParams{Name: "py-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolPyPI}); err != nil {
		t.Fatal(err)
	}
	file, err := f.reg.Publish(ctx, registry.PublishParams{
		Repo: "py-hosted", Package: "demo", Version: "1.0", Filename: "demo-1.0.tar.gz",
		Body: strings.NewReader(body), Size: int64(len(body)),
	})
	if err != nil {
		t.Fatal(err)
	}
	hf := seedHosted(f)
	for _, tc := range []struct {
		name, repo string
		digest     model.Digest
	}{
		{"PyPIFileDigest", "py-hosted", file.Digest},
		{"HuggingFaceManifestDigest", hostedRepo, hf.Digest},
		{"HuggingFaceFileThroughItsOwnRepository", hostedRepo, f.commitFileDigest("config.json")},
	} {
		for _, kind := range []string{"blobs", "manifests"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					r := f.do(adminToken, method, "/v2/"+tc.repo+"/"+kind+"/"+tc.digest.String(), nil)
					if r.status != http.StatusNotFound {
						t.Errorf("%s %s of a digest in a %s repository = %d %s, want 404", method, kind, tc.repo, r.status, r.body)
					}
					if method == http.MethodGet && !strings.Contains(string(r.body), "NAME_UNKNOWN") {
						t.Errorf("GET %s = %s, want the OCI error NAME_UNKNOWN", kind, r.body)
					}
				}
			})
		}
	}
}

func (f *fixture) commitFileDigest(path string) model.Digest {
	f.t.Helper()
	files, err := f.reg.HFCommitFiles(f.t.Context(), hostedRepo, model.HFModels, "acme/widget", f.headOf("acme/widget"))
	if err != nil {
		f.t.Fatal(err)
	}
	for _, fl := range files {
		if fl.Path == path {
			return fl.Digest
		}
	}
	f.t.Fatalf("no file %s", path)
	return model.Digest{}
}

func (f *fixture) headOf(id string) string {
	f.t.Helper()
	rev, err := f.reg.ResolveHFRevision(f.t.Context(), hostedRepo, model.HFModels, id, "main")
	if err != nil {
		f.t.Fatal(err)
	}
	return rev.Commit
}

// Only a hosted Hugging Face repository places a manifest. A proxy's version, a
// virtual repository's package row, and a repository of another protocol that
// somehow records the same digest are not placements, and no listing names them.
func TestHuggingFace_ManifestPlacementIsForHostedHuggingFaceRepositoriesOnly(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	ctx := t.Context()
	res := seedHosted(f)
	if _, err := f.reg.CreateRepository(ctx, registry.CreateRepositoryParams{Name: "npm-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolNPM}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{proxyRepo, virtualRepo, "npm-hosted"} {
		f.exec(`WITH p AS (INSERT INTO packages (repo_id, normalized_name, display_name)
			SELECT id, 'models/acme/forged', 'models/acme/forged' FROM repositories WHERE name = $1 RETURNING id)
			INSERT INTO versions (package_id, version, manifest_digest) SELECT id, $2, $3 FROM p`,
			name, strings.Repeat("a", 40), res.Digest.String())
	}
	for _, name := range []string{proxyRepo, virtualRepo, "npm-hosted"} {
		t.Run(name, func(t *testing.T) {
			if err := f.reg.CheckPlacement(ctx, name, res.Digest); !errors.Is(err, registry.ErrNotPlaced) {
				t.Errorf("CheckPlacement in %s = %v, want ErrNotPlaced", name, err)
			}
		})
	}
	names, _, err := f.reg.PlacedIn(ctx, res.Digest, []string{proxyRepo, virtualRepo, "npm-hosted"}, 10)
	if err != nil || len(names) != 0 {
		t.Errorf("PlacedIn = %v, %v, want none", names, err)
	}
	if err := f.reg.CheckPlacement(ctx, hostedRepo, res.Digest); err != nil {
		t.Errorf("the owning repository lost its placement: %v", err)
	}
}
