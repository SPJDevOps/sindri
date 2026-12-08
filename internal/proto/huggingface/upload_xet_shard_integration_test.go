//go:build integration

package huggingface

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/proto/huggingface/xet"
)

func casShardPath(repo string, version int) string {
	return "/huggingface/" + repo + "/cas/v" + string(rune('0'+version)) + "/shards"
}

func (f *fixture) postXorb(token, repo string, x testXorb) {
	f.t.Helper()
	f.wantStatus(f.do(token, http.MethodPost, casXorbPath(repo, x.hash().String()), x.raw), http.StatusOK)
}

func (f *fixture) postShard(token, repo string, version int, shard []byte) response {
	f.t.Helper()
	return f.do(token, http.MethodPost, casShardPath(repo, version), shard)
}

// events reads a v2 answer's ndjson.
func events(t *testing.T, r response) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(r.body)), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("event %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

// wantNothingStaged fails if a refused shard left a staged file, a link or a
// lease behind. Staged xorbs are the test's own.
func (f *fixture) wantNothingStaged() {
	f.t.Helper()
	for _, table := range []string{"hf_staged_blobs", "hf_staged_blob_xorbs", "hf_staged_xorb_leases"} {
		if n := f.count("SELECT count(*) FROM " + table); n != 0 {
			f.t.Errorf("%s holds %d rows, want 0", table, n)
		}
	}
}

// shardEnv is a repository with two staged xorbs and a token.
type shardEnv struct {
	f     *fixture
	token string
	a, b  testXorb
}

func newShardEnv(t *testing.T) shardEnv {
	t.Helper()
	return newShardEnvWith(t, fixtureOptions{})
}

func newShardEnvWith(t *testing.T, opts fixtureOptions) shardEnv {
	t.Helper()
	f := newFixture(t, opts)
	f.createID(writerToken, hostedRepo, "acme/widget")
	e := shardEnv{
		f: f, token: f.xetToken(writerToken, hostedRepo),
		a: newTestXorb(t, chunkOf(3000, 1), chunkOf(5000, 2), chunkOf(700, 3)),
		b: newTestXorb(t, chunkOf(4000, 4), chunkOf(1200, 5)),
	}
	f.postXorb(e.token, hostedRepo, e.a)
	f.postXorb(e.token, hostedRepo, e.b)
	return e
}

func (e shardEnv) shard(files ...xet.FileInfo) []byte {
	return writeShard(files, []xet.CASInfo{casInfoOf(e.a), casInfoOf(e.b)})
}

func TestHFXetShard_RebuildsAFileFromTwoXorbsAndACommitPlacesIt(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(map[int]string{1: "V1", 2: "V2"}[version], func(t *testing.T) {
			e := newShardEnv(t)
			f := e.f
			// Repeated and overlapping terms across both xorbs.
			file, content := newTestFile(span{e.a, 0, 3}, span{e.b, 0, 2}, span{e.a, 1, 3}, span{e.b, 1, 2}, span{e.a, 1, 3})
			r := f.wantStatus(f.postShard(e.token, hostedRepo, version, e.shard(file)), http.StatusOK)
			if version == 1 {
				var body map[string]int
				r.json(t, &body)
				if len(body) != 1 || body["result"] != 1 {
					t.Errorf("v1 answer = %s, want {\"result\":1}", r.body)
				}
			} else {
				if got := r.header.Get("Content-Type"); got != "application/x-ndjson" {
					t.Errorf("Content-Type = %q", got)
				}
				if got := r.header.Get("Cache-Control"); got != "no-cache" {
					t.Errorf("Cache-Control = %q", got)
				}
				if got := r.header.Get("X-Accel-Buffering"); got != "no" {
					t.Errorf("X-Accel-Buffering = %q, want no", got)
				}
				ev := events(t, r)
				if len(ev) != 3 || ev[0]["type"] != "validating" || ev[0]["verified"] != 1.0 || ev[0]["total"] != 1.0 ||
					ev[1]["type"] != "committing" || ev[1]["stage"] != "uploading" || ev[2]["type"] != "result" || len(ev[2]) != 1 {
					t.Fatalf("events = %s", r.body)
				}
			}
			if n := f.count("SELECT count(*) FROM hf_staged_xorb_leases"); n != 0 {
				t.Errorf("%d leases remain after the shard", n)
			}
			if n := f.count("SELECT count(*) FROM hf_staged_blobs"); n != 1 {
				t.Errorf("staged blobs = %d, want 1", n)
			}
			if n := f.staged(); n != 2 {
				t.Fatalf("staged xorbs before the commit = %d, want 2", n)
			}
			// The existing commit places it, naming the sha256, and consumes the xorbs.
			body := commitBody("add", "", []commitFile{{path: "model.bin", lfs: content}})
			f.wantCommit(f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", body))
			got := f.get("/huggingface/" + hostedRepo + "/acme/widget/resolve/main/model.bin")
			f.wantStatus(got, http.StatusOK)
			if !bytes.Equal(got.body, content) {
				t.Errorf("downloaded %d bytes, want %d, and they differ", len(got.body), len(content))
			}
			if n := f.staged(); n != 0 {
				t.Errorf("staged xorbs after the commit = %d, want 0", n)
			}
		})
	}
}

func TestHFXetShard_RefusesAShardNamingAXorbItMayNotUse(t *testing.T) {
	tests := []struct {
		name  string
		setup func(e shardEnv, t *testing.T) (token string, x testXorb)
	}{
		{"AnotherActorsXorb", func(e shardEnv, t *testing.T) (string, testXorb) {
			x := newTestXorb(t, chunkOf(900, 11))
			e.f.postXorb(e.f.xetToken(adminToken, hostedRepo), hostedRepo, x)
			return e.token, x
		}},
		{"AnotherRepositorysXorb", func(e shardEnv, t *testing.T) (string, testXorb) {
			e.f.createID(otherToken, otherRepo, "acme/widget")
			x := newTestXorb(t, chunkOf(900, 12))
			e.f.postXorb(e.f.xetToken(otherToken, otherRepo), otherRepo, x)
			return e.token, x
		}},
		{"ExpiredXorb", func(e shardEnv, t *testing.T) (string, testXorb) {
			x := newTestXorb(t, chunkOf(900, 13))
			e.f.postXorb(e.token, hostedRepo, x)
			e.f.exec("UPDATE hf_staged_xorbs SET expires_at = now() - interval '1 minute' WHERE xorb_hash = $1", x.hash().String())
			return e.token, x
		}},
		{"NeverUploadedXorb", func(_ shardEnv, t *testing.T) (string, testXorb) {
			return "", newTestXorb(t, chunkOf(900, 14))
		}},
	}
	for _, version := range []int{1, 2} {
		for _, tc := range tests {
			t.Run(tc.name+map[int]string{1: "V1", 2: "V2"}[version], func(t *testing.T) {
				e := newShardEnv(t)
				token, x := tc.setup(e, t)
				if token == "" {
					token = e.token
				}
				file, _ := newTestFile(span{e.a, 0, 1}, span{x, 0, 1})
				r := e.f.postShard(token, hostedRepo, version, writeShard([]xet.FileInfo{file}, []xet.CASInfo{casInfoOf(x)}))
				if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "a referenced xorb was not uploaded to this repository by this user") ||
					!strings.Contains(string(r.body), "HF_XET_CACHE") {
					t.Fatalf("= %d %s, want 400 naming the xorb", r.status, r.body)
				}
				e.f.wantNothingStaged()
			})
		}
	}
}

func TestHFXetShard_RefusesAShardThatDoesNotVerify(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(f *xet.FileInfo)
	}{
		{"TamperedVerificationHash", func(f *xet.FileInfo) { f.Verification[1][3] ^= 1 }},
		{"TamperedFileHash", func(f *xet.FileInfo) { f.Hash[5] ^= 1 }},
		{"WrongSHA256Extension", func(f *xet.FileInfo) { s := *f.SHA256; s[0] ^= 1; f.SHA256 = &s }},
		{"NoVerificationEntries", func(f *xet.FileInfo) { f.Verification = nil }},
		{"TermPastTheEndOfAXorb", func(f *xet.FileInfo) { f.Terms[1].ChunkEnd = 3 }},
		{"WrongUnpackedBytes", func(f *xet.FileInfo) { f.Terms[0].UnpackedBytes++ }},
	}
	for _, version := range []int{1, 2} {
		for _, tc := range tests {
			t.Run(tc.name+map[int]string{1: "V1", 2: "V2"}[version], func(t *testing.T) {
				e := newShardEnv(t)
				file, _ := newTestFile(span{e.a, 0, 2}, span{e.b, 0, 2})
				tc.mutate(&file)
				r := e.f.postShard(e.token, hostedRepo, version, e.shard(file))
				if version == 1 {
					if r.status != http.StatusBadRequest {
						t.Fatalf("= %d %s, want 400", r.status, r.body)
					}
				} else {
					e.f.wantStatus(r, http.StatusOK)
					ev := events(t, r)
					last := ev[len(ev)-1]
					if last["type"] != "error" || last["retryable"] != false || last["message"] == "" {
						t.Fatalf("events = %s, want a terminal error with retryable false", r.body)
					}
					for _, e := range ev {
						if e["type"] == "result" {
							t.Fatalf("a refused shard answered a result: %s", r.body)
						}
					}
				}
				e.f.wantNothingStaged()
			})
		}
	}
}

func TestHFXetShard_RefusesACASInfoThatContradictsAStagedIndex(t *testing.T) {
	e := newShardEnv(t)
	file, _ := newTestFile(span{e.a, 0, 2})
	bad := casInfoOf(e.a)
	bad.Chunks[1].Hash[0] ^= 1
	r := e.f.postShard(e.token, hostedRepo, 1, writeShard([]xet.FileInfo{file}, []xet.CASInfo{bad, casInfoOf(e.b)}))
	if r.status != http.StatusBadRequest {
		t.Fatalf("= %d %s, want 400", r.status, r.body)
	}
	e.f.wantNothingStaged()
}

func TestHFXetShard_IgnoresACASInfoEntryForAnUnstagedXorb(t *testing.T) {
	e := newShardEnv(t)
	unstaged := newTestXorb(t, chunkOf(500, 21))
	file, _ := newTestFile(span{e.a, 0, 2})
	shard := writeShard([]xet.FileInfo{file}, []xet.CASInfo{casInfoOf(unstaged), casInfoOf(e.a)})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, shard), http.StatusOK)
	if n := e.f.staged(); n != 2 {
		t.Errorf("staged xorbs = %d, want 2: a CAS-info entry must not stage one", n)
	}
}

func TestHFXetShard_ARepeatedShardSucceedsAndSkipsTheRebuild(t *testing.T) {
	e := newShardEnv(t)
	file, _ := newTestFile(span{e.a, 0, 3}, span{e.b, 0, 2})
	shard := e.shard(file)
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, shard), http.StatusOK)
	reads := e.f.blobs.rangeReads()
	if reads != 2 {
		t.Fatalf("the first shard read %d ranges, want 2, one per term", reads)
	}
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 2, shard), http.StatusOK)
	if got := e.f.blobs.rangeReads(); got != reads {
		t.Errorf("the repeat read %d more ranges, want none", got-reads)
	}
	if n := e.f.count("SELECT count(*) FROM hf_staged_blobs"); n != 1 {
		t.Errorf("staged blobs = %d, want 1", n)
	}
	if n := e.f.count("SELECT count(*) FROM hf_staged_xorb_leases"); n != 0 {
		t.Errorf("%d leases remain", n)
	}
}

func TestHFXetShard_ASharedXorbSurvivesUntilItsLastFileIsCommitted(t *testing.T) {
	e := newShardEnv(t)
	f1, c1 := newTestFile(span{e.a, 0, 3}, span{e.b, 0, 1})
	f2, c2 := newTestFile(span{e.b, 0, 2})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(f1, f2)), http.StatusOK)
	e.f.wantCommit(e.f.commitRoute(writerToken, hostedRepo, "acme/widget", "main",
		commitBody("one", "", []commitFile{{path: "one.bin", lfs: c1}})))
	if n := e.f.staged(); n != 1 {
		t.Fatalf("staged xorbs after the first commit = %d, want 1 (the shared one)", n)
	}
	e.f.wantCommit(e.f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", commitBody("two", "", []commitFile{{path: "two.bin", lfs: c2}})))
	if n := e.f.staged(); n != 0 {
		t.Errorf("staged xorbs after the second commit = %d, want 0", n)
	}
}

func TestHFXetShard_AShardWithNoFilesIsANoOp(t *testing.T) {
	e := newShardEnv(t)
	for _, version := range []int{1, 2} {
		r := e.f.wantStatus(e.f.postShard(e.token, hostedRepo, version, e.shard()), http.StatusOK)
		if version == 2 {
			ev := events(t, r)
			if len(ev) == 0 || ev[len(ev)-1]["type"] != "result" {
				t.Errorf("events = %s", r.body)
			}
		}
	}
	e.f.wantNothingStaged()
}

func TestHFXetShard_RefusesABadRequestBeforeAnythingIsLeased(t *testing.T) {
	e := newShardEnv(t)
	file, _ := newTestFile(span{e.a, 0, 2})
	good := e.shard(file)
	path := casShardPath(hostedRepo, 1)
	tests := []struct {
		name   string
		status func() int
		want   int
	}{
		{"MissingContentLength", func() int { return e.f.rawPost(path, e.token, good, "") }, http.StatusBadRequest},
		{"ZeroContentLength", func() int { return e.f.rawPost(path, e.token, nil, "0") }, http.StatusBadRequest},
		{"OversizeContentLength", func() int { return e.f.rawPost(path, e.token, good[:10], "67108865") }, http.StatusBadRequest},
		{"GarbageBody", func() int {
			return e.f.postShard(e.token, hostedRepo, 1, []byte("not a shard at all, but long enough")).status
		}, http.StatusBadRequest},
		{"TruncatedShard", func() int { return e.f.postShard(e.token, hostedRepo, 2, good[:len(good)-60]).status }, http.StatusBadRequest},
		{"WrongMethod", func() int { return e.f.do(e.token, http.MethodGet, path, nil).status }, http.StatusMethodNotAllowed},
		{"NoToken", func() int { return e.f.do("", http.MethodPost, path, good).status }, http.StatusUnauthorized},
		{"OIDCBearerInsteadOfAXetToken", func() int { return e.f.do(writerToken, http.MethodPost, path, good).status }, http.StatusUnauthorized},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.status(); got != tc.want {
				t.Fatalf("= %d, want %d", got, tc.want)
			}
			e.f.wantNothingStaged()
		})
	}
}

func TestHFXetShard_ADeletedRepositoryAnswers404AfterAValidToken(t *testing.T) {
	e := newShardEnv(t)
	file, _ := newTestFile(span{e.a, 0, 2})
	if err := e.f.reg.DeleteRepository(t.Context(), hostedRepo); err != nil {
		t.Fatal(err)
	}
	if r := e.f.postShard(e.token, hostedRepo, 1, e.shard(file)); r.status != http.StatusNotFound {
		t.Fatalf("= %d %s, want 404", r.status, r.body)
	}
}

// stalledPost opens a connection, sends a POST that declares the whole body and
// only the first sent bytes of it, and leaves it there.
func (f *fixture) stalledPost(path, token string, body []byte, sent int) net.Conn {
	f.t.Helper()
	conn, err := (&net.Dialer{}).DialContext(f.t.Context(), "tcp", strings.TrimPrefix(f.ts.URL, "http://"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = conn.Close() })
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", path, token, len(body)); err != nil {
		f.t.Fatal(err)
	}
	if _, err := conn.Write(body[:sent]); err != nil {
		f.t.Fatal(err)
	}
	return conn
}

func statusOn(t *testing.T, conn net.Conn) int {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("reading the answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	return res.StatusCode
}

func TestHFXetShard_ARetryWaitsForTheFirstAttemptsSlotInsteadOfBeingRefused(t *testing.T) {
	e := newShardEnvWith(t, fixtureOptions{bodyStall: time.Second})
	f := e.f
	file, _ := newTestFile(span{e.a, 0, 2})
	shard := e.shard(file)
	stalled := f.stalledPost(casShardPath(hostedRepo, 1), e.token, shard, 40)
	time.Sleep(150 * time.Millisecond) // the slot is taken before the body is read

	// The actor is at its cap of one shard: the retry waits for the slot, which
	// the stalled body frees by being cut off, and then succeeds.
	start := time.Now()
	f.wantStatus(f.postShard(e.token, hostedRepo, 1, shard), http.StatusOK)
	if time.Since(start) < 500*time.Millisecond {
		t.Errorf("the second shard did not wait for the actor's slot")
	}
	if got := statusOn(t, stalled); got != http.StatusRequestTimeout {
		t.Fatalf("stalled shard = %d, want 408", got)
	}
}

func TestHFXetShard_ARetryThatWaitsTooLongForTheActorSlotIs503(t *testing.T) {
	e := newShardEnvWith(t, fixtureOptions{bodyStall: 5 * time.Second, actorWait: 300 * time.Millisecond})
	f := e.f
	file, _ := newTestFile(span{e.a, 0, 2})
	shard := e.shard(file)
	stalled := f.stalledPost(casShardPath(hostedRepo, 1), e.token, shard, 40)
	time.Sleep(150 * time.Millisecond)
	start := time.Now()
	r := f.postShard(e.token, hostedRepo, 1, shard)
	if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "1" || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("second shard = %d %s after %s, want a 503 with Retry-After once the wait ended", r.status, r.body, time.Since(start))
	}
	_ = stalled.Close()
	f.wantNothingStaged()
}

func TestHFXetShard_RefusesAShardOverTheWorkCapsBeforeLeasingAnything(t *testing.T) {
	tests := []struct {
		name string
		opts fixtureOptions
	}{
		{"MoreTermXorbsThanTheCap", fixtureOptions{maxXorbs: 1}},
		// Xorb a holds 3 chunks and b 2.
		{"MoreIndexChunksThanTheCap", fixtureOptions{maxIndexChunks: 4}},
	}
	for _, tc := range tests {
		for _, version := range []int{1, 2} {
			t.Run(tc.name+map[int]string{1: "V1", 2: "V2"}[version], func(t *testing.T) {
				e := newShardEnvWith(t, tc.opts)
				file, _ := newTestFile(span{e.a, 0, 3}, span{e.b, 0, 2})
				r := e.f.postShard(e.token, hostedRepo, version, e.shard(file))
				if r.status != http.StatusRequestEntityTooLarge {
					t.Fatalf("= %d %s, want 413 before the stream starts", r.status, r.body)
				}
				e.f.wantNothingStaged()
				if n := e.f.count("SELECT count(*) FROM hf_staged_xorb_leases"); n != 0 {
					t.Errorf("%d leases written", n)
				}
			})
		}
	}
}

func TestHFXetShard_LeasesOnlyTheXorbsItsTermsName(t *testing.T) {
	e := newShardEnv(t)
	// Xorb b is named by CAS info only. It must not be leased, and so not read.
	e.f.exec(`UPDATE hf_staged_xorbs SET expires_at = now() + interval '1 minute' WHERE xorb_hash = $1`, e.b.hash().String())
	file, _ := newTestFile(span{e.a, 0, 2})
	shard := e.shard(file)
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, shard), http.StatusOK)
	if n := e.f.count("SELECT count(*) FROM hf_staged_blob_xorbs"); n != 1 {
		t.Errorf("links = %d, want 1: only xorb a is a term xorb", n)
	}
	// A lease lifts the expiry of the rows it covers; xorb b was never leased.
	if n := e.f.count(`SELECT count(*) FROM hf_staged_xorbs WHERE xorb_hash = $1 AND expires_at < now() + interval '1 hour'`, e.b.hash().String()); n != 1 {
		t.Errorf("xorb b, named only by CAS info, was leased")
	}
}

func TestHFXetShard_AFullGlobalSetMakesAnotherActorWaitForAStalledBody(t *testing.T) {
	e := newShardEnvWith(t, fixtureOptions{bodyStall: time.Second, shardSlots: 1})
	f := e.f
	admin := f.xetToken(adminToken, hostedRepo)
	f.postXorb(admin, hostedRepo, e.a)
	f.postXorb(admin, hostedRepo, e.b)
	file, _ := newTestFile(span{e.a, 0, 2})
	shard := e.shard(file)
	stalled := f.stalledPost(casShardPath(hostedRepo, 1), e.token, shard, 40)
	time.Sleep(150 * time.Millisecond)
	start := time.Now()
	f.wantStatus(f.postShard(admin, hostedRepo, 1, shard), http.StatusOK)
	if time.Since(start) < 500*time.Millisecond {
		t.Errorf("another actor's shard did not wait for the one global slot")
	}
	if got := statusOn(t, stalled); got != http.StatusRequestTimeout {
		t.Errorf("stalled shard = %d, want 408", got)
	}
}

func TestHFXetXorb_AStalledBodyIs408AndTheActorCapIs503(t *testing.T) {
	e := newShardEnvWith(t, fixtureOptions{bodyStall: time.Second})
	f := e.f
	x := newTestXorb(t, chunkOf(5000, 31))
	path := casXorbPath(hostedRepo, x.hash().String())
	var stalled []net.Conn
	for range 4 {
		stalled = append(stalled, f.stalledPost(path, e.token, x.raw, 20))
	}
	time.Sleep(150 * time.Millisecond)
	if r := f.do(e.token, http.MethodPost, path, x.raw); r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") != "1" {
		t.Fatalf("fifth xorb = %d %s, want 503 with Retry-After", r.status, r.body)
	}
	for i, c := range stalled {
		if got := statusOn(t, c); got != http.StatusRequestTimeout {
			t.Errorf("stalled xorb %d = %d, want 408", i, got)
		}
	}
	if n := f.staged(); n != 2 {
		t.Errorf("staged xorbs = %d, want the 2 from setup", n)
	}
	f.wantStatus(f.do(e.token, http.MethodPost, path, x.raw), http.StatusOK)
}

func TestHFXetShard_RefusesAShardOverTheChunkStepBudget(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(map[int]string{1: "V1", 2: "V2"}[version], func(t *testing.T) {
			e := newShardEnvWith(t, fixtureOptions{chunkBudget: 5})
			// Repeated terms: 3 chunk steps in each of two files, 6 over a budget of 5.
			f1, _ := newTestFile(span{e.a, 0, 3})
			f2, _ := newTestFile(span{e.b, 0, 2}, span{e.b, 0, 1})
			r := e.f.postShard(e.token, hostedRepo, version, e.shard(f1, f2))
			if version == 1 {
				if r.status != http.StatusRequestEntityTooLarge {
					t.Fatalf("= %d %s, want 413", r.status, r.body)
				}
			} else {
				e.f.wantStatus(r, http.StatusOK)
				ev := events(t, r)
				if last := ev[len(ev)-1]; last["type"] != "error" || last["retryable"] != false {
					t.Fatalf("events = %s, want a terminal non-retryable error", r.body)
				}
			}
			e.f.wantNothingStaged()
		})
	}
}

// Verification covers every file before any is rebuilt, so a file that fails it
// leaves its neighbours unstaged. A file that fails during the rebuild (a wrong
// sha256) leaves the files rebuilt before it staged: they are verified, scoped
// to the actor and expire on their own, and the client's retry skips them.
func TestHFXetShard_ARefusedFileDecidesWhatHappensToItsNeighbours(t *testing.T) {
	t.Run("FailingVerificationStagesNoFile", func(t *testing.T) {
		e := newShardEnv(t)
		f1, _ := newTestFile(span{e.a, 0, 2})
		f2, _ := newTestFile(span{e.b, 0, 2})
		f2.Hash[0] ^= 1
		e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(f1, f2)), http.StatusBadRequest)
		e.f.wantNothingStaged()
		if n := e.f.staged(); n != 2 {
			t.Errorf("staged xorbs = %d, want 2: a refused shard consumes none", n)
		}
	})
	t.Run("FailingTheRebuildKeepsTheFilesBeforeItAndARetrySkipsThem", func(t *testing.T) {
		e := newShardEnv(t)
		f1, _ := newTestFile(span{e.a, 0, 2})
		f2, _ := newTestFile(span{e.b, 0, 2})
		bad := f2
		s := *f2.SHA256
		s[0] ^= 1
		bad.SHA256 = &s
		e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(f1, bad)), http.StatusBadRequest)
		if n := e.f.count("SELECT count(*) FROM hf_staged_blobs"); n != 1 {
			t.Fatalf("staged blobs = %d, want 1 (the file before the refused one)", n)
		}
		if n := e.f.count("SELECT count(*) FROM hf_staged_xorb_leases"); n != 0 {
			t.Errorf("%d leases remain", n)
		}
		reads := e.f.blobs.rangeReads()
		e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(f1, f2)), http.StatusOK)
		if n := e.f.count("SELECT count(*) FROM hf_staged_blobs"); n != 2 {
			t.Errorf("staged blobs after the retry = %d, want 2", n)
		}
		if got := e.f.blobs.rangeReads() - reads; got != 1 {
			t.Errorf("the retry read %d ranges, want only the second file's 1 term", got)
		}
	})
}

// consumed uploads and commits two files, one from xorb a and one from xorb b,
// so the commits consume both and the repository keeps what it knows of them.
// It returns the placed contents.
func (e shardEnv) consumed() (fromA, fromB []byte) {
	e.f.t.Helper()
	files := []struct {
		path string
		sp   span
	}{{"a.bin", span{e.a, 0, 3}}, {"b.bin", span{e.b, 0, 2}}}
	var contents [][]byte
	for _, fl := range files {
		file, content := newTestFile(fl.sp)
		e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(file)), http.StatusOK)
		body := commitBody("add", "", []commitFile{{path: fl.path, lfs: content}})
		e.f.wantCommit(e.f.commitRoute(writerToken, hostedRepo, "acme/widget", "main", body))
		contents = append(contents, content)
	}
	if n := e.f.staged(); n != 0 {
		e.f.t.Fatalf("staged xorbs after the commits = %d, want 0", n)
	}
	return contents[0], contents[1]
}

// reuse is a shard of a file that reuses what consumed placed, as a client does
// from its local xorb cache, plus a new xorb z for the rest.
func (e shardEnv) reuse(t *testing.T, token string, version int, withNew bool) (response, []byte) {
	t.Helper()
	spans := []span{{e.a, 1, 3}, {e.b, 0, 1}, {e.a, 0, 2}}
	xorbs := []xet.CASInfo{casInfoOf(e.a), casInfoOf(e.b)}
	if withNew {
		z := newTestXorb(t, chunkOf(900, 6), chunkOf(400, 7))
		e.f.postXorb(token, hostedRepo, z)
		spans = append(spans, span{z, 0, 2}, span{e.b, 1, 2})
		xorbs = append(xorbs, casInfoOf(z))
	}
	file, content := newTestFile(spans...)
	return e.f.postShard(token, hostedRepo, version, writeShard([]xet.FileInfo{file}, xorbs)), content
}

func (e shardEnv) wantReuseCommits(t *testing.T, token string, content []byte, path string) {
	t.Helper()
	body := commitBody("add", "", []commitFile{{path: path, lfs: content}})
	e.f.wantCommit(e.f.commitRoute(token, hostedRepo, "acme/widget", "main", body))
	got := e.f.get("/huggingface/" + hostedRepo + "/acme/widget/resolve/main/" + path)
	e.f.wantStatus(got, http.StatusOK)
	if !bytes.Equal(got.body, content) {
		t.Errorf("downloaded %d bytes, want %d, and they differ", len(got.body), len(content))
	}
}

func TestHFXetShard_ASecondUploadReusesXorbsAnEarlierCommitConsumed(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, withNew := range []bool{false, true} {
			name := map[int]string{1: "V1", 2: "V2"}[version] + map[bool]string{false: "KnownOnly", true: "WithANewXorb"}[withNew]
			t.Run(name, func(t *testing.T) {
				e := newShardEnv(t)
				e.consumed()
				r, content := e.reuse(t, e.token, version, withNew)
				e.f.wantStatus(r, http.StatusOK)
				if version == 2 {
					ev := events(t, r)
					if last := ev[len(ev)-1]; last["type"] != "result" {
						t.Fatalf("events = %s", r.body)
					}
				}
				// The reuse recorded where its terms landed, so a third upload can
				// reuse them in turn.
				e.wantReuseCommits(t, writerToken, content, "reused.bin")
			})
		}
	}
}

func TestHFXetShard_AnotherActorInTheSameRepositoryReusesTheSameXorbs(t *testing.T) {
	e := newShardEnv(t)
	e.consumed()
	token := e.f.xetToken(adminToken, hostedRepo)
	r, content := e.reuse(t, token, 1, true)
	e.f.wantStatus(r, http.StatusOK)
	e.wantReuseCommits(t, adminToken, content, "reused.bin")
}

func TestHFXetShard_AnotherRepositoryCannotReuseXorbsPlacedElsewhere(t *testing.T) {
	e := newShardEnv(t)
	e.consumed()
	e.f.createID(otherToken, otherRepo, "acme/widget")
	token := e.f.xetToken(otherToken, otherRepo)
	file, _ := newTestFile(span{e.a, 0, 3})
	r := e.f.do(token, http.MethodPost, casShardPath(otherRepo, 1), e.shard(file))
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "HF_XET_CACHE") {
		t.Fatalf("a shard naming another repository's xorb = %d %s, want 400 with the cache hint", r.status, r.body)
	}
	e.f.wantNothingStaged()
}

func TestHFXetShard_RefusesAKnownXorbOnceItsFilesAreNoLongerPlaced(t *testing.T) {
	e := newShardEnv(t)
	fromA, _ := e.consumed()
	// A xorb is known through a file placed here. Take a.bin out of the
	// repository and what the repository knew of xorb a goes with it.
	sum := sha256.Sum256(fromA)
	e.f.exec(`DELETE FROM files WHERE blob_digest = $1`, "sha256:"+hex.EncodeToString(sum[:]))
	file, _ := newTestFile(span{e.a, 0, 3})
	r := e.f.postShard(e.token, hostedRepo, 1, e.shard(file))
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "HF_XET_CACHE") {
		t.Fatalf("a shard naming an unplaced xorb = %d %s, want 400 with the cache hint", r.status, r.body)
	}
	e.f.wantNothingStaged()
}

func TestHFXetShard_RefusesATermNoPlacedRangeHolds(t *testing.T) {
	e := newShardEnv(t)
	e.consumed()
	// Only a's chunks 0-2 were placed (a.bin used them all); narrow the range
	// to chunk 0 and a term over chunk 1 has nothing to be read from.
	e.f.exec(`UPDATE hf_xorb_ranges SET chunk_end = 1 WHERE xorb_hash = $1`, e.a.hash().String())
	file, _ := newTestFile(span{e.a, 0, 2})
	r := e.f.postShard(e.token, hostedRepo, 1, e.shard(file))
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "HF_XET_CACHE") {
		t.Fatalf("a shard over uncovered chunks = %d %s, want 400 with the cache hint", r.status, r.body)
	}
	e.f.wantNothingStaged()
}

func TestHFXetShard_KnowledgeThatDisagreesWithPlacedBytesIsA500AndStagesNothing(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(map[int]string{1: "V1", 2: "V2"}[version], func(t *testing.T) {
			e := newShardEnv(t)
			e.consumed()
			// Shift a's range 700 bytes into its 8700-byte file: the read stays inside
			// the file and returns the wrong bytes, which fail at the hash.
			e.f.exec(`UPDATE hf_xorb_ranges SET file_offset = 700 WHERE xorb_hash = $1`, e.a.hash().String())
			file, _ := newTestFile(span{e.a, 0, 2})
			r := e.f.postShard(e.token, hostedRepo, version, e.shard(file))
			if version == 1 {
				if r.status != http.StatusInternalServerError {
					t.Fatalf("= %d %s, want 500", r.status, r.body)
				}
			} else {
				ev := events(t, r)
				last := ev[len(ev)-1]
				if last["type"] != "error" || last["retryable"] != true {
					t.Fatalf("events = %s, want a retryable error", r.body)
				}
			}
			e.f.wantNothingStaged()
		})
	}
}

func TestHFXetShard_TheWorkCapsCountKnownXorbs(t *testing.T) {
	tests := []struct {
		name string
		opts fixtureOptions
	}{
		{"MoreTermXorbsThanTheCap", fixtureOptions{maxXorbs: 1}},
		// Xorb a holds 3 chunks and b 2; each is staged alone, within the cap.
		{"MoreIndexChunksThanTheCap", fixtureOptions{maxIndexChunks: 4}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newShardEnvWith(t, tc.opts)
			e.consumed()
			file, _ := newTestFile(span{e.a, 0, 3}, span{e.b, 0, 2})
			r := e.f.postShard(e.token, hostedRepo, 1, e.shard(file))
			if r.status != http.StatusRequestEntityTooLarge {
				t.Fatalf("= %d %s, want 413 before anything is read", r.status, r.body)
			}
			e.f.wantNothingStaged()
		})
	}
}

func TestHFXetShard_ARetrySkipRecordsNoRangesForTermsTheStagedBytesWereNeverCheckedAgainst(t *testing.T) {
	e := newShardEnv(t)
	// File one is staged by a real rebuild: its ranges are recorded.
	one, _ := newTestFile(span{e.a, 0, 1}, span{e.b, 0, 1})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(one)), http.StatusOK)
	before := e.f.count("SELECT count(*) FROM hf_staged_blob_ranges")
	if before != 2 {
		t.Fatalf("ranges after the rebuild = %d, want 2", before)
	}
	// File two has other terms of the same size and claims file one's sha256, so
	// the shard takes the retry-skip path: nothing it says about its terms was
	// checked against the staged bytes, so none of it may be recorded.
	two, _ := newTestFile(span{e.b, 0, 1}, span{e.a, 0, 1})
	two.SHA256 = one.SHA256
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, e.shard(two)), http.StatusOK)
	if n := e.f.count("SELECT count(*) FROM hf_staged_blob_ranges"); n != before {
		t.Errorf("ranges after the skip = %d, want the %d the rebuild recorded", n, before)
	}
	if n := e.f.count("SELECT count(*) FROM hf_staged_blobs"); n != 1 {
		t.Errorf("staged blobs = %d, want 1: the skip stages nothing", n)
	}
}

func TestHFXetShard_AThirdUploadReusesATermOnlyTheSecondFileHolds(t *testing.T) {
	e := newShardEnv(t)
	e.consumed()
	if n := e.f.count("SELECT count(*) FROM hf_xorb_ranges"); n != 2 {
		t.Fatalf("ranges after the first commits = %d, want 2", n)
	}
	r, content := e.reuse(t, e.token, 1, true)
	e.f.wantStatus(r, http.StatusOK)
	e.wantReuseCommits(t, writerToken, content, "second.bin")
	// Every term of the second file is knowledge, the ones inside ranges already
	// placed too: deleting the older file must not lose them.
	z := newTestXorb(t, chunkOf(900, 6), chunkOf(400, 7))
	sum := sha256.Sum256(content)
	if n := e.f.count("SELECT count(*) FROM hf_xorb_ranges"); n != 7 {
		t.Fatalf("ranges after the reuse commit = %d, want 2 + the 5 terms of the second file", n)
	}
	if n := e.f.count(`SELECT count(*) FROM hf_xorb_ranges WHERE xorb_hash = $1 AND chunk_start = 0 AND chunk_end = 2 AND file_offset = 17700 AND blob_digest = $2`,
		z.hash().String(), "sha256:"+hex.EncodeToString(sum[:])); n != 1 {
		t.Fatalf("no range for z at offset 17700 of the second file")
	}
	// A third file names z's second chunk, which only the second file holds.
	third, thirdContent := newTestFile(span{z, 1, 2}, span{e.a, 2, 3})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, writeShard([]xet.FileInfo{third}, []xet.CASInfo{casInfoOf(z), casInfoOf(e.a)})), http.StatusOK)
	e.wantReuseCommits(t, writerToken, thirdContent, "third.bin")
}

// chunkedXorb is a xorb of n distinct chunks of 50 + i bytes, and the offset of
// each chunk in a file that holds them all in order.
func chunkedXorb(t *testing.T, n int) (testXorb, []int64) {
	t.Helper()
	chunks := make([][]byte, n)
	offsets := make([]int64, n)
	var off int64
	for i := range chunks {
		chunks[i] = chunkOf(50+i, byte(100+i))
		offsets[i] = off
		off += int64(len(chunks[i]))
	}
	return newTestXorb(t, chunks...), offsets
}

func TestHFXetShard_AXorbWithMoreThanSixteenDisjointPlacedRangesStillServesATermOverAllOfThem(t *testing.T) {
	e := newShardEnv(t)
	const n = 24
	w, offsets := chunkedXorb(t, n)
	e.f.postXorb(e.token, hostedRepo, w)
	file, content := newTestFile(span{w, 0, n})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, writeShard([]xet.FileInfo{file}, []xet.CASInfo{casInfoOf(w)})), http.StatusOK)
	e.f.wantCommit(e.f.commitRoute(writerToken, hostedRepo, "acme/widget", "main",
		commitBody("add", "", []commitFile{{path: "w.bin", lfs: content}})))
	// Sparse edits leave one xorb as many short ranges: split the one range
	// into a range per chunk, all in the same placed file.
	sum := sha256.Sum256(content)
	blob := "sha256:" + hex.EncodeToString(sum[:])
	e.f.exec(`DELETE FROM hf_xorb_ranges WHERE xorb_hash = $1`, w.hash().String())
	for i := range n {
		e.f.exec(`INSERT INTO hf_xorb_ranges (repo_id, xorb_hash, chunk_start, chunk_end, blob_digest, file_offset)
			SELECT id, $1, $2::int, $2::int + 1, $3, $4 FROM repositories WHERE name = $5`, w.hash().String(), i, blob, offsets[i], hostedRepo)
	}
	again, againContent := newTestFile(span{w, 0, n})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, writeShard([]xet.FileInfo{again}, []xet.CASInfo{casInfoOf(w)})), http.StatusOK)
	e.wantReuseCommits(t, writerToken, againContent, "again.bin")
}

func TestHFXetShard_ATermSpanningChunksTwoDifferentFilesPlacedIsRebuilt(t *testing.T) {
	e := newShardEnv(t)
	c, _ := chunkedXorb(t, 6)
	e.f.postXorb(e.token, hostedRepo, c)
	lo, loContent := newTestFile(span{c, 0, 3})
	hi, hiContent := newTestFile(span{c, 3, 6})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, writeShard([]xet.FileInfo{lo, hi}, []xet.CASInfo{casInfoOf(c)})), http.StatusOK)
	e.f.wantCommit(e.f.commitRoute(writerToken, hostedRepo, "acme/widget", "main",
		commitBody("add", "", []commitFile{{path: "lo.bin", lfs: loContent}, {path: "hi.bin", lfs: hiContent}})))
	if n := e.f.count("SELECT count(DISTINCT blob_digest) FROM hf_xorb_ranges WHERE xorb_hash = $1", c.hash().String()); n != 2 {
		t.Fatalf("ranges of c come from %d files, want 2", n)
	}
	// One term over chunks 1..5: the first file holds 1-2, the second 3-4.
	mid, midContent := newTestFile(span{c, 1, 5})
	e.f.wantStatus(e.f.postShard(e.token, hostedRepo, 1, writeShard([]xet.FileInfo{mid}, []xet.CASInfo{casInfoOf(c)})), http.StatusOK)
	e.wantReuseCommits(t, writerToken, midContent, "mid.bin")
}

func TestHFXetShard_AnotherRepoIDInTheSameRepositoryReusesTheKnowledge(t *testing.T) {
	e := newShardEnv(t)
	e.consumed()
	e.f.createID(writerToken, hostedRepo, "acme/other")
	r, content := e.reuse(t, e.token, 1, true)
	e.f.wantStatus(r, http.StatusOK)
	body := commitBody("add", "", []commitFile{{path: "reused.bin", lfs: content}})
	e.f.wantCommit(e.f.commitRoute(writerToken, hostedRepo, "acme/other", "main", body))
	got := e.f.get("/huggingface/" + hostedRepo + "/acme/other/resolve/main/reused.bin")
	e.f.wantStatus(got, http.StatusOK)
	if !bytes.Equal(got.body, content) {
		t.Errorf("downloaded %d bytes, want %d, and they differ", len(got.body), len(content))
	}
}

// The query is not counted: the status alone shows the shard was refused, and
// the registry tests show the query itself returns nothing beyond a kept list.
func TestHFXetShard_ATermPastTheKeptChunkListIsRefusedBeforeAnyRangeIsRead(t *testing.T) {
	e := newShardEnv(t)
	e.consumed()
	file, _ := newTestFile(span{e.a, 0, 3})
	file.Terms[0].ChunkEnd = 1 << 30
	r := e.f.postShard(e.token, hostedRepo, 1, e.shard(file))
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "HF_XET_CACHE") {
		t.Fatalf("a term past the list = %d %s, want 400 with the cache hint", r.status, r.body)
	}
	e.f.wantNothingStaged()
}

func TestHFXetShard_MoreDistinctKnownTermsThanTheCapIsRefused(t *testing.T) {
	e := newShardEnvWith(t, fixtureOptions{maxKnownTerms: 2})
	e.consumed()
	file, _ := newTestFile(span{e.a, 0, 1}, span{e.a, 1, 2}, span{e.a, 2, 3})
	r := e.f.postShard(e.token, hostedRepo, 1, e.shard(file))
	if r.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("= %d %s, want 413", r.status, r.body)
	}
	e.f.wantNothingStaged()
}
