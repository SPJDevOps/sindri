//go:build integration

package ui

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// cacheHFPackage caches one file of a proxied Hugging Face repository, and the
// revision document the proxy would have stored for it.
func (e *env) cacheHFPackage(repo, id string, doc map[string]any, file, body string) model.Digest {
	e.t.Helper()
	commit := strings.Repeat("a", 40)
	doc["id"], doc["sha"] = id, commit
	raw, err := json.Marshal(doc)
	if err != nil {
		e.t.Fatal(err)
	}
	digest, err := e.reg.StoreMetadataBlob(e.t.Context(), raw)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.reg.PutCacheEntry(e.t.Context(), repo, registry.CacheKeyHFRevision(model.HFModels, id, "main"), registry.CacheHit, digest.String()); err != nil {
		e.t.Fatal(err)
	}
	info, err := e.cas.PutBytes(e.t.Context(), []byte(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.reg.PlaceCachedFile(e.t.Context(), registry.PlaceCachedFileParams{
		Repo: repo, Package: "models/" + id, Version: commit, Filename: file, Blob: info,
		Metadata: json.RawMessage(`{"oid":"` + strings.Repeat("b", 40) + `","lfs":false}`),
	}); err != nil {
		e.t.Fatal(err)
	}
	return info.Digest
}

func TestUI_HuggingFaceProxyRefusesWhatTheHubAPIRefusesAndListsNothingOfIt(t *testing.T) {
	e := newEnv(t)
	e.addRepos(registry.CreateRepositoryParams{
		Name: "hf", Type: model.RepoTypeProxy, Protocol: model.ProtocolHuggingFace, UpstreamURL: "https://huggingface.co",
		TTLSeconds: 60, Access: model.Access{Read: []string{auth.Authenticated}},
	})
	open := e.cacheHFPackage("hf", "acme/open", map[string]any{"private": false, "gated": false, "disabled": false}, "config.json", "open bytes")
	gated := e.cacheHFPackage("hf", "acme/gemma", map[string]any{"private": false, "gated": true, "disabled": false}, "config.json", "gated bytes")
	private := e.cacheHFPackage("hf", "acme/internal", map[string]any{"private": true, "gated": false, "disabled": false}, "config.json", "private bytes")
	disabled := e.cacheHFPackage("hf", "acme/gone", map[string]any{"private": false, "gated": false, "disabled": true}, "config.json", "disabled bytes")

	pkg := func(id string) string {
		return "/ui/r/hf/-/package?name=" + url.QueryEscape("models/"+id)
	}
	art := func(d model.Digest, id string) string {
		return "/ui/r/hf/-/artifact?digest=" + d.String() + "&image=" + url.QueryEscape("models/"+id)
	}
	refusedIDs := map[string]model.Digest{"acme/gemma": gated, "acme/internal": private, "acme/gone": disabled}

	check := func(t *testing.T, listed map[string]bool, allowed map[string]bool) {
		t.Helper()
		page := e.get("bob", "/ui/r/hf")
		if page.status != http.StatusOK {
			t.Fatalf("repository page = %d", page.status)
		}
		for _, id := range []string{"acme/open", "acme/gemma", "acme/internal", "acme/gone"} {
			if got := strings.Contains(page.body, "models/"+id); got != listed[id] {
				t.Errorf("the repository page lists %s = %v, want %v", id, got, listed[id])
			}
		}
		digests := map[string]model.Digest{"acme/open": open, "acme/gemma": gated, "acme/internal": private, "acme/gone": disabled}
		for id, want := range allowed {
			wantStatus := http.StatusNotFound
			if want {
				wantStatus = http.StatusOK
			}
			if r := e.get("bob", pkg(id)); r.status != wantStatus {
				t.Errorf("package page of %s = %d, want %d", id, r.status, wantStatus)
			}
			if r := e.get("bob", art(digests[id], id)); r.status != wantStatus {
				t.Errorf("artifact page of %s = %d, want %d", id, r.status, wantStatus)
			}
		}
	}

	// allowGated off: the open package is the only one shown.
	check(t, map[string]bool{"acme/open": true}, map[string]bool{"acme/open": true, "acme/gemma": false, "acme/internal": false, "acme/gone": false})
	for id, d := range refusedIDs {
		if r := e.get("bob", art(d, id)); strings.Contains(r.body, "bytes") || strings.Contains(r.body, id) {
			t.Errorf("a refused artifact page names its package: %s", id)
		}
	}

	// allowGated on: gated and private are the operator's to serve; disabled never is.
	if _, err := e.pool.Exec(t.Context(), `UPDATE remotes SET allow_gated = true WHERE repo_id = (SELECT id FROM repositories WHERE name = 'hf')`); err != nil {
		t.Fatal(err)
	}
	check(t, map[string]bool{"acme/open": true, "acme/gemma": true, "acme/internal": true},
		map[string]bool{"acme/open": true, "acme/gemma": true, "acme/internal": true, "acme/gone": false})
}
