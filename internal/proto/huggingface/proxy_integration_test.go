//go:build integration

package huggingface

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
)

// widgetFiles are what the stub Hub holds for acme/widget: a file in git, a
// large LFS file (served from the CDN host), and a nested file.
func widgetFiles() []hubFile {
	lfs := bytes.Repeat([]byte("0123456789abcdef"), 64) // 1 KiB
	return []hubFile{
		{path: "config.json", body: []byte(`{"model_type":"bert"}`)},
		{path: "model.bin", body: lfs, lfs: true},
		{path: "onnx/model.onnx", body: []byte("onnx bytes")},
	}
}

func proxyPath(rest string) string { return "/huggingface/" + proxyRepo + rest }

func (f *fixture) cachedFiles(repo string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM files fl JOIN versions v ON v.id = fl.version_id
		JOIN packages p ON p.id = v.package_id JOIN repositories r ON r.id = p.repo_id WHERE r.name = $1`, repo)
}

func TestProxyHF_ReadsThroughTheHubAndRendersItsOwnJSON(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	repo := f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	files := widgetFiles()

	info := f.wantStatus(f.get(proxyPath("/api/models/acme/widget/revision/main")), http.StatusOK)
	for _, leak := range []string{"xet", "cardData", "_id"} {
		if strings.Contains(string(info.body), leak) {
			t.Errorf("revision document carries %q from upstream: %s", leak, info.body)
		}
	}
	var doc struct {
		SHA      string
		Siblings []struct{ Rfilename string }
	}
	info.json(t, &doc)
	if doc.SHA != repo.commit || len(doc.Siblings) != 3 {
		t.Errorf("revision = %+v, want sha %s and 3 siblings", doc, repo.commit)
	}

	tree := f.wantStatus(f.get(proxyPath("/api/models/acme/widget/tree/main?recursive=true&expand=false")), http.StatusOK)
	if strings.Contains(string(tree.body), "xet") || strings.Contains(string(tree.body), "deadbeef") {
		t.Errorf("tree carries xetHash from upstream: %s", tree.body)
	}
	if !strings.Contains(string(tree.body), `"lfs":{"oid":"`+sha256Hex(files[1].body)+`"`) {
		t.Errorf("tree lacks the LFS entry: %s", tree.body)
	}

	// HEAD is answered from the tree, with the length, and asks upstream for no file.
	head := f.do(adminToken, http.MethodHead, proxyPath("/acme/widget/resolve/main/model.bin"), nil)
	if head.status != http.StatusOK || head.header.Get("Content-Length") != "1024" || head.header.Get("X-Linked-Size") != "1024" ||
		head.header.Get("X-Linked-Etag") != `"`+sha256Hex(files[1].body)+`"` || head.header.Get("X-Repo-Commit") != repo.commit {
		t.Errorf("HEAD = %d %v", head.status, head.header)
	}
	if n := f.hub.count("cdn "); n != 0 {
		t.Errorf("HEAD fetched the file: %d CDN requests", n)
	}

	// A file in git comes through the Hub's own root-relative 307, which resolves
	// against the upstream and not against the client.
	plain := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/config.json")), http.StatusOK)
	if string(plain.body) != string(files[0].body) {
		t.Errorf("config.json = %q", plain.body)
	}
	if n := f.hub.count("hub GET /api/resolve-cache/"); n != 1 {
		t.Errorf("resolve-cache requests = %d, want the 307 followed once", n)
	}

	// An LFS file comes from the CDN, and a miss streams with no length.
	miss := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
	if !bytes.Equal(miss.body, files[1].body) {
		t.Fatalf("model.bin differs from what the Hub holds")
	}
	if miss.header.Get("Content-Length") != "" {
		t.Errorf("a cache-miss GET carries Content-Length %q, want none (ADR 37)", miss.header.Get("Content-Length"))
	}
	if f.hub.count("cdn GET") != 1 {
		t.Errorf("CDN requests = %d, want 1", f.hub.count("cdn GET"))
	}
	if got := f.cachedFiles(proxyRepo); got != 2 {
		t.Errorf("cached files = %d, want the two fetched", got)
	}

	// The second read is the cache's: no new CDN request, and the length is true.
	hit := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
	if !bytes.Equal(hit.body, files[1].body) || hit.header.Get("Content-Length") != "1024" {
		t.Errorf("cache hit = %d bytes, Content-Length %q", len(hit.body), hit.header.Get("Content-Length"))
	}
	if f.hub.count("cdn GET") != 1 {
		t.Errorf("CDN requests after a hit = %d, want still 1", f.hub.count("cdn GET"))
	}

	// A nested file and a dataset-free missing one.
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/onnx/model.onnx")), http.StatusOK)
	miss404 := f.get(proxyPath("/acme/widget/resolve/main/absent.txt"))
	if miss404.status != http.StatusNotFound || miss404.header.Get("X-Error-Code") != "EntryNotFound" {
		t.Errorf("a file the tree lacks = %d %q", miss404.status, miss404.header.Get("X-Error-Code"))
	}
	f.get(proxyPath("/api/models/acme/widget/refs"))
	refs := f.wantStatus(f.get(proxyPath("/api/models/acme/widget/refs")), http.StatusOK)
	if !strings.Contains(string(refs.body), `"refs/heads/main"`) {
		t.Errorf("a proxy's refs = %s, want main", refs.body)
	}
}

func TestProxyHF_TheCredentialStaysOnTheUpstreamOrigin(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/config.json")), http.StatusOK)
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)

	hub := f.hub.authSeen("hub")
	if len(hub) == 0 {
		t.Fatal("the stub Hub saw no request")
	}
	for _, a := range hub {
		if a != "Bearer "+hubToken {
			t.Errorf("a request to the Hub carried Authorization %q, want the credential on every one, same-origin redirects included", a)
		}
	}
	cdn := f.hub.authSeen("cdn")
	if len(cdn) == 0 {
		t.Fatal("the CDN saw no request")
	}
	for _, a := range cdn {
		if a != "" {
			t.Errorf("the CDN received Authorization %q: a credential left the upstream origin", a)
		}
	}
	// And no client credential of Sindri's own reaches upstream.
	for _, a := range append(hub, cdn...) {
		if strings.Contains(a, adminToken) {
			t.Errorf("the caller's token reached upstream: %q", a)
		}
	}
}

func TestProxyHF_ARedirectOffTheUpstreamIsRefusedWhenTheUpstreamIsNotTheHub(t *testing.T) {
	// The production rule: only the huggingface.co upstream may be sent on to its
	// CDN. This stub is a mirror on a loopback address.
	f := newFixture(t, fixtureOptions{redirects: remote.DefaultHFRedirects})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/config.json")), http.StatusOK)
	r := f.get(proxyPath("/acme/widget/resolve/main/model.bin"))
	if r.status != http.StatusBadGateway {
		t.Errorf("LFS file with a CDN redirect = %d %s, want 502", r.status, r.body)
	}
	if n := f.hub.count("cdn "); n != 0 {
		t.Errorf("the CDN was contacted %d times; the redirect was not allowed", n)
	}
	if got := f.cachedFiles(proxyRepo); got != 1 {
		t.Errorf("cached files = %d, want only the one in git", got)
	}
}

func TestProxyHF_WrongBytesOfTheRightLengthFailTheDownload(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.hub.corrupt = "model.bin"

	r := f.get(proxyPath("/acme/widget/resolve/main/model.bin"))
	if r.err == nil {
		t.Fatalf("a download of wrong bytes of the right length ended cleanly: %d %d bytes", r.status, len(r.body))
	}
	if n := f.cachedFiles(proxyRepo); n != 0 {
		t.Errorf("cached files = %d after a failed verification, want none", n)
	}
	if n := f.count(`SELECT count(*) FROM blobs WHERE digest = $1`, "sha256:"+sha256Hex(corrupted(widgetFiles()[1].body))); n != 0 {
		t.Errorf("the corrupted bytes were committed to the store")
	}

	// Nothing is wedged: once upstream serves the right bytes the file is fetched and cached.
	f.hub.corrupt = ""
	ok := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
	if ok.err != nil || !bytes.Equal(ok.body, widgetFiles()[1].body) {
		t.Errorf("the next request = %v, %d bytes", ok.err, len(ok.body))
	}
	if n := f.cachedFiles(proxyRepo); n != 1 {
		t.Errorf("cached files = %d, want 1", n)
	}
}

func corrupted(b []byte) []byte {
	out := append([]byte(nil), b...)
	out[0] ^= 0xff
	return out
}

func TestProxyHF_AnInterruptedUpstreamCachesNothingAndDoesNotWedgeTheNextRequest(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.hub.cut = "model.bin"

	r := f.get(proxyPath("/acme/widget/resolve/main/model.bin"))
	if r.err == nil {
		t.Fatalf("a cut upstream ended cleanly: %d, %d bytes", r.status, len(r.body))
	}
	if n := f.cachedFiles(proxyRepo); n != 0 {
		t.Errorf("cached files = %d after a cut stream, want none", n)
	}
	f.hub.cut = ""
	ok := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
	if ok.err != nil || !bytes.Equal(ok.body, widgetFiles()[1].body) {
		t.Errorf("the next request = %v, %d bytes", ok.err, len(ok.body))
	}
}

// bigWidgetFiles is widgetFiles with a model large enough to stall partway.
func bigWidgetFiles() []hubFile {
	files := widgetFiles()
	files[1].body = bytes.Repeat([]byte("0123456789abcdef"), 16<<10) // 256 KiB
	return files
}

func TestProxyHF_AFillWhoseUpstreamFaltersReconnectsAndCachesTheVerifiedFile(t *testing.T) {
	cases := []struct {
		name  string
		setup func(h *hubStub)
		// wantRange checks the Range of the reconnect, given the file size.
		wantRange func(rg string, size int) bool
		reason    string
	}{
		{
			name:  "a stalled upstream resumes with a range",
			setup: func(h *hubStub) { h.slowFirst = 64 << 10 },
			wantRange: func(rg string, size int) bool {
				var off int
				_, err := fmt.Sscanf(rg, "bytes=%d-", &off)
				return err == nil && off >= 64<<10 && off < size
			},
			reason: "reason=stall",
		},
		{
			name: "an upstream that ignores the range restarts from zero",
			setup: func(h *hubStub) {
				h.slowFirst = 64 << 10
				h.ignoreRange = true
			},
			wantRange: func(rg string, _ int) bool { return strings.HasPrefix(rg, "bytes=") },
			reason:    "reason=stall",
		},
		{
			name:      "a cut connection resumes at the byte received",
			setup:     func(h *hubStub) { h.cutFirst = "model.bin" },
			wantRange: func(rg string, size int) bool { return rg == fmt.Sprintf("bytes=%d-", size/2) },
			reason:    "reason=error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := &lockedBuffer{}
			f := newFixture(t, fixtureOptions{stallFloor: 64 << 10, stallWindow: 150 * time.Millisecond, logs: logs})
			files := bigWidgetFiles()
			f.hub.add(model.HFModels, "acme/widget", files...)
			f.hub.mu.Lock()
			tc.setup(f.hub)
			f.hub.mu.Unlock()
			want := files[1].body

			r := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
			if r.err != nil || !bytes.Equal(r.body, want) {
				t.Fatalf("the client got %v, %d bytes that are not the file's %d", r.err, len(r.body), len(want))
			}
			f.hub.mu.Lock()
			ranges := append([]string(nil), f.hub.ranges...)
			f.hub.mu.Unlock()
			if len(ranges) != 1 || !tc.wantRange(ranges[0], len(want)) {
				t.Errorf("the CDN saw Range headers %q, want one reconnect from the byte received", ranges)
			}
			if n := f.hub.count("cdn GET"); n != 2 {
				t.Errorf("CDN fetches = %d, want the first and one reconnect", n)
			}
			if !strings.Contains(logs.String(), "huggingface fill reconnecting") || !strings.Contains(logs.String(), tc.reason) {
				t.Errorf("no reconnect line with %s in the log:\n%s", tc.reason, logs.String())
			}
			if n := f.cachedFiles(proxyRepo); n != 1 {
				t.Fatalf("cached files = %d after a resumed fill, want 1", n)
			}
			before := f.hub.count("cdn GET")
			again := f.wantStatus(f.get(proxyPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
			if !bytes.Equal(again.body, want) || f.hub.count("cdn GET") != before {
				t.Errorf("the next request went upstream or got other bytes (%d bytes)", len(again.body))
			}
		})
	}
}

func TestProxyHF_ConcurrentMissesMakeOneUpstreamFetch(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	f.hub.delay = 300 * time.Millisecond

	const readers = 8
	var wg sync.WaitGroup
	results := make([]response, readers)
	for i := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = f.get(proxyPath("/acme/widget/resolve/main/model.bin"))
		}()
	}
	wg.Wait()
	for i, r := range results {
		if r.status != http.StatusOK || r.err != nil || !bytes.Equal(r.body, widgetFiles()[1].body) {
			t.Errorf("reader %d = %d, %v, %d bytes", i, r.status, r.err, len(r.body))
		}
	}
	if n := f.hub.count("cdn GET"); n != 1 {
		t.Errorf("upstream file fetches = %d for %d concurrent misses, want 1", n, readers)
	}
}

func TestProxyHF_RangeOnAMissPassesThroughUncachedAndAHitIsServedFromTheCache(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	path := proxyPath("/acme/widget/resolve/main/model.bin")
	want := widgetFiles()[1].body

	miss := f.get(path, "Range", "bytes=10-19")
	if miss.status != http.StatusPartialContent || !bytes.Equal(miss.body, want[10:20]) || miss.header.Get("Content-Range") != "bytes 10-19/1024" {
		t.Fatalf("Range on a miss = %d %q %q", miss.status, miss.body, miss.header.Get("Content-Range"))
	}
	if n := f.cachedFiles(proxyRepo); n != 0 {
		t.Errorf("a range filled the cache: %d files", n)
	}
	f.hub.mu.Lock()
	ranges := append([]string(nil), f.hub.ranges...)
	f.hub.mu.Unlock()
	if len(ranges) != 1 || ranges[0] != "bytes=10-19" {
		t.Errorf("the CDN saw Range headers %v, want the client's range passed through", ranges)
	}
	if r := f.get(path, "Range", "bytes=1024-"); r.status != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("Range past the end = %d, want 416", r.status)
	}

	f.wantStatus(f.get(path), http.StatusOK)
	before := f.hub.count("cdn GET")
	hit := f.get(path, "Range", "bytes=-8")
	if hit.status != http.StatusPartialContent || !bytes.Equal(hit.body, want[1016:]) {
		t.Errorf("Range on a hit = %d %q", hit.status, hit.body)
	}
	if f.hub.count("cdn GET") != before {
		t.Error("a range of a cached file went upstream")
	}
}

func TestProxyHF_AGatedOrPrivateUpstreamIsRefusedUnlessTheRepositoryAllowsIt(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.create(registry.CreateRepositoryParams{
		Name: "hf-gated-ok", Type: model.RepoTypeProxy, UpstreamURL: f.hub.hub.URL, CredentialsRef: "hub-cred",
		TTLSeconds: 3600, NegativeTTL: 300, AllowGated: true,
	})
	gated := f.hub.add(model.HFModels, "acme/gemma", hubFile{path: "config.json", body: []byte("{}")})
	gated.gated = "manual"
	private := f.hub.add(model.HFModels, "acme/internal", hubFile{path: "config.json", body: []byte("{}")})
	private.private = true
	f.hub.add(model.HFModels, "acme/hidden", hubFile{path: "config.json", body: []byte("{}")}).status = http.StatusUnauthorized

	for _, id := range []string{"acme/gemma", "acme/internal", "acme/hidden"} {
		t.Run(id+" refused", func(t *testing.T) {
			for range 2 {
				r := f.get(proxyPath("/api/models/" + id + "/revision/main"))
				if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
					t.Fatalf("%s = %d %q, want 404 RepoNotFound", id, r.status, r.header.Get("X-Error-Code"))
				}
			}
			if f.get(proxyPath("/acme/"+strings.TrimPrefix(id, "acme/")+"/resolve/main/config.json")).status != http.StatusNotFound {
				t.Error("a file of a refused repository was served")
			}
		})
	}
	// Refusals are not negative-cached: adding the flag or a credential changes the answer.
	if n := f.count(`SELECT count(*) FROM remote_cache WHERE status = 'miss'`); n != 0 {
		t.Errorf("negative cache entries = %d, want none for a refusal", n)
	}
	if n := f.hub.count("hub GET /api/models/acme/hidden/revision/main"); n != 3 {
		t.Errorf("upstream asked %d times about the hidden repository, want every time (3: two lookups and the file request)", n)
	}

	for _, id := range []string{"acme/gemma", "acme/internal"} {
		r := f.get("/huggingface/hf-gated-ok/api/models/" + id + "/revision/main")
		if r.status != http.StatusOK {
			t.Errorf("%s with allowGated = %d %s, want 200", id, r.status, r.body)
		}
	}
}

func TestProxyHF_ARevisionIsRecheckedOnTheTTLButACommitsTreeIsCachedForGood(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	repo := f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	mainPath := proxyPath("/api/models/acme/widget/revision/main")
	commitPath := proxyPath("/api/models/acme/widget/revision/" + repo.commit)
	treePath := proxyPath("/api/models/acme/widget/tree/" + repo.commit)

	f.wantStatus(f.get(mainPath), http.StatusOK)
	f.wantStatus(f.get(commitPath), http.StatusOK)
	f.wantStatus(f.get(treePath), http.StatusOK)
	f.wantStatus(f.get(mainPath), http.StatusOK)
	f.wantStatus(f.get(commitPath), http.StatusOK)
	if n := f.hub.count("hub GET /api/models/acme/widget/revision/"); n != 2 {
		t.Fatalf("upstream revision requests = %d, want 2 (one per revision, the rest fresh)", n)
	}
	f.clock.Advance(2 * time.Hour)
	f.wantStatus(f.get(mainPath), http.StatusOK)
	f.wantStatus(f.get(commitPath), http.StatusOK)
	if got := f.hub.count("hub GET /api/models/acme/widget/revision/main"); got != 2 {
		t.Errorf("a ref past the TTL was asked upstream %d times in all, want 2", got)
	}
	if got := f.hub.count("hub GET /api/models/acme/widget/revision/" + repo.commit); got != 2 {
		t.Errorf("a commit's document was asked upstream %d times in all, want 2: its flags are rechecked on the TTL", got)
	}
	// The tree's request reads the commit's document too, which the test clock
	// leaves stale, so only the tree itself is counted from here.
	f.wantStatus(f.get(treePath), http.StatusOK)
	if got := f.hub.count("hub GET /api/models/acme/widget/tree/"); got != 1 {
		t.Errorf("a commit's tree was asked upstream %d times, want 1: it never changes", got)
	}
}

func TestProxyHF_ACommitBecomingGatedIsRefusedOnceItsDocumentIsRechecked(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	repo := f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
	filePath := proxyPath("/acme/widget/resolve/" + repo.commit + "/config.json")
	f.wantStatus(f.get(filePath), http.StatusOK)

	repo.gated = "manual"
	f.wantStatus(f.get(filePath), http.StatusOK) // still within the TTL: the cached document says public
	f.clock.Advance(2 * time.Hour)
	r := f.get(filePath)
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
		t.Errorf("a commit of a repository that became gated = %d %q, want 404 RepoNotFound even with its tree cached", r.status, r.header.Get("X-Error-Code"))
	}
}

func TestProxyHF_ADisabledRepositoryIsRefusedWhateverAllowGatedSays(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.create(registry.CreateRepositoryParams{
		Name: "hf-gated-ok", Type: model.RepoTypeProxy, UpstreamURL: f.hub.hub.URL, CredentialsRef: "hub-cred",
		TTLSeconds: 3600, NegativeTTL: 300, AllowGated: true,
	})
	f.hub.add(model.HFModels, "acme/gone", hubFile{path: "config.json", body: []byte("{}")}).disabled = true
	r := f.get("/huggingface/hf-gated-ok/api/models/acme/gone/revision/main")
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
		t.Errorf("a disabled repository through an allowGated proxy = %d %q, want 404 RepoNotFound", r.status, r.header.Get("X-Error-Code"))
	}
}

func TestProxyHF_AMissingRepositoryIsRememberedOnlyWithoutACredential(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.create(registry.CreateRepositoryParams{Name: "hf-anon", Type: model.RepoTypeProxy, UpstreamURL: f.hub.hub.URL, TTLSeconds: 3600, NegativeTTL: 300})
	for range 2 {
		r := f.get("/huggingface/hf-anon/api/models/acme/none/revision/main")
		if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
			t.Fatalf("missing repository = %d %q", r.status, r.header.Get("X-Error-Code"))
		}
	}
	if n := f.hub.count("hub GET /api/models/acme/none/revision/main"); n != 1 {
		t.Errorf("upstream asked %d times without a credential, want 1 (the miss is cached)", n)
	}
	for range 2 {
		f.get(proxyPath("/api/models/acme/none/revision/main"))
	}
	if n := f.hub.count("hub GET /api/models/acme/none/revision/main"); n != 3 {
		t.Errorf("upstream asked %d times in all, want 3 (a credentialed miss is not cached)", n)
	}
}

func TestProxyHF_UpstreamDocumentsThatBreakTheRulesAreRefused(t *testing.T) {
	tests := []struct {
		name  string
		setup func(h *hubStub)
		path  string
	}{
		{"RevisionHeaderIsNotTheSha", func(h *hubStub) { h.revisionCommitHeader = strings.Repeat("a", 40) }, "/api/models/acme/widget/revision/main"},
		{"RevisionHeaderIsNotHex", func(h *hubStub) { h.revisionCommitHeader = "main" }, "/api/models/acme/widget/revision/main"},
		{"TreePathTraverses", func(h *hubStub) { h.badTreePath = true }, "/api/models/acme/widget/tree/main"},
		{"FileAnswerHasABadCommitHeader", func(h *hubStub) { h.badCommitHeader = true }, "/acme/widget/resolve/main/model.bin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.hub.add(model.HFModels, "acme/widget", widgetFiles()...)
			tt.setup(f.hub)
			r := f.get(proxyPath(tt.path))
			if r.status != http.StatusBadGateway {
				t.Errorf("%s = %d %s, want 502", tt.path, r.status, r.body)
			}
			if n := f.cachedFiles(proxyRepo); n != 0 {
				t.Errorf("cached files = %d, want none", n)
			}
		})
	}
}

func TestDependencyConfusion_HostedHuggingFaceOrgIsNeverServedFromProxy(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	// The hub offers a hostile acme/y, and a legitimate model of another org.
	f.hub.add(model.HFModels, "acme/y", widgetFiles()...)
	f.hub.add(model.HFModels, "Acme/Z", widgetFiles()...)
	f.hub.add(model.HFDatasets, "acme/data", widgetFiles()...)
	f.hub.add(model.HFModels, "acme", widgetFiles()...)
	f.hub.add(model.HFModels, "public/lib", widgetFiles()...)
	f.commit(hostedRepo, "acme/x", map[string]string{"config.json": configJSON})

	// The hosted model, and the org it claims, in every spelling of the id.
	for _, path := range []string{
		"/api/models/acme/y/revision/main",
		"/api/models/ACME/y/revision/main",
		"/api/models/Acme/Z/revision/main",
		"/api/datasets/acme/data/revision/main",
		"/api/models/acme/revision/main",
		"/api/models/acme/y/tree/main",
		"/acme/y/resolve/main/config.json",
		"/datasets/acme/data/resolve/main/config.json",
	} {
		t.Run(path, func(t *testing.T) {
			before := f.hub.count("hub")
			r := f.get("/huggingface/" + virtualRepo + path)
			if r.status != http.StatusNotFound {
				t.Fatalf("GET %s through the virtual repository = %d %s, want 404", path, r.status, r.body)
			}
			if after := f.hub.count("hub"); after != before {
				t.Fatalf("dependency confusion contacted the proxy: %d requests before, %d after", before, after)
			}
		})
	}

	f.wantStatus(f.get("/huggingface/"+virtualRepo+"/api/models/acme/x/revision/main"), http.StatusOK)
	hosted := f.wantStatus(f.get("/huggingface/"+virtualRepo+"/acme/x/resolve/main/config.json"), http.StatusOK)
	if string(hosted.body) != configJSON {
		t.Errorf("hosted file = %q", hosted.body)
	}
	// An org nobody here claims is the proxy's to answer.
	f.wantStatus(f.get("/huggingface/"+virtualRepo+"/api/models/public/lib/revision/main"), http.StatusOK)
	f.wantStatus(f.get("/huggingface/"+virtualRepo+"/public/lib/resolve/main/config.json"), http.StatusOK)
}

func TestHuggingFace_AFilePlacedOnlyInAnotherRepositoryAnswers404(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.create(registry.CreateRepositoryParams{Name: "hf-other", Type: model.RepoTypeHosted})
	secret := f.commit(hostedRepo, "acme/widget", map[string]string{"secret.bin": "tenant data"})
	// The other repository has the same id at another commit.
	f.commit("hf-other", "acme/widget", map[string]string{"config.json": configJSON})

	// The secret's commit and path, asked of the repository that never placed them.
	r := f.get("/huggingface/hf-other/acme/widget/resolve/" + secret.Commit + "/secret.bin")
	if r.status != http.StatusNotFound || strings.Contains(string(r.body), "tenant data") {
		t.Errorf("another repository's file = %d %q, want 404", r.status, r.body)
	}
	r = f.get("/huggingface/hf-other/acme/widget/resolve/main/secret.bin")
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "EntryNotFound" {
		t.Errorf("a path only the other repository has = %d %q, want 404 EntryNotFound", r.status, r.header.Get("X-Error-Code"))
	}
	// The bytes are physically present, which is the point.
	if n := f.count(`SELECT count(*) FROM blobs WHERE digest = $1`, "sha256:"+sha256Hex([]byte("tenant data"))); n != 1 {
		t.Fatalf("the blob is not in the store, so this test proves nothing")
	}
	f.wantStatus(f.get(hostedPath("/acme/widget/resolve/main/secret.bin")), http.StatusOK)
}

func TestHuggingFace_ThroughAVirtualRepositoryTheFirstMemberWithTheIdSuppliesTheWholeRevision(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.hub.add(model.HFModels, "public/lib", widgetFiles()...)
	hosted := f.commit(hostedRepo, "team/lib", map[string]string{"config.json": configJSON})
	f.create(registry.CreateRepositoryParams{Name: "hf-proxy-first", Type: model.RepoTypeVirtual, Members: []string{proxyRepo, hostedRepo}})

	r := f.wantStatus(f.get("/huggingface/hf-proxy-first/api/models/team/lib/revision/main"), http.StatusOK)
	if !strings.Contains(string(r.body), hosted.Commit) {
		t.Errorf("the hosted member's revision = %s, want commit %s", r.body, hosted.Commit)
	}
	// A revision the answering member lacks is not offered by the next one.
	miss := f.get("/huggingface/" + virtualRepo + "/api/models/team/lib/revision/zzz")
	if miss.status != http.StatusNotFound || miss.header.Get("X-Error-Code") != "RevisionNotFound" {
		t.Errorf("unknown revision = %d %q, want 404 RevisionNotFound", miss.status, miss.header.Get("X-Error-Code"))
	}
}

const (
	shard1 = "model-00001-of-00002.safetensors"
	shard2 = "model-00002-of-00002.safetensors"
	index  = "model.safetensors.index.json"
)

// shardedBodies are a sharded safetensors model: an index in git, two shards of
// distinct bytes, and no model.safetensors.
func shardedBodies() (indexBody, body1, body2 []byte) {
	indexBody = []byte(`{"metadata":{"total_size":8192},"weight_map":{"a":"` + shard1 + `","b":"` + shard2 + `"}}`)
	return indexBody, randomBytes(4096, 21), randomBytes(4096, 22)
}

// readSharded runs the reads vLLM makes of a sharded model, all at once, through
// the virtual repository, and checks every answer.
func readSharded(t *testing.T, f *fixture, id string) {
	t.Helper()
	indexBody, body1, body2 := shardedBodies()
	path := func(file string) string { return "/huggingface/" + virtualRepo + "/" + id + "/resolve/main/" + file }
	type read struct {
		name, method, file string
		want               int
		body               []byte
	}
	reads := []read{
		{"HeadOfTheSingleFileWeights", http.MethodHead, "model.safetensors", http.StatusNotFound, nil},
		{"Index", http.MethodGet, index, http.StatusOK, indexBody},
		{"Shard1", http.MethodGet, shard1, http.StatusOK, body1},
		{"Shard2", http.MethodGet, shard2, http.StatusOK, body2},
	}
	results := make([]response, len(reads))
	var wg sync.WaitGroup
	for i, rd := range reads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = f.do(adminToken, rd.method, path(rd.file), nil)
		}()
	}
	wg.Wait()
	for i, rd := range reads {
		r := results[i]
		if r.status != rd.want || r.err != nil {
			t.Errorf("%s = %d %v, want %d", rd.name, r.status, r.err, rd.want)
			continue
		}
		if rd.want == http.StatusNotFound && r.header.Get("X-Error-Code") != "EntryNotFound" {
			t.Errorf("%s X-Error-Code = %q, want EntryNotFound", rd.name, r.header.Get("X-Error-Code"))
		}
		if rd.body != nil && !bytes.Equal(r.body, rd.body) {
			t.Errorf("%s returned %d bytes that are not the file", rd.name, len(r.body))
		}
	}
	// A range of a shard, as a loader reading a tensor header makes it.
	rg := f.get(path(shard1), "Range", "bytes=8-23")
	if rg.status != http.StatusPartialContent || !bytes.Equal(rg.body, body1[8:24]) || rg.header.Get("Content-Range") != "bytes 8-23/4096" {
		t.Errorf("Range on shard 1 = %d %q %q", rg.status, rg.body, rg.header.Get("Content-Range"))
	}
	if r := f.get(path(shard2), "Range", "bytes=-16"); r.status != http.StatusPartialContent || !bytes.Equal(r.body, body2[4080:]) {
		t.Errorf("suffix Range on shard 2 = %d", r.status)
	}
}

func TestProxyHF_ShardedSafetensorsDownloadConcurrentlyThroughTheVirtualRepository(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	indexBody, body1, body2 := shardedBodies()
	f.hub.add(model.HFModels, "acme/sharded",
		hubFile{path: index, body: indexBody},
		hubFile{path: shard1, body: body1, lfs: true},
		hubFile{path: shard2, body: body2, lfs: true})
	f.hub.delay = 200 * time.Millisecond

	readSharded(t, f, "acme/sharded")

	for _, s := range []struct {
		name string
		body []byte
	}{{shard1, body1}, {shard2, body2}} {
		// One fetch for the whole file; the ranges after it were served from the cache.
		if n := f.hub.count("cdn GET /xet-bridge-us/" + sha256Hex(s.body)); n != 1 {
			t.Errorf("upstream fetches of %s = %d, want 1", s.name, n)
		}
	}
}

func TestHostedHF_ShardedSafetensorsDownloadConcurrentlyThroughTheVirtualRepository(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	indexBody, body1, body2 := shardedBodies()
	f.commit(hostedRepo, "acme/sharded", map[string]string{index: string(indexBody), shard1: string(body1), shard2: string(body2)}, shard1, shard2)

	readSharded(t, f, "acme/sharded")
}
