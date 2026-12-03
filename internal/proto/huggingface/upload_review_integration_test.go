//go:build integration

package huggingface

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// lockedBuffer is a log sink the server may write to from many goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestHFBatch_AnOversizedBatchIsRefusedBeforeAnyURLIsMinted(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	// A thousand objects of a tebibyte each, offering multipart, would be about
	// 16 million part URLs.
	objects := make([]map[string]any, 1000)
	for i := range objects {
		objects[i] = map[string]any{"oid": sha256Hex([]byte(fmt.Sprint(i))), "size": int64(1) << 40}
	}
	start := time.Now()
	r := f.postJSON(writerToken, "/huggingface/"+hostedRepo+"/acme/widget.git/info/lfs/objects/batch", map[string]any{
		"operation": "upload", "transfers": []string{"basic", "multipart"}, "objects": objects, "hash_algo": "sha256",
	})
	if r.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversized batch = %d %.200s, want 413", r.status, r.body)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("refusing it took %v: it should cost a sum, not a mint", took)
	}
	if len(r.body) > 1000 {
		t.Errorf("the refusal is %d bytes", len(r.body))
	}
	// The same objects without multipart are one PUT each and stay within bounds.
	r = f.postJSON(writerToken, "/huggingface/"+hostedRepo+"/acme/widget.git/info/lfs/objects/batch", map[string]any{
		"operation": "upload", "transfers": []string{"basic"}, "objects": objects[:5], "hash_algo": "sha256",
	})
	f.wantStatus(r, http.StatusOK)
	// An object over the size limit is refused by itself, in the shape the client reads.
	r = f.postJSON(writerToken, "/huggingface/"+hostedRepo+"/acme/widget.git/info/lfs/objects/batch", map[string]any{
		"operation": "upload", "transfers": []string{"basic", "multipart"}, "hash_algo": "sha256",
		"objects": []map[string]any{{"oid": sha256Hex([]byte("x")), "size": int64(2) << 40}},
	})
	var ans batchAnswer
	f.wantStatus(r, http.StatusOK)
	r.json(t, &ans)
	if ans.Objects[0].Error == nil || ans.Objects[0].Actions != nil {
		t.Errorf("an object over the limit = %+v, want an error and no actions", ans.Objects[0])
	}
}

func TestHFDeleteRepoID_RefusesACommitTheLedgerNamesAndRecordsAnAuditRowWhenItDeletes(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	ctx := t.Context()
	if _, err := f.lc.SetStages(ctx, []lifecycle.StageSpec{{Name: "dev", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}}}); err != nil {
		t.Fatal(err)
	}
	promoted := f.commit(hostedRepo, "acme/promoted", map[string]string{"a.txt": "a"})
	f.commit(hostedRepo, "acme/plain", map[string]string{"b.txt": "b"})
	if _, err := f.ev.Attach(ctx, attachParams(promoted.Digest, []byte(`{"spdxVersion":"SPDX-2.3"}`))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lc.Promote(ctx, lifecycle.ChangeParams{Digest: promoted.Digest, Repository: hostedRepo, Stage: "dev", Actor: "user:t", Reason: "t"}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.reg.DeleteHFRepoID(ctx, hostedRepo, model.HFModels, "acme/promoted", "admin"); !errors.Is(err, registry.ErrHasHistory) {
		t.Fatalf("deleting a promoted id = %v, want ErrHasHistory", err)
	}
	if n := f.count(`SELECT count(*) FROM versions v JOIN packages p ON p.id = v.package_id WHERE p.normalized_name = 'models/acme/promoted'`); n != 1 {
		t.Errorf("a refused delete removed the commit: %d left", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_repo_deletions`); n != 0 {
		t.Errorf("a refused delete left %d audit rows", n)
	}
	if n, err := f.reg.DeleteHFRepoID(ctx, hostedRepo, model.HFModels, "acme/plain", "admin"); err != nil || n != 1 {
		t.Fatalf("deleting an unpromoted id = %d, %v", n, err)
	}
	var who, pkg string
	var commits int
	if err := f.data.Pool().QueryRow(ctx, `SELECT deleted_by, package, commits FROM hf_repo_deletions`).Scan(&who, &pkg, &commits); err != nil {
		t.Fatalf("no audit row: %v", err)
	}
	if who != "admin" || pkg != "models/acme/plain" || commits != 1 {
		t.Errorf("audit row = %s %s %d", who, pkg, commits)
	}
	// Through the management API the refusal is a 409.
	rr := f.do(adminToken, http.MethodDelete, "/api/v1/repositories/"+hostedRepo+"/huggingface/"+url.PathEscape("models/acme/promoted"), nil)
	if rr.status != http.StatusConflict || !strings.Contains(string(rr.body), "HAS_HISTORY") {
		t.Errorf("API delete of a promoted id = %d %s, want 409 HAS_HISTORY", rr.status, rr.body)
	}
}

func TestHFComplete_ARetryWhileTheFirstCompletionRunsWaitsForItAndSucceeds(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(1000, 41) // ten parts
	up := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content).Objects[0].Actions["upload"]
	var parts []map[string]any
	for i := 1; i <= 10; i++ {
		r := f.raw(http.MethodPut, up.Header[fmt.Sprintf("%05d", i)], "", content[(i-1)*100:i*100])
		f.wantStatus(r, http.StatusOK)
		parts = append(parts, map[string]any{"partNumber": i, "etag": r.header.Get("ETag")})
	}
	body, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": parts})
	var wg sync.WaitGroup
	statuses := make([]int, 4)
	for i := range statuses {
		wg.Go(func() { statuses[i] = f.raw(http.MethodPost, up.Href, "", body).status })
	}
	wg.Wait()
	for i, s := range statuses {
		if s != http.StatusOK {
			t.Errorf("completion %d = %d, want 200: a retry waits for the first and finds the object staged", i, s)
		}
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 1 {
		t.Errorf("%d staged blobs, want 1", n)
	}
}

func TestHFComplete_AFailedCompletionDropsItsPartRows(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(250, 42)
	up := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content).Objects[0].Actions["upload"]
	bad := randomBytes(250, 43)
	var parts []map[string]any
	for i, c := range [][]byte{bad[:100], bad[100:200], bad[200:]} {
		r := f.raw(http.MethodPut, up.Header[fmt.Sprintf("%05d", i+1)], "", c)
		f.wantStatus(r, http.StatusOK)
		parts = append(parts, map[string]any{"partNumber": i + 1, "etag": r.header.Get("ETag")})
	}
	b, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": parts})
	if r := f.raw(http.MethodPost, up.Href, "", b); r.status != http.StatusBadRequest {
		t.Fatalf("completion of other bytes = %d, want 400", r.status)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_parts`); n != 0 {
		t.Errorf("%d part rows remain after the failed completion", n)
	}
}

func TestHFUpload_NoSignatureOrSignedURLReachesTheLogs(t *testing.T) {
	logs := &lockedBuffer{}
	f := newFixture(t, fixtureOptions{chunkSize: 100, logs: logs})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(250, 44)
	up := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content).Objects[0].Actions["upload"]
	var secrets []string
	for _, href := range up.Header {
		if strings.Contains(href, "?") {
			secrets = append(secrets, href)
		}
	}
	secrets = append(secrets, up.Href)
	// Good requests, bad ones and a refused completion all pass through the access log.
	for i := 1; i <= 3; i++ {
		f.raw(http.MethodPut, up.Header[fmt.Sprintf("%05d", i)], "", content[(i-1)*100:min(i*100, 250)])
	}
	f.raw(http.MethodPut, up.Header["00001"]+"x", "", content[:100])
	f.raw(http.MethodPost, up.Href, "", []byte(`{"oid":"`+sha256Hex(content)+`","parts":[]}`))
	var sigs []string
	for _, s := range secrets {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		sigs = append(sigs, u.Query().Get("g"), u.RawQuery)
	}
	got := logs.String()
	if !strings.Contains(got, "/lfs/objects/") {
		t.Fatalf("the access log recorded none of the requests:\n%s", got)
	}
	if regexp.MustCompile(`[?&]g=`).MatchString(got) {
		t.Errorf("the log holds a query string with a signature")
	}
	for _, s := range sigs {
		if s != "" && strings.Contains(got, s) {
			t.Errorf("the log holds %q", s)
		}
	}
}

func TestHFUpload_AnErrorIsLoggedWithTheRequestID(t *testing.T) {
	logs := &lockedBuffer{}
	f := newFixture(t, fixtureOptions{logs: logs, noPublicURL: true})
	r := f.createID(writerToken, hostedRepo, "acme/widget")
	if r.status != http.StatusInternalServerError {
		t.Fatalf("create without publicUrl = %d, want 500", r.status)
	}
	id := r.header.Get("X-Request-Id")
	if id == "" || !strings.Contains(logs.String(), "request_id="+id) || !strings.Contains(logs.String(), "needs publicUrl") {
		t.Errorf("the error was not logged with request id %q:\n%s", id, logs.String())
	}
}

func TestHFCommit_ManyLFSFilesCostOneReadableListingAndOneStagedQuery(t *testing.T) {
	q := &queryLog{}
	f := newFixture(t, fixtureOptions{tracer: q})
	f.createID(adminToken, hostedRepo, "acme/widget")
	var files []commitFile
	for i := range 20 {
		c := randomBytes(300, byte(100+i))
		seedOtherTenant2(f, fmt.Sprintf("other/x%d", i), c)
		files = append(files, commitFile{path: fmt.Sprintf("m%d.bin", i), lfs: c})
	}
	q.reset()
	f.wantCommit(f.commitRoute(adminToken, hostedRepo, "acme/widget", "main", commitBody("s", "", files)))
	if n := q.count("ListAllRepositories"); n != 1 {
		t.Errorf("%d repository listings for 20 files, want 1", n)
	}
	if n := q.count("ListHFStagedBlobs"); n != 1 {
		t.Errorf("%d staged queries for 20 files, want 1", n)
	}
}

func seedOtherTenant2(f *fixture, id string, content []byte) {
	f.t.Helper()
	_, err := f.reg.CommitHF(f.t.Context(), registry.CommitHFParams{
		Repo: otherRepo, Kind: model.HFModels, ID: id, Actor: "seed", Message: "seed",
		Put: []registry.HFPut{{Path: "f.bin", Body: bytes.NewReader(content), Size: int64(len(content)), LFS: true}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func TestHFRotate_RevokingPreviousKeysStopsTheirURLsAtOnce(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(200, 45)
	href := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, content).Objects[0].Actions["upload"].Href

	// A plain rotation keeps the old URL working.
	f.wantStatus(f.do(adminToken, http.MethodPost, "/api/v1/huggingface/signing-key/rotate", nil), http.StatusOK)
	f.clock.Advance(2 * time.Minute) // past the keyring's refresh
	f.wantStatus(f.raw(http.MethodPut, href, "", content), http.StatusOK)
	// A revoking one does not.
	r := f.do(adminToken, http.MethodPost, "/api/v1/huggingface/signing-key/rotate?revoke_previous=true", nil)
	f.wantStatus(r, http.StatusOK)
	if !strings.Contains(string(r.body), `"keys":1`) {
		t.Errorf("after revoking, %s, want one key", r.body)
	}
	f.clock.Advance(2 * time.Minute)
	if r := f.raw(http.MethodPut, href, "", content); r.status != http.StatusForbidden {
		t.Errorf("a URL of a revoked key = %d, want 403", r.status)
	}
}
