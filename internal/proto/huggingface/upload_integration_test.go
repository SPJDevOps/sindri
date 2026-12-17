//go:build integration

package huggingface

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// ---- a small client: what huggingface_hub does, step by step ----

// raw sends a request to an absolute URL, which is how the client reaches a
// signed one: no Authorization unless token is set.
func (f *fixture) raw(method, target, token string, body []byte, headers ...string) response {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, target, bytes.NewReader(body))
	if err != nil {
		f.t.Fatalf("building request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := f.ts.Client().Do(req)
	if err != nil {
		f.t.Fatalf("%s: %v", method, err)
	}
	defer func() { _ = res.Body.Close() }()
	got, rerr := io.ReadAll(res.Body)
	return response{status: res.StatusCode, body: got, header: res.Header, err: rerr}
}

func (f *fixture) postJSON(token, path string, v any, headers ...string) response {
	f.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		f.t.Fatalf("encoding: %v", err)
	}
	return f.do(token, http.MethodPost, path, b, headers...)
}

// create makes a repository id as create_repo does.
func (f *fixture) createID(token, repo, id string) response {
	f.t.Helper()
	org, name, _ := strings.Cut(id, "/")
	return f.postJSON(token, "/huggingface/"+repo+"/api/repos/create", map[string]string{"name": name, "organization": org})
}

type batchAnswer struct {
	Transfer string `json:"transfer"`
	Objects  []struct {
		OID     string `json:"oid"`
		Size    int64  `json:"size"`
		Actions map[string]struct {
			Href   string            `json:"href"`
			Header map[string]string `json:"header"`
		} `json:"actions"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"objects"`
}

// batch asks for upload actions for the given contents.
func (f *fixture) batch(token, repo, id string, transfers []string, contents ...[]byte) batchAnswer {
	f.t.Helper()
	type obj struct {
		OID  string `json:"oid"`
		Size int    `json:"size"`
	}
	var objs []obj
	for _, c := range contents {
		objs = append(objs, obj{OID: sha256Hex(c), Size: len(c)})
	}
	r := f.postJSON(token, "/huggingface/"+repo+"/"+id+".git/info/lfs/objects/batch", map[string]any{
		"operation": "upload", "transfers": transfers, "objects": objs, "hash_algo": "sha256",
		"ref": map[string]string{"name": "main"},
	}, "Content-Type", "application/vnd.git-lfs+json")
	f.wantStatus(r, http.StatusOK)
	var out batchAnswer
	r.json(f.t, &out)
	return out
}

// upload puts content through the actions a batch answer gave for it, in the
// shape huggingface_hub does: one PUT, or parts and a completion. It returns the
// verify URL's status.
func (f *fixture) upload(token string, content []byte, o batchAnswerObject) response {
	f.t.Helper()
	up := o.Actions["upload"]
	if chunk := up.Header["chunk_size"]; chunk != "" {
		var n int
		if _, err := fmt.Sscan(chunk, &n); err != nil {
			f.t.Fatalf("chunk_size %q: %v", chunk, err)
		}
		var parts []map[string]any
		for i := 1; i <= (len(content)+n-1)/n; i++ {
			lo, hi := (i-1)*n, min(i*n, len(content))
			r := f.raw(http.MethodPut, up.Header[fmt.Sprintf("%05d", i)], "", content[lo:hi])
			f.wantStatus(r, http.StatusOK)
			parts = append(parts, map[string]any{"partNumber": i, "etag": r.header.Get("ETag")})
		}
		b, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": parts})
		f.wantStatus(f.raw(http.MethodPost, up.Href, "", b), http.StatusOK)
	} else {
		f.wantStatus(f.raw(http.MethodPut, up.Href, "", content), http.StatusOK)
	}
	b, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "size": len(content)})
	return f.raw(http.MethodPost, o.Actions["verify"].Href, token, b)
}

type batchAnswerObject = struct {
	OID     string `json:"oid"`
	Size    int64  `json:"size"`
	Actions map[string]struct {
		Href   string            `json:"href"`
		Header map[string]string `json:"header"`
	} `json:"actions"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type commitFile struct {
	path    string
	content string // inline
	lfs     []byte // an LFS object, by its sha256
}

// commitBody builds the ndjson of a commit.
func commitBody(summary, parent string, files []commitFile, deleted ...string) []byte {
	var b bytes.Buffer
	line := func(key string, v any) {
		raw, _ := json.Marshal(map[string]any{"key": key, "value": v})
		b.Write(raw)
		b.WriteByte('\n')
	}
	hd := map[string]string{"summary": summary, "description": ""}
	if parent != "" {
		hd["parentCommit"] = parent
	}
	line("header", hd)
	for _, f := range files {
		if f.lfs != nil {
			line("lfsFile", map[string]any{"path": f.path, "algo": "sha256", "oid": sha256Hex(f.lfs), "size": len(f.lfs)})
			continue
		}
		line("file", map[string]string{"path": f.path, "content": base64.StdEncoding.EncodeToString([]byte(f.content)), "encoding": "base64"})
	}
	for _, d := range deleted {
		if strings.HasSuffix(d, "/") {
			line("deletedFolder", map[string]string{"path": d})
		} else {
			line("deletedFile", map[string]string{"path": d})
		}
	}
	return b.Bytes()
}

func (f *fixture) commitRoute(token, repo, id, rev string, body []byte) response {
	f.t.Helper()
	return f.do(token, http.MethodPost, "/huggingface/"+repo+"/api/models/"+id+"/commit/"+url.PathEscape(rev), body, "Content-Type", "application/x-ndjson")
}

func (f *fixture) wantCommit(r response) string {
	f.t.Helper()
	f.wantStatus(r, http.StatusOK)
	var out struct {
		Success   bool   `json:"success"`
		CommitOID string `json:"commitOid"`
		CommitURL string `json:"commitUrl"`
	}
	r.json(f.t, &out)
	if !out.Success || len(out.CommitOID) != 40 || !strings.HasSuffix(out.CommitURL, "/commit/"+out.CommitOID) {
		f.t.Fatalf("commit answer = %s", r.body)
	}
	return out.CommitOID
}

// uploadObject batches, uploads and verifies one object as token.
func (f *fixture) uploadObject(token, repo, id string, content []byte, transfers ...string) {
	f.t.Helper()
	if transfers == nil {
		transfers = []string{"basic", "multipart"}
	}
	ans := f.batch(token, repo, id, transfers, content)
	if len(ans.Objects) != 1 || ans.Objects[0].Actions == nil {
		f.t.Fatalf("batch gave no upload action: %+v", ans)
	}
	f.wantStatus(f.upload(token, content, ans.Objects[0]), http.StatusOK)
}

func randomBytes(n int, seed byte) []byte {
	b := make([]byte, n)
	x := uint32(seed) + 1
	for i := range b {
		x = x*1664525 + 1013904223
		b[i] = byte(x >> 24)
	}
	return b
}

// ---- the flow ----

func TestHFUpload_CreatePreuploadBatchPutVerifyCommitRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chunk     int64
		transfers []string
		wantParts bool
	}{
		{"SinglePut", 0, []string{"basic", "multipart"}, false},
		{"BasicOnlyEvenWhenLarge", 100, []string{"basic"}, false},
		{"Multipart", 100, []string{"basic", "multipart"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{chunkSize: tc.chunk})
			big := randomBytes(1050, 1) // not a multiple of the chunk, so the last part is short
			base := "/huggingface/" + hostedRepo

			r := f.createID(writerToken, hostedRepo, "acme/widget")
			f.wantStatus(r, http.StatusOK)
			var created struct{ URL, Name, ID string }
			r.json(t, &created)
			if created.URL != f.ts.URL+"/huggingface/"+hostedRepo+"/models/acme/widget" || created.ID != "acme/widget" {
				t.Errorf("create answered %s", r.body)
			}

			pre := f.postJSON(writerToken, base+"/api/models/acme/widget/preupload/main", map[string]any{"files": []map[string]any{
				{"path": "config.json", "size": 20, "sample": ""},
				{"path": "model.bin", "size": lfsThreshold, "sample": ""},
			}})
			f.wantStatus(pre, http.StatusOK)
			var preAns struct {
				Files []struct {
					Path         string `json:"path"`
					UploadMode   string `json:"uploadMode"`
					ShouldIgnore bool   `json:"shouldIgnore"`
					OID          string `json:"oid"`
				} `json:"files"`
			}
			pre.json(t, &preAns)
			if len(preAns.Files) != 2 || preAns.Files[0].UploadMode != "regular" || preAns.Files[1].UploadMode != "lfs" ||
				preAns.Files[0].ShouldIgnore || preAns.Files[0].OID != "" {
				t.Fatalf("preupload = %s", pre.body)
			}

			ans := f.batch(writerToken, hostedRepo, "acme/widget", tc.transfers, big)
			if len(ans.Objects) != 1 {
				t.Fatalf("batch = %+v", ans)
			}
			obj := ans.Objects[0]
			_, multi := obj.Actions["upload"].Header["chunk_size"]
			if multi != tc.wantParts {
				t.Fatalf("multipart = %v, want %v (transfer %q)", multi, tc.wantParts, ans.Transfer)
			}
			if tc.wantParts {
				if ans.Transfer != "multipart" || obj.Actions["upload"].Header["chunk_size"] != "100" || len(obj.Actions["upload"].Header) != 1+11 {
					t.Errorf("multipart actions = %+v transfer %q, want chunk_size 100 and 11 part URLs", obj.Actions["upload"], ans.Transfer)
				}
			}
			if !strings.HasPrefix(obj.Actions["upload"].Href, f.ts.URL+"/huggingface/"+hostedRepo+"/lfs/objects/") {
				t.Errorf("upload href %q is not absolute under the public URL", obj.Actions["upload"].Href)
			}
			f.wantStatus(f.upload(writerToken, big, obj), http.StatusOK)

			// The bytes are staged and place nothing: no reader of the repository can
			// read them yet, and no placement row exists.
			digest, err := model.ParseDigest("sha256:" + sha256Hex(big))
			if err != nil {
				t.Fatalf("ParseDigest: %v", err)
			}
			if err := f.reg.CheckPlacement(t.Context(), hostedRepo, digest); err == nil {
				t.Fatal("a staged blob is placed before its commit")
			}

			sha := f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("first", "", []commitFile{
				{path: "config.json", content: `{"a":1}`},
				{path: "model.bin", lfs: big},
			})))

			got := f.get(base + "/acme/widget/resolve/main/model.bin")
			if got.status != http.StatusOK || !bytes.Equal(got.body, big) {
				t.Fatalf("download = %d, %d bytes, want the %d uploaded", got.status, len(got.body), len(big))
			}
			if got.header.Get("X-Repo-Commit") != sha || got.header.Get("X-Linked-ETag") != `"`+sha256Hex(big)+`"` {
				t.Errorf("headers = %v", got.header)
			}
			cfg := f.get(base + "/acme/widget/resolve/main/config.json")
			if string(cfg.body) != `{"a":1}` || cfg.header.Get("ETag") != `"`+model.GitBlobOID([]byte(`{"a":1}`))+`"` {
				t.Errorf("config = %q %v", cfg.body, cfg.header)
			}
			// The commit consumed the staging and the blob is rooted by its file row.
			if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 0 {
				t.Errorf("%d staged rows remain after the commit", n)
			}
			if n := f.count(`SELECT count(*) FROM hf_staged_parts`); n != 0 {
				t.Errorf("%d staged part rows remain after the completion", n)
			}
			// The head of main is the tree's own id, so the same tree is the same commit.
			var doc struct {
				SHA string `json:"sha"`
			}
			f.wantStatus(f.get(base+"/api/models/acme/widget/revision/main"), http.StatusOK).json(t, &doc)
			if doc.SHA != sha {
				t.Errorf("main = %s, want %s", doc.SHA, sha)
			}
		})
	}
}

func TestHFUpload_ACommitToABranchThatDoesNotExistIsRefusedAfterTheFirstCommit(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("one", "", []commitFile{{path: "a.txt", content: "a"}})))
	r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "refs/heads/dev", commitBody("two", "", []commitFile{{path: "b.txt", content: "b"}}))
	if r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RevisionNotFound" {
		t.Errorf("commit to a missing branch = %d %s, want 404 RevisionNotFound", r.status, r.body)
	}
}

func TestHFUpload_ParentCommitMismatchIs412AndTheBranchDoesNotMove(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	first := f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("one", "", []commitFile{{path: "a.txt", content: "a"}})))
	second := f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("two", first, []commitFile{{path: "b.txt", content: "b"}})))

	stale := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("three", first, []commitFile{{path: "c.txt", content: "c"}}))
	if stale.status != http.StatusPreconditionFailed {
		t.Fatalf("a stale parent = %d %s, want 412", stale.status, stale.body)
	}
	var doc struct {
		SHA string `json:"sha"`
	}
	f.wantStatus(f.get("/huggingface/"+hostedRepo+"/api/models/acme/widget/revision/main"), http.StatusOK).json(t, &doc)
	if doc.SHA != second {
		t.Errorf("main = %s after a refused commit, want %s", doc.SHA, second)
	}
	if n := f.count(`SELECT count(*) FROM hf_ref_events WHERE kind = 'branch' AND ref = 'main'`); n != 2 {
		t.Errorf("%d ref events, want 2: a refused commit records none", n)
	}
}

func TestHFUpload_AnIdenticalTreeReusesTheCommitAndOnlyMovesTheBranch(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	a := f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("one", "", []commitFile{{path: "a.txt", content: "a"}})))
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("two", "", []commitFile{{path: "b.txt", content: "b"}})))
	versions := f.count(`SELECT count(*) FROM versions`)
	// Deleting b gives the first tree again.
	back := f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("three", "", nil, "b.txt")))
	if back != a {
		t.Errorf("the first tree came back as %s, want the first commit %s", back, a)
	}
	if n := f.count(`SELECT count(*) FROM versions`); n != versions {
		t.Errorf("%d versions, want %d: an identical tree writes no row", n, versions)
	}
	if n := f.count(`SELECT count(*) FROM hf_ref_events WHERE ref = 'main'`); n != 3 {
		t.Errorf("%d ref events, want 3: a reused tree still records the move", n)
	}
}

func TestHFUpload_CreateIsIdempotentNeedsANamespaceAndClaimsTheOrganisation(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	base := "/huggingface/" + hostedRepo + "/api/repos/create"

	f.wantStatus(f.createID(writerToken, hostedRepo, "acme/widget"), http.StatusOK)
	f.wantStatus(f.createID(writerToken, hostedRepo, "acme/widget"), http.StatusOK)
	if n := f.count(`SELECT count(*) FROM packages WHERE normalized_name = 'models/acme/widget'`); n != 1 {
		t.Errorf("%d packages, want 1 after creating twice", n)
	}
	if r := f.postJSON(writerToken, base, map[string]string{"name": "widget"}); r.status != http.StatusBadRequest {
		t.Errorf("a name with no namespace = %d %s, want 400", r.status, r.body)
	}
	if r := f.postJSON(writerToken, base, map[string]string{"name": "x", "organization": "a..b"}); r.status != http.StatusBadRequest {
		t.Errorf("an invalid id = %d %s, want 400", r.status, r.body)
	}
	if r := f.postJSON(writerToken, base, map[string]string{"name": "x", "organization": "acme", "type": "space"}); r.status != http.StatusBadRequest {
		t.Errorf("a space = %d %s, want 400", r.status, r.body)
	}
	if r := f.postJSON(writerToken, base, map[string]string{"name": "data", "organization": "acme", "type": "dataset"}); r.status != http.StatusOK ||
		!strings.Contains(string(r.body), "/huggingface/"+hostedRepo+"/datasets/acme/data") {
		t.Errorf("a dataset = %d %s, want 200 with the datasets/ URL", r.status, r.body)
	}
	// The name is held before any commit: the organisation is claimed, so a
	// virtual repository answers 404 for a proxy model of it.
	f.hub.add(model.HFModels, "acme/other", hubFile{path: "config.json", body: []byte("{}")})
	f.create(registry.CreateRepositoryParams{Name: "hf-guarded", Type: model.RepoTypeVirtual, Members: []string{hostedRepo, proxyRepo}})
	if r := f.get("/huggingface/hf-guarded/api/models/acme/other/revision/main"); r.status != http.StatusNotFound {
		t.Errorf("a proxy model of a claimed organisation = %d %s, want 404", r.status, r.body)
	}
}

func TestHFUpload_ValidateYAMLAcceptsAModelCardAndRefusesBrokenMetadata(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	url := "/huggingface/" + hostedRepo + "/api/validate-yaml"
	tests := []struct {
		name    string
		body    map[string]string
		status  int
		wantMsg string
	}{
		{"CardWithMetadata", map[string]string{"content": "---\nlicense: apache-2.0\ntags: [llm]\n---\n# Model\n", "repoType": "model"}, http.StatusOK, ""},
		{"CardWithoutMetadata", map[string]string{"content": "# Model\n", "repoType": "dataset"}, http.StatusOK, ""},
		{"RepoTypeOmitted", map[string]string{"content": "---\nlicense: mit\n---\n"}, http.StatusOK, ""},
		{"BrokenYAML", map[string]string{"content": "---\nlicense: [oops\n---\n", "repoType": "model"}, http.StatusBadRequest, "not valid YAML"},
		{"ListAtTheRoot", map[string]string{"content": "---\n- a\n---\n", "repoType": "model"}, http.StatusBadRequest, "not a YAML mapping"},
		{"Space", map[string]string{"content": "", "repoType": "space"}, http.StatusBadRequest, ""},
		{"BlockOverTheCap", map[string]string{"content": "---\n# " + strings.Repeat("a", maxCardMetadata+10) + "\n---\n", "repoType": "model"}, http.StatusBadRequest, "too large"},
		{"BodyOverTheCap", map[string]string{"content": strings.Repeat("a", maxCardBody+10), "repoType": "model"}, http.StatusRequestEntityTooLarge, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := f.postJSON(writerToken, url, tc.body)
			if r.status != tc.status {
				t.Fatalf("validate-yaml = %d %s, want %d", r.status, r.body, tc.status)
			}
			if tc.status == http.StatusOK && !strings.Contains(string(r.body), `"errors":[]`) {
				t.Errorf("an accepted card answers %s, want empty errors", r.body)
			}
			if tc.wantMsg != "" && (!strings.Contains(string(r.body), `"errors":[{"message":`) || !strings.Contains(string(r.body), tc.wantMsg)) {
				t.Errorf("a refused card answers %s, want errors naming %q", r.body, tc.wantMsg)
			}
		})
	}
}

func TestHFUpload_ProxyAndVirtualRepositoriesTakeNoUpload(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	for _, repo := range []string{proxyRepo, virtualRepo} {
		for _, p := range []struct{ method, path string }{
			{http.MethodPost, "/api/repos/create"},
			{http.MethodPost, "/api/validate-yaml"},
			{http.MethodPost, "/api/models/acme/widget/preupload/main"},
			{http.MethodPost, "/api/models/acme/widget/commit/main"},
			{http.MethodPost, "/acme/widget.git/info/lfs/objects/batch"},
			{http.MethodPost, "/api/models/acme/widget/branch/dev"},
		} {
			r := f.do(adminToken, p.method, "/huggingface/"+repo+p.path, []byte("{}"))
			if r.status != http.StatusMethodNotAllowed {
				t.Errorf("%s %s%s = %d %s, want 405", p.method, repo, p.path, r.status, r.body)
			}
		}
	}
}

func TestHFUpload_CommitRefusesWhatBreaksTheBounds(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	huge := string(make([]byte, lfsThreshold))
	tests := []struct {
		name string
		body []byte
		want int
	}{
		{"InlineFileAtTheLFSThreshold", commitBody("s", "", []commitFile{{path: "big.bin", content: huge}}), http.StatusBadRequest},
		{"PathWithADotDotSegment", commitBody("s", "", []commitFile{{path: "a/../b", content: "x"}}), http.StatusBadRequest},
		{"PathInsideDotGit", commitBody("s", "", []commitFile{{path: ".git/hooks/x", content: "x"}}), http.StatusBadRequest},
		{"NoHeader", []byte(`{"key":"file","value":{"path":"a","content":"","encoding":"base64"}}` + "\n"), http.StatusBadRequest},
		{"DuplicatePath", commitBody("s", "", []commitFile{{path: "a", content: "1"}, {path: "a", content: "2"}}), http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", tc.body)
			if r.status != tc.want {
				t.Fatalf("commit = %d %s, want %d", r.status, r.body, tc.want)
			}
			if !strings.Contains(string(r.body), `"error"`) || r.header.Get("X-Error-Message") == "" {
				t.Errorf("answer %s is not in the Hub's shape", r.body)
			}
		})
	}
	if n := f.count(`SELECT count(*) FROM versions`); n != 0 {
		t.Errorf("%d commits exist after refused commits", n)
	}
	// A commit to a tag or to a commit id is a 400, and to a repository that was
	// never created a 404.
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "a", content: "1"}})))
	for _, rev := range []string{"refs/tags/v1", strings.Repeat("a", 40)} {
		if r := f.commitRoute(writerToken, hostedRepo, "acme/widget", rev, commitBody("s", "", []commitFile{{path: "b", content: "1"}})); r.status != http.StatusBadRequest {
			t.Errorf("commit to %s = %d %s, want 400", rev, r.status, r.body)
		}
	}
	if r := f.commitRoute(writerToken, hostedRepo, "acme/never-created", "main", commitBody("s", "", nil)); r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "RepoNotFound" {
		t.Errorf("commit to a repository never created = %d %s, want 404 RepoNotFound", r.status, r.body)
	}
	if r := f.do(writerToken, http.MethodPost, "/huggingface/"+hostedRepo+"/api/models/acme/widget/commit/main?create_pr=1",
		commitBody("s", "", nil)); r.status != http.StatusBadRequest {
		t.Errorf("create_pr = %d, want 400", r.status)
	}
}

func TestHFPreupload_AnOIDIsOnlyForTheSamePathInTheBranchesHead(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	// Another tenant holds a file at the same path with other content.
	f.create(registry.CreateRepositoryParams{Name: "hf-tenant", Type: model.RepoTypeHosted})
	f.commit("hf-tenant", "other/x", map[string]string{"config.json": "secret"})
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "config.json", content: `{"a":1}`}})))

	r := f.postJSON(writerToken, "/huggingface/"+hostedRepo+"/api/models/acme/widget/preupload/main", map[string]any{"files": []map[string]any{
		{"path": "config.json", "size": 7}, {"path": "new.json", "size": 3},
	}})
	var ans struct {
		Files []struct{ Path, OID string } `json:"files"`
	}
	f.wantStatus(r, http.StatusOK)
	r.json(t, &ans)
	want := map[string]string{"config.json": model.GitBlobOID([]byte(`{"a":1}`)), "new.json": ""}
	for _, file := range ans.Files {
		if file.OID != want[file.Path] {
			t.Errorf("oid of %s = %q, want %q", file.Path, file.OID, want[file.Path])
		}
	}
	if strings.Contains(string(r.body), `"shouldIgnore":true`) {
		t.Errorf("preupload ignored a file: %s", r.body)
	}
}

// ---- I2: what a caller may name ----

// seedOtherTenant puts content in otherRepo, which writerToken cannot read.
func seedOtherTenant(f *fixture, content []byte) {
	f.t.Helper()
	_, err := f.reg.CommitHF(f.t.Context(), registry.CommitHFParams{
		Repo: otherRepo, Kind: model.HFModels, ID: "other/secret", Actor: "seed", Message: "seed",
		Put: []registry.HFPut{{Path: "secret.bin", Body: bytes.NewReader(content), Size: int64(len(content)), LFS: true}},
	})
	if err != nil {
		f.t.Fatalf("seeding the other tenant: %v", err)
	}
}

func TestHFBatch_AlreadyPresentOnlyForABlobTheCallerCanRead(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	secret := randomBytes(300, 7)
	seedOtherTenant(f, secret)

	// The blob exists in the store, placed in another tenant's repository. The
	// writer cannot read that repository, so it must upload: an answer of
	// "already present" would tell it the bytes exist somewhere, and a commit
	// would then hand them over.
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, secret)
	if ans.Objects[0].Actions["upload"].Href == "" {
		t.Fatalf("a blob placed only where the caller cannot read was reported present: %+v", ans)
	}
	// An administrator reads every repository, so for it the blob is present.
	ans = f.batch(adminToken, hostedRepo, "acme/widget", []string{"basic"}, secret)
	if ans.Objects[0].Actions != nil || ans.Objects[0].Error != nil {
		t.Fatalf("a blob the caller can read was not reported present: %+v", ans)
	}
	// A blob nobody holds needs an upload from everyone.
	if ans := f.batch(adminToken, hostedRepo, "acme/widget", []string{"basic"}, randomBytes(300, 9)); ans.Objects[0].Actions == nil {
		t.Fatalf("an unknown blob was reported present: %+v", ans)
	}
}

func TestHFCommit_LFSOidPlacedOnlyInAnotherTenantsRepoIsRefused(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	secret := randomBytes(300, 7)
	seedOtherTenant(f, secret)

	r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("steal", "", []commitFile{{path: "stolen.bin", lfs: secret}}))
	if r.status != http.StatusBadRequest {
		t.Fatalf("committing another tenant's oid = %d %s, want 400", r.status, r.body)
	}
	if strings.Contains(string(r.body), sha256Hex(secret)) {
		t.Errorf("the refusal repeats the oid: %s", r.body)
	}
	if n := f.count(`SELECT count(*) FROM versions v JOIN packages p ON p.id = v.package_id WHERE p.normalized_name = 'models/acme/widget'`); n != 0 {
		t.Errorf("%d commits exist after the refused one", n)
	}
	// Without the size the client sends for a copy, the answer is the same.
	noSize := bytes.ReplaceAll(commitBody("steal", "", []commitFile{{path: "stolen.bin", lfs: secret}}), []byte(`,"size":300`), nil)
	if r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", noSize); r.status != http.StatusBadRequest {
		t.Errorf("committing the oid with no size = %d %s, want 400", r.status, r.body)
	}
	// An administrator can read the other repository, so for it the same commit is allowed.
	f.createID(adminToken, hostedRepo, "acme/admin")
	f.wantCommit(f.commitRoute(adminToken, hostedRepo, "acme/admin", "main", commitBody("copy", "", []commitFile{{path: "copied.bin", lfs: secret}})))
}

func TestHFCommit_AStagedBlobIsOnlyForItsActorItsRepositoryItsSizeAndBeforeItExpires(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(300, 3)
	f.uploadObject(writerToken, hostedRepo, "acme/widget", content)

	commitAs := func(token string, files ...commitFile) response {
		return f.commitRoute(token, hostedRepo, "acme/widget", "main", commitBody("s", "", files))
	}
	// Another actor with write access to the same repository did not stage it.
	f.create(registry.CreateRepositoryParams{Name: "hf-writers", Type: model.RepoTypeHosted})
	if r := commitAs(otherToken, commitFile{path: "m.bin", lfs: content}); r.status == http.StatusOK {
		t.Errorf("another actor committed a staged blob: %s", r.body)
	}
	// The same actor with a size that is not the staged one.
	wrongSize := bytes.ReplaceAll(commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}}), []byte(`"size":300`), []byte(`"size":299`))
	if r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", wrongSize); r.status != http.StatusBadRequest {
		t.Errorf("a wrong size = %d %s, want 400", r.status, r.body)
	}
	// Past its expiry the staging is no longer an authority.
	if _, err := f.data.Pool().Exec(t.Context(), `UPDATE hf_staged_blobs SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatalf("expiring: %v", err)
	}
	if r := commitAs(writerToken, commitFile{path: "m.bin", lfs: content}); r.status != http.StatusBadRequest {
		t.Errorf("an expired staging = %d %s, want 400", r.status, r.body)
	}
	if _, err := f.data.Pool().Exec(t.Context(), `UPDATE hf_staged_blobs SET expires_at = now() + interval '1 hour'`); err != nil {
		t.Fatalf("restoring: %v", err)
	}
	f.wantCommit(commitAs(writerToken, commitFile{path: "m.bin", lfs: content}))
}

func TestHFCommit_ABlobWhoseRowIsGoneFailsCleanlyAndAsksForAnotherUpload(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(300, 4)
	f.uploadObject(writerToken, hostedRepo, "acme/widget", content)
	// The collector took the blob after the staging row expired and was reaped,
	// then the row came back from a retry: here the row is simply made to point
	// at a digest with no blob by dropping the blob row's reference check.
	if _, err := f.data.Pool().Exec(t.Context(), `ALTER TABLE hf_staged_blobs DROP CONSTRAINT hf_staged_blobs_blob_digest_fkey`); err != nil {
		t.Fatalf("dropping the constraint: %v", err)
	}
	if _, err := f.data.Pool().Exec(t.Context(), `DELETE FROM blobs WHERE digest = $1`, "sha256:"+sha256Hex(content)); err != nil {
		t.Fatalf("deleting the blob row: %v", err)
	}
	r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}}))
	if r.status != http.StatusBadRequest || !strings.Contains(r.header.Get("X-Error-Message"), "upload it again") {
		t.Fatalf("a commit of a vanished blob = %d %s, want 400 asking for another upload", r.status, r.body)
	}
}

// ---- the signed byte routes ----

func TestHFPut_BytesThatAreNotTheSignedObjectAreRefusedAndStageNothing(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(300, 5)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, content)
	href := ans.Objects[0].Actions["upload"].Href

	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"SameLengthOtherBytes", randomBytes(300, 6)},
		{"Shorter", content[:299]},
		{"Longer", append(append([]byte{}, content...), 0)},
		{"Empty", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.raw(http.MethodPut, href, "", tc.body)
			if r.status != http.StatusBadRequest {
				t.Fatalf("PUT = %d %s, want 400", r.status, r.body)
			}
			if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 0 {
				t.Fatalf("%d staged rows after a refused PUT", n)
			}
		})
	}
	// A chunked body, which declares no length, is held to the signed size too.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, href, io.NopCloser(bytes.NewReader(randomBytes(300, 8))))
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a chunked body of other bytes = %d, want 400", res.StatusCode)
	}
	f.wantStatus(f.raw(http.MethodPut, href, "", content), http.StatusOK)
}

// TestHFPut_AnOIDOnlyKnownFromAnotherTenantStagesNothingForGarbage is the dedup
// oracle: the blob already exists, so a store that skipped hashing "because it
// has this digest" would accept any body and stage the caller for bytes they
// never had.
func TestHFPut_AnOIDOnlyKnownFromAnotherTenantStagesNothingForGarbage(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	secret := randomBytes(300, 7)
	seedOtherTenant(f, secret)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, secret)
	href := ans.Objects[0].Actions["upload"].Href
	if r := f.raw(http.MethodPut, href, "", randomBytes(300, 99)); r.status != http.StatusBadRequest {
		t.Fatalf("garbage for an existing oid = %d %s, want 400", r.status, r.body)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 0 {
		t.Fatalf("%d staged rows after garbage for an existing oid", n)
	}
	if r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "x", lfs: secret}})); r.status != http.StatusBadRequest {
		t.Errorf("commit after the refused PUT = %d %s, want 400", r.status, r.body)
	}
}

func TestHFPart_APartOfAnotherSizeOrNumberIsRefusedAndCompletionChecksTheEtags(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(250, 11)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content)
	up := ans.Objects[0].Actions["upload"]
	part := func(n int) string { return up.Header[fmt.Sprintf("%05d", n)] }

	if r := f.raw(http.MethodPut, part(1), "", content[:99]); r.status != http.StatusBadRequest {
		t.Errorf("a short part = %d, want 400", r.status)
	}
	if r := f.raw(http.MethodPut, part(3), "", content[:100]); r.status != http.StatusBadRequest {
		t.Errorf("a last part of a full chunk = %d, want 400", r.status)
	}
	// A URL for part 1 does not serve part 2.
	other := strings.Replace(part(1), "/parts/1?", "/parts/2?", 1)
	if r := f.raw(http.MethodPut, other, "", content[100:200]); r.status != http.StatusForbidden {
		t.Errorf("a part URL used for another part = %d, want 403", r.status)
	}
	etags := make([]string, 3)
	for i, c := range [][]byte{content[:100], content[100:200], content[200:]} {
		r := f.raw(http.MethodPut, part(i+1), "", c)
		f.wantStatus(r, http.StatusOK)
		etags[i] = r.header.Get("ETag")
	}
	complete := func(parts ...map[string]any) response {
		b, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": parts})
		return f.raw(http.MethodPost, up.Href, "", b)
	}
	p := func(n int, etag string) map[string]any { return map[string]any{"partNumber": n, "etag": etag} }
	if r := complete(p(1, etags[0]), p(2, etags[1])); r.status != http.StatusBadRequest {
		t.Errorf("a completion missing a part = %d, want 400", r.status)
	}
	if r := complete(p(1, etags[0]), p(2, etags[2]), p(3, etags[1])); r.status != http.StatusBadRequest {
		t.Errorf("a completion with swapped etags = %d, want 400", r.status)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 0 {
		t.Fatalf("%d staged blobs after refused completions", n)
	}
	f.wantStatus(complete(p(1, etags[0]), p(2, etags[1]), p(3, etags[2])), http.StatusOK)
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 1 {
		t.Fatalf("%d staged blobs after the completion, want 1", n)
	}
	// The same completion again, as a client retries when the answer was lost.
	f.wantStatus(complete(p(1, etags[0]), p(2, etags[1]), p(3, etags[2])), http.StatusOK)
}

func TestHFPart_APartUploadedWithWrongBytesFailsTheCompletionsHash(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(250, 12)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content)
	up := ans.Objects[0].Actions["upload"]
	bad := randomBytes(250, 13)
	var parts []map[string]any
	for i, c := range [][]byte{bad[:100], bad[100:200], bad[200:]} {
		r := f.raw(http.MethodPut, up.Header[fmt.Sprintf("%05d", i+1)], "", c)
		f.wantStatus(r, http.StatusOK)
		parts = append(parts, map[string]any{"partNumber": i + 1, "etag": r.header.Get("ETag")})
	}
	b, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": parts})
	if r := f.raw(http.MethodPost, up.Href, "", b); r.status != http.StatusBadRequest {
		t.Fatalf("a completion of other bytes = %d %s, want 400", r.status, r.body)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 0 {
		t.Fatalf("%d staged blobs after a failed completion", n)
	}
}

func TestHFVerify_NeedsABearerTokenAndAnObjectThisCallerStaged(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(300, 14)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, content)
	verify := ans.Objects[0].Actions["verify"].Href
	body, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "size": len(content)})

	if r := f.raw(http.MethodPost, verify, "", body); r.status != http.StatusUnauthorized {
		t.Errorf("verify with no token = %d, want 401", r.status)
	}
	if r := f.raw(http.MethodPost, verify, writerToken, body); r.status != http.StatusNotFound {
		t.Errorf("verify before the bytes = %d %s, want 404", r.status, r.body)
	}
	f.wantStatus(f.raw(http.MethodPut, ans.Objects[0].Actions["upload"].Href, "", content), http.StatusOK)
	f.wantStatus(f.raw(http.MethodPost, verify, writerToken, body), http.StatusOK)
	// Another caller that may write here did not stage it, and cannot read it.
	if r := f.raw(http.MethodPost, verify, readerToken, body); r.status != http.StatusForbidden {
		t.Errorf("verify by a read-only token = %d, want 403", r.status)
	}
}

// ---- rule 7: only the byte routes skip bearer auth ----

func TestRouteWalk_OnlyHuggingFaceUploadBytesSkipBearerAuth(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(250, 15)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content)
	up := ans.Objects[0].Actions["upload"]
	single := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, content).Objects[0].Actions["upload"].Href
	part1 := up.Header["00001"]
	complete := up.Href

	// Every route kind answers 401 with no credential, except the three that carry
	// a signature and the four CAS routes (xorb, chunk, grant, shard) that carry
	// a Xet token (walked in TestHFXetUpload_CASRoutesAnswerOnlyToAValidToken). A new kind is
	// bearer-protected unless it says otherwise, and this fails if one is added
	// without a case here.
	base := "/huggingface/" + hostedRepo
	bearer := map[routeKind]struct{ method, path string }{
		routeFile:         {http.MethodGet, "/acme/widget/resolve/main/a.txt"},
		routeRepoInfo:     {http.MethodGet, "/api/models/acme/widget"},
		routeRevision:     {http.MethodGet, "/api/models/acme/widget/revision/main"},
		routeTree:         {http.MethodGet, "/api/models/acme/widget/tree/main"},
		routePathsInfo:    {http.MethodPost, "/api/models/acme/widget/paths-info/main"},
		routeRefs:         {http.MethodGet, "/api/models/acme/widget/refs"},
		routeCommits:      {http.MethodGet, "/api/models/acme/widget/commits/main"},
		routeWhoami:       {http.MethodGet, "/api/whoami-v2"},
		routeCreate:       {http.MethodPost, "/api/repos/create"},
		routeValidateYAML: {http.MethodPost, "/api/validate-yaml"},
		routePreupload:    {http.MethodPost, "/api/models/acme/widget/preupload/main"},
		routeCommit:       {http.MethodPost, "/api/models/acme/widget/commit/main"},
		routeLFSBatch:     {http.MethodPost, "/acme/widget.git/info/lfs/objects/batch"},
		routeLFSVerify:    {http.MethodPost, "/acme/widget.git/info/lfs/verify"},
		routeRefWrite:     {http.MethodPost, "/api/models/acme/widget/branch/dev"},
		routeXetToken:     {http.MethodGet, "/api/models/acme/widget/xet-write-token/main"},
	}
	var skipped []routeKind
	for kind := range routeKindCount {
		if kind.signed() || kind.xetToken() {
			skipped = append(skipped, kind)
			continue
		}
		c, ok := bearer[kind]
		if !ok {
			t.Errorf("route kind %d is not signed and has no bearer case: add one", kind)
			continue
		}
		rt, parsed := parseRoute(strings.TrimPrefix(base+c.path, "/huggingface/"))
		if !parsed || rt.kind != kind {
			t.Errorf("%s parses as kind %d, not %d", c.path, rt.kind, kind)
			continue
		}
		if r := f.do("", c.method, base+c.path, []byte("{}")); r.status != http.StatusUnauthorized {
			t.Errorf("kind %d (%s %s) with no credential = %d, want 401", kind, c.method, c.path, r.status)
		}
	}
	if want := []routeKind{routeLFSPut, routeLFSPart, routeLFSComplete, routeCASXorb, routeCASChunk, routeCASGrant, routeCASShard}; fmt.Sprint(skipped) != fmt.Sprint(want) {
		t.Fatalf("the routes that skip bearer auth are %v, want exactly %v", skipped, want)
	}

	// The three answer without a credential only with a good signature, and each
	// refuses a missing, expired, tampered, wrong-repository, wrong-oid or
	// wrong-actor one.
	type signed struct {
		name, method, href string
		body               []byte
	}
	completeBody, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": []any{}})
	routes := []signed{
		{"single", http.MethodPut, single, content},
		{"part", http.MethodPut, part1, content[:100]},
		{"complete", http.MethodPost, complete, completeBody},
	}
	mutate := func(href string, change func(*url.URL, url.Values)) string {
		u, err := url.Parse(href)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		change(u, q)
		u.RawQuery = q.Encode()
		return u.String()
	}
	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			variants := map[string]string{
				"MissingSignature": mutate(rt.href, func(_ *url.URL, q url.Values) { q.Del("g") }),
				"NoQueryAtAll":     mutate(rt.href, func(_ *url.URL, q url.Values) { clear(q) }),
				"Tampered":         mutate(rt.href, func(_ *url.URL, q url.Values) { q.Set("g", tamper(q.Get("g"))) }),
				"WrongActor":       mutate(rt.href, func(_ *url.URL, q url.Values) { q.Set("a", "token:reader") }),
				"WrongSize":        mutate(rt.href, func(_ *url.URL, q url.Values) { q.Set("s", "251") }),
				"LongerExpiry":     mutate(rt.href, func(_ *url.URL, q url.Values) { q.Set("e", "99999999999") }),
				"WrongRepository":  strings.Replace(rt.href, "/huggingface/"+hostedRepo+"/", "/huggingface/"+otherRepo+"/", 1),
				"WrongOID": strings.Replace(rt.href, "/lfs/objects/"+sha256Hex(content),
					"/lfs/objects/"+sha256Hex(randomBytes(250, 77)), 1),
				"UnknownKey": mutate(rt.href, func(_ *url.URL, q url.Values) { q.Set("k", "nosuchkey") }),
			}
			for name, href := range variants {
				if href == rt.href {
					t.Fatalf("%s: the variant did not change the URL", name)
				}
				r := f.raw(rt.method, href, "", rt.body)
				if r.status != http.StatusForbidden {
					t.Errorf("%s: %d %s, want 403", name, r.status, r.body)
				}
			}
			// The wrong method on a good URL is a 405, and a bearer token adds nothing.
			wrong := http.MethodDelete
			if r := f.raw(wrong, rt.href, adminToken, nil); r.status != http.StatusMethodNotAllowed {
				t.Errorf("DELETE = %d, want 405", r.status)
			}
			// A URL for one action does not serve another: a part URL cannot be
			// replayed as the single PUT, or the other way round.
			if rt.name == "part" {
				u := strings.Replace(rt.href, "/parts/1?", "?", 1)
				if r := f.raw(http.MethodPut, u, "", rt.body); r.status != http.StatusForbidden {
					t.Errorf("a part URL as a single PUT = %d, want 403", r.status)
				}
			}
			if rt.name == "single" {
				u := strings.Replace(rt.href, "/lfs/objects/"+sha256Hex(content)+"?", "/lfs/objects/"+sha256Hex(content)+"/parts/1?", 1)
				if r := f.raw(http.MethodPut, u, "", rt.body); r.status != http.StatusForbidden {
					t.Errorf("a single URL as a part = %d, want 403", r.status)
				}
			}
		})
	}

	// Expired: the clock moves past the URL's life.
	f.clock.Advance(urlLifetime(250) + time.Minute)
	for _, rt := range routes {
		if r := f.raw(rt.method, rt.href, "", rt.body); r.status != http.StatusForbidden {
			t.Errorf("%s after expiry = %d %s, want 403", rt.name, r.status, r.body)
		}
	}
	f.clock.Advance(-(urlLifetime(250) + time.Minute))
	// And with the clock back, the untouched single URL still works with no credential.
	f.wantStatus(f.raw(http.MethodPut, single, "", content), http.StatusOK)
}

func TestHFUpload_AnExpiryIsCheckedWhenARequestStartsSoALongBodyStillCompletes(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(400, 16)
	ans := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, content)
	href := ans.Objects[0].Actions["upload"].Href

	pr, pw := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, href, pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(content))
	done := make(chan int, 1)
	go func() {
		res, err := f.ts.Client().Do(req)
		if err != nil {
			done <- -1
			return
		}
		_ = res.Body.Close()
		done <- res.StatusCode
	}()
	before := f.clock.Calls()
	_, _ = pw.Write(content[:100])
	// Wait until the server has read the clock to check the URL, then expire it
	// while the body is still arriving.
	for deadline := time.Now().Add(5 * time.Second); f.clock.Calls() == before; {
		if time.Now().After(deadline) {
			t.Fatal("the request never reached the signature check")
		}
		time.Sleep(time.Millisecond)
	}
	f.clock.Advance(urlLifetime(400) + time.Minute)
	_, _ = pw.Write(content[100:])
	_ = pw.Close()
	if status := <-done; status != http.StatusOK {
		t.Fatalf("a PUT that began before expiry = %d, want 200", status)
	}
}

// ---- branches and tags ----

func TestHFRefs_BranchesAndTagsAreCreatedAndDeletedAndBadNamesRefused(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	first := f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("one", "", []commitFile{{path: "a.txt", content: "a"}})))
	base := "/huggingface/" + hostedRepo + "/api/models/acme/widget"

	f.wantStatus(f.postJSON(writerToken, base+"/branch/dev", map[string]string{"startingPoint": first}), http.StatusOK)
	f.wantStatus(f.postJSON(writerToken, base+"/branch/"+url.PathEscape("feature/x"), map[string]any{}), http.StatusOK)
	if r := f.postJSON(writerToken, base+"/branch/dev", map[string]any{}); r.status != http.StatusConflict {
		t.Errorf("an existing branch = %d, want 409", r.status)
	}
	f.wantStatus(f.postJSON(writerToken, base+"/tag/main", map[string]string{"tag": "v1", "message": "release"}), http.StatusOK)
	if r := f.postJSON(writerToken, base+"/tag/main", map[string]string{"tag": "dev"}); r.status != http.StatusConflict {
		t.Errorf("a tag named like a branch = %d, want 409", r.status)
	}
	for _, name := range []string{strings.Repeat("a", 40), strings.Repeat("b", 64), "a..b", "x.lock", "bad name"} {
		if r := f.postJSON(writerToken, base+"/branch/"+url.PathEscape(name), map[string]any{}); r.status != http.StatusBadRequest {
			t.Errorf("branch %q = %d %s, want 400", name, r.status, r.body)
		}
		if r := f.postJSON(writerToken, base+"/tag/main", map[string]string{"tag": name}); r.status != http.StatusBadRequest {
			t.Errorf("tag %q = %d %s, want 400", name, r.status, r.body)
		}
	}
	if r := f.postJSON(writerToken, base+"/branch/missing", map[string]string{"startingPoint": "nope"}); r.status != http.StatusNotFound {
		t.Errorf("a branch from a missing start = %d, want 404", r.status)
	}

	var refs struct {
		Branches []struct{ Name, TargetCommit string } `json:"branches"`
		Tags     []struct{ Name, TargetCommit string } `json:"tags"`
	}
	f.wantStatus(f.get(base+"/refs"), http.StatusOK).json(t, &refs)
	if len(refs.Branches) != 3 || len(refs.Tags) != 1 || refs.Tags[0].Name != "v1" || refs.Tags[0].TargetCommit != first {
		t.Fatalf("refs = %+v", refs)
	}

	del := func(path string) response { return f.do(writerToken, http.MethodDelete, base+path, nil) }
	f.wantStatus(del("/branch/dev"), http.StatusOK)
	f.wantStatus(del("/tag/v1"), http.StatusOK)
	if r := del("/branch/dev"); r.status != http.StatusNotFound {
		t.Errorf("deleting a deleted branch = %d, want 404", r.status)
	}
	if r := del("/branch/main"); r.status != http.StatusBadRequest {
		t.Errorf("deleting the default branch = %d, want 400", r.status)
	}
	if r := del("/tag/dev"); r.status != http.StatusNotFound {
		t.Errorf("deleting a branch as a tag = %d, want 404", r.status)
	}
	if n := f.count(`SELECT count(*) FROM hf_ref_events WHERE to_commit IS NULL`); n != 2 {
		t.Errorf("%d deletion events, want 2", n)
	}
	if r := f.do(writerToken, http.MethodPut, base+"/branch/dev", nil); r.status != http.StatusMethodNotAllowed {
		t.Errorf("PUT on a ref route = %d, want 405", r.status)
	}
}

// ---- Xet: the token is served; the rest of the Hub surface is not ----

func TestHFUpload_TheXetWriteTokenIsServedAndTheReadTokenIsNot(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	r := f.do(writerToken, http.MethodGet, "/huggingface/"+hostedRepo+"/api/models/acme/widget/xet-write-token/main", nil)
	if r.status != http.StatusOK || r.header.Get("X-Xet-Access-Token") == "" {
		t.Fatalf("xet-write-token = %d %s, want 200 and a token", r.status, r.body)
	}
	if r := f.do(writerToken, http.MethodGet, "/huggingface/"+hostedRepo+"/api/models/acme/widget/xet-read-token/main", nil); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("xet-read-token = %d, want 405", r.status)
	}
	for _, path := range []string{"/cas/v1/xorbs/default/abc", "/api/agent-harnesses", "/api/spaces/acme/x", "/lfs/objects/abc"} {
		if r := f.get("/huggingface/" + hostedRepo + path); r.status != http.StatusNotFound || r.header.Get("X-Error-Code") != "EntryNotFound" {
			t.Errorf("GET %s = %d %q, want 404 EntryNotFound", path, r.status, r.header.Get("X-Error-Code"))
		}
	}
}

// ---- the work is the same bytes ----

func TestHFUpload_ASecondUploadOfTheSameBytesToAnotherIDReusesTheBlob(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(adminToken, hostedRepo, "acme/one")
	f.createID(adminToken, hostedRepo, "acme/two")
	content := randomBytes(500, 17)
	f.uploadObject(adminToken, hostedRepo, "acme/one", content)
	c1 := f.wantCommit(f.commitRoute(adminToken, hostedRepo, "acme/one", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}})))
	// Now placed where the admin can read it: nothing to upload.
	ans := f.batch(adminToken, hostedRepo, "acme/two", []string{"basic"}, content)
	if ans.Objects[0].Actions != nil {
		t.Fatalf("an object already placed was asked for again: %+v", ans)
	}
	c2 := f.wantCommit(f.commitRoute(adminToken, hostedRepo, "acme/two", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}})))
	if c1 != c2 {
		t.Errorf("the same tree is commit %s and %s, want one id", c1, c2)
	}
	if n := f.count(`SELECT count(*) FROM blobs WHERE digest = $1`, "sha256:"+sha256Hex(content)); n != 1 {
		t.Errorf("%d blob rows for one object", n)
	}
}

func TestHFUpload_ObjectsOfEveryKindAreHashedIntoTheOIDTheClientSent(t *testing.T) {
	// The oid in a commit is the sha256 of the content, and Sindri computes it.
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(321, 18)
	f.uploadObject(writerToken, hostedRepo, "acme/widget", content)
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}})))
	sum := sha256.Sum256(content)
	var digest string
	if err := f.data.Pool().QueryRow(t.Context(),
		`SELECT blob_digest FROM files WHERE filename = 'm.bin'`).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	if digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("stored digest %s", digest)
	}
}
