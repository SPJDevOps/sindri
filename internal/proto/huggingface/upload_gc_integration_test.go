//go:build integration

package huggingface

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/spj/sindri/internal/gc"
	"github.com/spj/sindri/internal/model"
)

// collect ages every blob past the grace period and runs a collection, which is
// the worst case for an upload: everything not rooted is a candidate.
func (f *fixture) collect() gc.Result {
	f.t.Helper()
	if _, err := f.data.Pool().Exec(f.t.Context(), `UPDATE blobs SET last_seen_at = now() - interval '2 days'`); err != nil {
		f.t.Fatalf("ageing blobs: %v", err)
	}
	c, err := gc.New(gc.Options{Database: f.data, CAS: f.cas, Grace: time.Hour})
	if err != nil {
		f.t.Fatalf("gc.New: %v", err)
	}
	res, err := c.Collect(f.t.Context())
	if err != nil {
		f.t.Fatalf("Collect: %v", err)
	}
	return res
}

func (f *fixture) blobExists(content []byte) bool {
	f.t.Helper()
	d, err := model.ParseDigest("sha256:" + sha256Hex(content))
	if err != nil {
		f.t.Fatalf("ParseDigest: %v", err)
	}
	_, err = f.cas.Stat(f.t.Context(), d)
	return err == nil
}

func TestHFGC_ACollectionWhileASinglePutIsInFlightLosesNothing(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(400, 21)
	href := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic"}, content).Objects[0].Actions["upload"].Href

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
	_, _ = pw.Write(content[:150])
	f.collect() // halfway through the body
	_, _ = pw.Write(content[150:])
	_ = pw.Close()
	if status := <-done; status != http.StatusOK {
		t.Fatalf("the PUT that a collection ran beside = %d, want 200", status)
	}
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}})))
	if got := f.get("/huggingface/" + hostedRepo + "/acme/widget/resolve/main/m.bin"); got.status != http.StatusOK || string(got.body) != string(content) {
		t.Fatalf("download after the collection = %d, %d bytes", got.status, len(got.body))
	}
}

func TestHFGC_ABlobStagedButNotYetCommittedSurvivesACollection(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(400, 22)
	f.uploadObject(writerToken, hostedRepo, "acme/widget", content)

	res := f.collect()
	if !f.blobExists(content) {
		t.Fatalf("a staged blob was collected (%+v)", res)
	}
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}})))
	// Placed now: rooted by its file row, and the staging row is spent.
	f.collect()
	if got := f.get("/huggingface/" + hostedRepo + "/acme/widget/resolve/main/m.bin"); got.status != http.StatusOK || string(got.body) != string(content) {
		t.Fatalf("download after the second collection = %d, %d bytes", got.status, len(got.body))
	}
}

func TestHFGC_PartsOfAnUploadInFlightSurviveACollectionAndTheCompletionStillWorks(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(250, 23)
	up := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, content).Objects[0].Actions["upload"]
	var parts []map[string]any
	for i, c := range [][]byte{content[:100], content[100:200]} {
		r := f.raw(http.MethodPut, up.Header[fmt.Sprintf("%05d", i+1)], "", c)
		f.wantStatus(r, http.StatusOK)
		parts = append(parts, map[string]any{"partNumber": i + 1, "etag": r.header.Get("ETag")})
	}
	f.collect() // two of three parts are in
	r := f.raw(http.MethodPut, up.Header["00003"], "", content[200:])
	f.wantStatus(r, http.StatusOK)
	parts = append(parts, map[string]any{"partNumber": 3, "etag": r.header.Get("ETag")})
	b, _ := json.Marshal(map[string]any{"oid": sha256Hex(content), "parts": parts})
	f.wantStatus(f.raw(http.MethodPost, up.Href, "", b), http.StatusOK)

	f.collect() // the object is staged, the parts' rows are gone
	if !f.blobExists(content) {
		t.Fatal("the completed object was collected while staged")
	}
	f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: content}})))
}

func TestHFGC_AnExpiredStagingIsCollectedWithItsRowsAndTheCommitAsksForAnotherUpload(t *testing.T) {
	f := newFixture(t, fixtureOptions{chunkSize: 100})
	f.createID(writerToken, hostedRepo, "acme/widget")
	single := randomBytes(80, 24)
	f.uploadObject(writerToken, hostedRepo, "acme/widget", single)
	// A multipart upload that never completes leaves part blobs behind.
	multi := randomBytes(250, 25)
	up := f.batch(writerToken, hostedRepo, "acme/widget", []string{"basic", "multipart"}, multi).Objects[0].Actions["upload"]
	f.wantStatus(f.raw(http.MethodPut, up.Header["00001"], "", multi[:100]), http.StatusOK)

	if _, err := f.data.Pool().Exec(t.Context(), `UPDATE hf_staged_blobs SET expires_at = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.data.Pool().Exec(t.Context(), `UPDATE hf_staged_parts SET expires_at = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	res := f.collect()
	if res.Deleted < 2 {
		t.Fatalf("collection = %+v, want the expired blob and part collected", res)
	}
	if f.blobExists(single) || f.blobExists(multi[:100]) {
		t.Error("an expired staged blob or part survived the collection")
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`) + f.count(`SELECT count(*) FROM hf_staged_parts`); n != 0 {
		t.Errorf("%d staging rows remain", n)
	}
	r := f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("s", "", []commitFile{{path: "m.bin", lfs: single}}))
	if r.status != http.StatusBadRequest {
		t.Errorf("a commit of a collected upload = %d %s, want 400", r.status, r.body)
	}
}

func TestHFGC_PurgingExpiredStagingRemovesRowsAndLeavesPlacedBlobsAlone(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	content := randomBytes(120, 26)
	f.uploadObject(writerToken, hostedRepo, "acme/widget", content)
	if _, err := f.data.Pool().Exec(t.Context(), `UPDATE hf_staged_blobs SET expires_at = now() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	n, err := f.reg.PurgeExpiredHFStaging(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("PurgeExpiredHFStaging = %d, %v, want 1", n, err)
	}
	if !f.blobExists(content) {
		t.Error("purging rows removed bytes: only the collector may")
	}
}
