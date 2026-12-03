//go:build integration

package huggingface

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

const (
	configJSON = `{"model_type":"bert"}`
	weights    = "0123456789abcdefghij"
	onnx       = "onnx bytes"
)

// seedHosted commits a model with a plain file, an LFS file, and a nested file.
func seedHosted(f *fixture) registry.CommitHFResult {
	f.t.Helper()
	return f.commit(hostedRepo, "acme/widget",
		map[string]string{"config.json": configJSON, "model.bin": weights, "onnx/model.onnx": onnx}, "model.bin")
}

func hostedPath(rest string) string { return "/huggingface/" + hostedRepo + rest }

func TestHuggingFace_HostedRepoInfoAndRevisionsAreRenderedFromRows(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	res := seedHosted(f)

	for _, path := range []string{
		"/api/models/acme/widget",
		"/api/models/acme/widget/revision/main",
		"/api/models/acme/widget/revision/" + res.Commit,
		"/api/models/acme/widget/revision/refs%2Fheads%2Fmain",
	} {
		t.Run(path, func(t *testing.T) {
			r := f.wantStatus(f.get(hostedPath(path)), http.StatusOK)
			var doc struct {
				ID       string `json:"id"`
				SHA      string `json:"sha"`
				Siblings []struct {
					Filename string `json:"rfilename"`
				} `json:"siblings"`
			}
			r.json(t, &doc)
			if doc.ID != "acme/widget" || doc.SHA != res.Commit || len(doc.Siblings) != 3 {
				t.Errorf("doc = %+v, want acme/widget at %s with 3 siblings", doc, res.Commit)
			}
			if bytes.Contains(r.body, []byte("xet")) {
				t.Errorf("document mentions xet: %s", r.body)
			}
		})
	}

	r := f.get(hostedPath("/api/models/acme/widget/revision/nope"))
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RevisionNotFound" {
		t.Errorf("unknown revision = %d, X-Error-Code %q, want 404 RevisionNotFound", r.status, r.header.Get("X-Error-Code"))
	}
	r = f.get(hostedPath("/api/models/acme/missing"))
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
		t.Errorf("unknown repo = %d, X-Error-Code %q, want 404 RepoNotFound", r.status, r.header.Get("X-Error-Code"))
	}
	if !strings.Contains(string(r.body), `"error"`) {
		t.Errorf("an API error has no {\"error\"} body: %s", r.body)
	}
}

func TestHuggingFace_TreeListsFilesAndDirectoriesWithLFSPointers(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	type entry struct {
		Type string `json:"type"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		OID  string `json:"oid"`
		LFS  *struct {
			OID  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"lfs"`
	}
	tests := []struct {
		name string
		path string
		want []string
	}{
		{"RootNotRecursive", "/api/models/acme/widget/tree/main?recursive=false&expand=false", []string{"file:config.json", "file:model.bin", "directory:onnx"}},
		{"RootRecursive", "/api/models/acme/widget/tree/main?recursive=true&expand=false", []string{"file:config.json", "file:model.bin", "directory:onnx", "file:onnx/model.onnx"}},
		{"Subdirectory", "/api/models/acme/widget/tree/main/onnx?recursive=false", []string{"file:onnx/model.onnx"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := f.wantStatus(f.get(hostedPath(tt.path)), http.StatusOK)
			var entries []entry
			r.json(t, &entries)
			var got []string
			for _, e := range entries {
				got = append(got, e.Type+":"+e.Path)
				if e.Path == "model.bin" {
					if e.LFS == nil || e.LFS.OID != sha256Hex([]byte(weights)) || e.Size != int64(len(weights)) {
						t.Errorf("model.bin lfs = %+v size %d, want sha256 and size of the content", e.LFS, e.Size)
					}
				}
				if e.Path == "config.json" && (e.LFS != nil || e.OID != model.GitBlobOID([]byte(configJSON))) {
					t.Errorf("config.json = %+v, want the git blob id and no lfs", e)
				}
			}
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("entries = %v, want %v", got, tt.want)
			}
			if strings.Contains(string(r.body), "xet") {
				t.Errorf("tree mentions xet: %s", r.body)
			}
		})
	}
	r := f.get(hostedPath("/api/models/acme/widget/tree/main/nope"))
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "EntryNotFound" {
		t.Errorf("tree of a missing directory = %d %q, want 404 EntryNotFound", r.status, r.header.Get("X-Error-Code"))
	}
}

func TestHuggingFace_PathsInfoAnswersFilesAndDirectoriesAndSkipsTheRest(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	body, _ := json.Marshal(map[string]any{"paths": []string{"config.json", "onnx", "nope.txt", "config.json"}})
	r := f.wantStatus(f.do(adminToken, http.MethodPost, hostedPath("/api/models/acme/widget/paths-info/main"), body), http.StatusOK)
	var entries []struct{ Type, Path string }
	r.json(t, &entries)
	if len(entries) != 2 || entries[0].Path != "config.json" || entries[0].Type != "file" || entries[1].Path != "onnx" || entries[1].Type != "directory" {
		t.Errorf("paths-info = %+v, want config.json and the onnx directory", entries)
	}
	if r := f.do(adminToken, http.MethodPost, hostedPath("/api/models/acme/widget/paths-info/main"), []byte(`{`)); r.status != http.StatusBadRequest {
		t.Errorf("malformed body = %d, want 400", r.status)
	}
}

func TestHuggingFace_RefsListBranchesAndTags(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	res := seedHosted(f)
	if err := f.reg.CreateHFRef(t.Context(), hostedRepo, model.HFModels, "acme/widget", "v1", "tag", res.Commit, "seed", ""); err != nil {
		t.Fatal(err)
	}
	r := f.wantStatus(f.get(hostedPath("/api/models/acme/widget/refs")), http.StatusOK)
	var doc struct {
		Branches []struct{ Name, Ref, TargetCommit string }
		Tags     []struct{ Name, Ref, TargetCommit string }
	}
	r.json(t, &doc)
	if len(doc.Branches) != 1 || doc.Branches[0].Ref != "refs/heads/main" || doc.Branches[0].TargetCommit != res.Commit ||
		len(doc.Tags) != 1 || doc.Tags[0].Ref != "refs/tags/v1" {
		t.Errorf("refs = %+v", doc)
	}
	// The tag resolves in a URL as a revision.
	f.wantStatus(f.get(hostedPath("/acme/widget/resolve/v1/config.json")), http.StatusOK)
	f.wantStatus(f.get(hostedPath("/acme/widget/resolve/refs%2Ftags%2Fv1/config.json")), http.StatusOK)
}

func TestHuggingFace_HostedResolveAnswersHeadersAndNeverRedirects(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	res := seedHosted(f)

	head := f.do(adminToken, http.MethodHead, hostedPath("/acme/widget/resolve/main/config.json"), nil)
	if head.status != http.StatusOK {
		t.Fatalf("HEAD = %d, want 200", head.status)
	}
	wantHeaders := map[string]string{
		"X-Repo-Commit":  res.Commit,
		"Etag":           `"` + model.GitBlobOID([]byte(configJSON)) + `"`,
		"X-Linked-Etag":  `"` + model.GitBlobOID([]byte(configJSON)) + `"`,
		"X-Linked-Size":  "21",
		"Content-Length": "21",
		"Accept-Ranges":  "bytes",
	}
	for k, want := range wantHeaders {
		if got := head.header.Get(k); got != want {
			t.Errorf("HEAD %s = %q, want %q", k, got, want)
		}
	}
	for k := range head.header {
		if strings.HasPrefix(strings.ToLower(k), "x-xet") || k == "Link" || k == "Location" {
			t.Errorf("response has %s, which Sindri never sends", k)
		}
	}

	lfs := f.do(adminToken, http.MethodHead, hostedPath("/acme/widget/resolve/"+res.Commit+"/model.bin"), nil)
	if got, want := lfs.header.Get("X-Linked-Etag"), `"`+sha256Hex([]byte(weights))+`"`; got != want {
		t.Errorf("LFS X-Linked-ETag = %q, want the sha256 %q", got, want)
	}

	get := f.wantStatus(f.get(hostedPath("/acme/widget/resolve/main/model.bin")), http.StatusOK)
	if string(get.body) != weights || get.header.Get("Content-Length") != "20" {
		t.Errorf("GET = %q (Content-Length %q), want the bytes with a length", get.body, get.header.Get("Content-Length"))
	}

	// A missing file is 404 EntryNotFound, with the commit the client caches the absence under.
	miss := f.get(hostedPath("/acme/widget/resolve/main/nope.txt"))
	if miss.status != http.StatusNotFound || miss.header.Get("X-Error-Code") != "EntryNotFound" || miss.header.Get("X-Repo-Commit") != res.Commit {
		t.Errorf("missing file = %d %q commit %q", miss.status, miss.header.Get("X-Error-Code"), miss.header.Get("X-Repo-Commit"))
	}
	if ct := miss.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("a resolve error is %q, want text/plain", ct)
	}
	unknownRev := f.get(hostedPath("/acme/widget/resolve/zzz/config.json"))
	if unknownRev.status != http.StatusNotFound || unknownRev.header.Get("X-Error-Code") != "RevisionNotFound" {
		t.Errorf("unknown revision = %d %q", unknownRev.status, unknownRev.header.Get("X-Error-Code"))
	}
}

func TestHuggingFace_RangeAnswers206And416(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	path := hostedPath("/acme/widget/resolve/main/model.bin")
	tests := []struct {
		name        string
		rangeHeader string
		status      int
		body        string
		contentRng  string
	}{
		{"FromOffset", "bytes=5-", http.StatusPartialContent, weights[5:], "bytes 5-19/20"},
		{"Bounded", "bytes=2-6", http.StatusPartialContent, weights[2:7], "bytes 2-6/20"},
		{"Suffix", "bytes=-4", http.StatusPartialContent, weights[16:], "bytes 16-19/20"},
		{"EndPastTheFileIsClamped", "bytes=18-99", http.StatusPartialContent, weights[18:], "bytes 18-19/20"},
		{"PastTheEnd", "bytes=20-", http.StatusRequestedRangeNotSatisfiable, "", "bytes */20"},
		{"MultiRangeIsAnsweredWhole", "bytes=0-1,5-6", http.StatusOK, weights, ""},
		{"MalformedIsIgnored", "bytes=abc", http.StatusOK, weights, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := f.get(path, "Range", tt.rangeHeader)
			if r.status != tt.status || string(r.body) != tt.body || r.header.Get("Content-Range") != tt.contentRng {
				t.Errorf("Range %q = %d %q Content-Range %q, want %d %q %q",
					tt.rangeHeader, r.status, r.body, r.header.Get("Content-Range"), tt.status, tt.body, tt.contentRng)
			}
		})
	}
}

func TestHuggingFace_WhoamiNamesTheCallerWithNoOrgs(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	r := f.wantStatus(f.get(hostedPath("/api/whoami-v2")), http.StatusOK)
	var doc struct {
		Type string
		Name string
		Orgs []string
	}
	r.json(t, &doc)
	if doc.Type != "user" || doc.Name != "bootstrap" || doc.Orgs == nil || len(doc.Orgs) != 0 {
		t.Errorf("whoami = %+v, want a user with an empty orgs list", doc)
	}
	if !strings.Contains(string(r.body), `"orgs":[]`) {
		t.Errorf("orgs is not an empty list: %s", r.body)
	}
	bad := f.do("wrong", http.MethodGet, hostedPath("/api/whoami-v2"), nil)
	if bad.status != http.StatusUnauthorized || bad.header.Get("X-Error-Message") != "Invalid credentials in Authorization header" {
		t.Errorf("bad token = %d %q, want 401 with the message the client reads", bad.status, bad.header.Get("X-Error-Message"))
	}
}

func TestHuggingFace_UploadRoutesAreRefusedUntilTheyExist(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/repos/create"},
		{http.MethodPost, "/api/models/acme/widget/preupload/main"},
		{http.MethodPost, "/api/models/acme/widget/commit/main"},
		{http.MethodPost, "/acme/widget.git/info/lfs/objects/batch"},
		{http.MethodPost, "/api/models/acme/widget/branch/dev"},
		{http.MethodGet, "/api/models/acme/widget/xet-write-token/main"},
	} {
		r := f.do(adminToken, tc.method, hostedPath(tc.path), []byte("{}"))
		if r.status != http.StatusMethodNotAllowed || !strings.Contains(string(r.body), `"error"`) {
			t.Errorf("%s %s = %d %s, want 405 in the Hub's shape", tc.method, tc.path, r.status, r.body)
		}
	}
	for _, path := range []string{"/lfs/objects/abc", "/cas/v1/xorbs/default/abc", "/api/agent-harnesses", "/api/spaces/acme/x"} {
		if r := f.get(hostedPath(path)); r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "EntryNotFound" {
			t.Errorf("GET %s = %d %q, want 404 EntryNotFound", path, r.status, r.header.Get("X-Error-Code"))
		}
	}
}

// authCase is what one route answers to three callers: none, one who may only
// read, and one who may not read the repository.
type authCase struct {
	method, path string
	body         []byte
	// noCredential, readOnly and unreadable are the expected statuses.
	noCredential, readOnly, unreadable int
}

// TestHuggingFace_EveryRouteHasAnAuthorizationCase fails when a route kind is
// added without a case saying how it answers a caller with no credential, one
// who may only read, and one who may not read the repository. There is no route
// that answers without a credential in this release (ADR 37 decision 7).
func TestHuggingFace_EveryRouteHasAnAuthorizationCase(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	base := "/huggingface/" + hostedRepo
	const (
		unauth, ok, notFound, forbidden = http.StatusUnauthorized, http.StatusOK, http.StatusNotFound, http.StatusForbidden
	)
	writeCase := func(method, path string) authCase {
		return authCase{method: method, path: base + path, body: []byte("{}"), noCredential: unauth, readOnly: forbidden, unreadable: notFound}
	}
	readCase := func(path string) authCase {
		return authCase{method: http.MethodGet, path: base + path, noCredential: unauth, readOnly: ok, unreadable: notFound}
	}
	cases := map[routeKind]authCase{
		routeFile:     readCase("/acme/widget/resolve/main/config.json"),
		routeRepoInfo: readCase("/api/models/acme/widget"),
		routeRevision: readCase("/api/models/acme/widget/revision/main"),
		routeTree:     readCase("/api/models/acme/widget/tree/main"),
		routePathsInfo: {method: http.MethodPost, path: base + "/api/models/acme/widget/paths-info/main", body: []byte(`{"paths":["config.json"]}`),
			noCredential: unauth, readOnly: ok, unreadable: notFound},
		routeRefs:      readCase("/api/models/acme/widget/refs"),
		routeWhoami:    readCase("/api/whoami-v2"),
		routeCreate:    writeCase(http.MethodPost, "/api/repos/create"),
		routePreupload: writeCase(http.MethodPost, "/api/models/acme/widget/preupload/main"),
		routeCommit:    writeCase(http.MethodPost, "/api/models/acme/widget/commit/main"),
		routeLFSBatch:  writeCase(http.MethodPost, "/acme/widget.git/info/lfs/objects/batch"),
		routeRefWrite:  writeCase(http.MethodPost, "/api/models/acme/widget/branch/dev"),
		routeXetToken:  writeCase(http.MethodGet, "/api/models/acme/widget/xet-write-token/main"),
	}
	for kind := range routeKindCount {
		tc, found := cases[kind]
		if !found {
			t.Errorf("route kind %d has no authorization case: add one here", kind)
			continue
		}
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rt, parsed := parseRoute(strings.TrimPrefix(tc.path, "/huggingface/"))
			if !parsed || rt.kind != kind {
				t.Fatalf("path %s parses as %+v (ok=%v), not kind %d", tc.path, rt, parsed, kind)
			}
			for _, caller := range []struct {
				name, token string
				want        int
			}{
				{"no credential", "", tc.noCredential},
				{"read-only", readerToken, tc.readOnly},
				{"unreadable", outsiderToken, tc.unreadable},
			} {
				r := f.do(caller.token, tc.method, tc.path, tc.body)
				if r.status != caller.want {
					t.Errorf("%s: %s %s = %d %s, want %d", caller.name, tc.method, tc.path, r.status, r.body, caller.want)
				}
				if caller.token == "" && r.header.Get("X-Error-Message") != "Invalid credentials in Authorization header" {
					t.Errorf("%s: a 401 carries X-Error-Message %q", caller.name, r.header.Get("X-Error-Message"))
				}
				if caller.want == notFound && r.header.Get("X-Error-Code") != "RepoNotFound" {
					t.Errorf("%s: an unreadable repository answers X-Error-Code %q, want RepoNotFound", caller.name, r.header.Get("X-Error-Code"))
				}
			}
		})
	}
	// An unknown route also meets authentication first.
	if r := f.do("", http.MethodGet, base+"/api/agent-harnesses", nil); r.status != unauth {
		t.Errorf("an unknown route with no credential = %d, want 401", r.status)
	}
}

func TestHuggingFace_AnUnreadableRepositoryLooksLikeAMissingOne(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	seedHosted(f)
	missing := f.do(outsiderToken, http.MethodGet, "/huggingface/no-such-repo/api/models/acme/widget", nil)
	unreadable := f.do(outsiderToken, http.MethodGet, hostedPath("/api/models/acme/widget"), nil)
	if missing.status != unreadable.status || string(missing.body) != string(unreadable.body) ||
		missing.header.Get("X-Error-Code") != unreadable.header.Get("X-Error-Code") {
		t.Errorf("a repository the caller cannot read answers %d %s, a missing one %d %s: they must match",
			unreadable.status, unreadable.body, missing.status, missing.body)
	}
}
