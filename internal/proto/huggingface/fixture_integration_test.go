//go:build integration

package huggingface

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/api"
	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/proto/oci"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
	"github.com/spj/sindri/internal/resolve"
	"github.com/spj/sindri/internal/server"
	"github.com/spj/sindri/internal/storage"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/testsupport"
)

const (
	hostedRepo  = "hf-hosted"
	proxyRepo   = "hf-proxy"
	virtualRepo = "hf-virtual"

	adminToken    = "admin"
	readerToken   = "reader"
	outsiderToken = "outsider"
	// writerToken may write hostedRepo and read nothing else; otherToken writes
	// otherRepo, which is another tenant's.
	writerToken = "writer"
	otherToken  = "other"
	otherRepo   = "hf-tenant-b"

	// hubToken is the credential the proxy sends to the stub Hub.
	hubToken = "hub-secret-token"
)

// tokenPrincipals answers with the principal named by the Bearer token.
type tokenPrincipals map[string]auth.Principal

func (p tokenPrincipals) Authenticate(_ context.Context, r *http.Request) (auth.Principal, error) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	principal, ok := p[token]
	if !ok {
		return auth.Principal{}, errors.New("unknown test token")
	}
	return principal, nil
}

type fixture struct {
	t     *testing.T
	ts    *httptest.Server
	reg   *registry.Registry
	data  *db.DB
	cas   *cas.Store
	lc    *lifecycle.Service
	ev    *evidence.Service
	blobs *countingStore
	hub   *hubStub
	now   func() time.Time
	// clock is moved by a test to cross a cache TTL.
	clock *fakeClock
}

type fakeClock struct {
	mu    sync.Mutex
	t     time.Time
	calls int
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.t
}

// Calls is how many times the clock has been read, which is how a test knows a
// request has reached the code that checks a URL's expiry.
func (c *fakeClock) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixtureOptions struct {
	// redirects replaces the production redirect rule, which would refuse the
	// stub CDN (a loopback address that is not huggingface.co).
	redirects remote.HFRedirectPolicy
	// tracer sees every query on the database, for tests that count them.
	tracer pgx.QueryTracer
	// followerWait is how long a follower waits for another request's fill.
	followerWait time.Duration
	// chunkSize is the part size of a multipart upload.
	chunkSize int64
	// blobs replaces the in-memory store, for the tests that need a real backend.
	blobs storage.BlobStore
	// logs, when set, receives everything the server and the adapter log.
	logs io.Writer
	// noPublicURL leaves publicUrl unset.
	noPublicURL bool
	// bodyStall, minBodyRate, chunkBudget, xorbSlots and shardSlots replace the
	// CAS upload bounds (Options).
	bodyStall   time.Duration
	minBodyRate int64
	chunkBudget int64
	xorbSlots   int
	shardSlots  int
	// actorWait, maxXorbs and maxIndexChunks replace the actor slot wait and the
	// shard's work caps.
	actorWait      time.Duration
	maxXorbs       int
	maxIndexChunks int64
	maxKnownTerms  int
	// stallFloor and stallWindow replace a fill's stall rule, so a test can stall
	// an upstream in a fraction of a second.
	stallFloor  int64
	stallWindow time.Duration
}

// countingStore counts the whole-blob reads of a store, by digest.
type countingStore struct {
	storage.BlobStore
	mu     sync.Mutex
	gets   map[string]int
	ranges int
}

// GetRange counts the bounded reads of a rebuild.
func (s *countingStore) GetRange(ctx context.Context, d model.Digest, off, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	s.ranges++
	s.mu.Unlock()
	return s.BlobStore.GetRange(ctx, d, off, length)
}

func (s *countingStore) rangeReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ranges
}

func (s *countingStore) Get(ctx context.Context, d model.Digest) (io.ReadCloser, error) {
	s.mu.Lock()
	s.gets[d.String()]++
	s.mu.Unlock()
	return s.BlobStore.Get(ctx, d)
}

func (s *countingStore) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.gets {
		n += c
	}
	return n
}

// allowCDN lets a download be redirected to the stub CDN, whatever its host.
func allowCDN(h *hubStub) remote.HFRedirectPolicy {
	return func(upstream, target *url.URL) bool {
		return target.Host == upstream.Host || target.Host == h.cdnHost()
	}
}

func newFixture(t *testing.T, opts fixtureOptions) *fixture {
	t.Helper()
	hub := newHubStub(t)
	if opts.redirects == nil {
		opts.redirects = allowCDN(hub)
	}
	var database *db.DB
	if opts.tracer != nil {
		database = testsupport.MigratedDBTraced(t, opts.tracer)
	} else {
		database = testsupport.MigratedDB(t)
	}
	var backend storage.BlobStore = memstore.New()
	if opts.blobs != nil {
		backend = opts.blobs
	}
	blobs := &countingStore{BlobStore: backend, gets: map[string]int{}}
	store := cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, "memory")))
	reg := registry.New(database, store, "memory")
	clock := &fakeClock{t: time.Now()}
	remoteLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if opts.logs != nil {
		remoteLogger = slog.New(slog.NewTextHandler(opts.logs, nil))
	}
	rem := remote.New(remote.Options{
		Registry:    reg,
		Logger:      remoteLogger,
		Credentials: remote.StaticCredentials{"hub-cred": {Token: hubToken}},
		HFRedirects: opts.redirects,
		Now:         clock.Now,
		Timeout:     10 * time.Second,

		HFFollowerWait:     opts.followerWait,
		HFStallFloor:       opts.stallFloor,
		HFStallWindow:      opts.stallWindow,
		HFReconnectBackoff: time.Millisecond,
	})
	resolver := resolve.New(reg, rem)
	lc := lifecycle.New(database)
	ev := evidence.New(database, store, "memory")
	principals := tokenPrincipals{
		adminToken:    {Subject: "bootstrap", Kind: auth.KindBootstrap, Admin: true},
		readerToken:   {Subject: "token:reader", Kind: auth.KindMachine, Token: &auth.TokenScope{Repository: hostedRepo, Role: auth.RoleRead}},
		outsiderToken: {Subject: "token:outsider", Kind: auth.KindMachine, Token: &auth.TokenScope{Repository: "elsewhere", Role: auth.RoleWrite}},
		writerToken:   {Subject: "token:writer", Kind: auth.KindMachine, Token: &auth.TokenScope{Repository: hostedRepo, Role: auth.RoleWrite}},
		otherToken:    {Subject: "token:other", Kind: auth.KindMachine, Token: &auth.TokenScope{Repository: otherRepo, Role: auth.RoleWrite}},
	}
	// The server's address is known before it starts, so the handler can be given
	// the publicUrl a deployment sets.
	ts := httptest.NewUnstartedServer(nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if opts.logs != nil {
		logger = slog.New(slog.NewTextHandler(opts.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	publicURL := "http://" + ts.Listener.Addr().String()
	if opts.noPublicURL {
		publicURL = ""
	}
	srv, err := server.New(server.Options{
		Address:  "127.0.0.1:0",
		Database: database,
		Blobs:    blobs,
		HuggingFace: Handler(Options{
			Resolver: resolver, Auth: principals, PublicURL: publicURL,
			Now: clock.Now, ChunkSize: opts.chunkSize,
			bodyStall: opts.bodyStall, minBodyRate: opts.minBodyRate, chunkBudget: opts.chunkBudget, xorbSlots: opts.xorbSlots, shardSlots: opts.shardSlots,
			actorWait: opts.actorWait, maxXorbs: opts.maxXorbs, maxIndexChunks: opts.maxIndexChunks, maxKnownTerms: opts.maxKnownTerms, Logger: logger, RequestID: server.RequestIDFromContext,
		}),
		OCI: oci.Handler(oci.Options{Resolver: resolver, CAS: store, Auth: principals}),
		API: api.Handler(api.Options{
			Registry: reg, Auth: principals, Lifecycle: lc, Evidence: ev,
		}),
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts.Config.Handler = srv.Handler()
	ts.Start()
	t.Cleanup(ts.Close)
	t.Cleanup(rem.Drain)

	f := &fixture{t: t, ts: ts, reg: reg, data: database, cas: store, lc: lc, ev: ev, blobs: blobs, hub: hub, clock: clock, now: clock.Now}
	f.create(registry.CreateRepositoryParams{Name: hostedRepo, Type: model.RepoTypeHosted})
	f.create(registry.CreateRepositoryParams{Name: otherRepo, Type: model.RepoTypeHosted})
	f.create(registry.CreateRepositoryParams{
		Name: proxyRepo, Type: model.RepoTypeProxy, UpstreamURL: hub.hub.URL, CredentialsRef: "hub-cred",
		TTLSeconds: 3600, NegativeTTL: 300,
	})
	f.create(registry.CreateRepositoryParams{Name: virtualRepo, Type: model.RepoTypeVirtual, Members: []string{hostedRepo, proxyRepo}})
	return f
}

func (f *fixture) create(p registry.CreateRepositoryParams) {
	f.t.Helper()
	p.Protocol = model.ProtocolHuggingFace
	if _, err := f.reg.CreateRepository(f.t.Context(), p); err != nil {
		f.t.Fatalf("CreateRepository %s: %v", p.Name, err)
	}
}

// response is what a request answered, read whole.
type response struct {
	status int
	body   []byte
	header http.Header
	// err is a failure reading the body, which is how a cut connection shows.
	err error
}

func (f *fixture) do(token, method, path string, body []byte, headers ...string) response {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.ts.URL+path, bytes.NewReader(body))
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
		f.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	got, rerr := io.ReadAll(res.Body)
	return response{status: res.StatusCode, body: got, header: res.Header, err: rerr}
}

func (f *fixture) get(path string, headers ...string) response {
	f.t.Helper()
	return f.do(adminToken, http.MethodGet, path, nil, headers...)
}

// wantStatus fails unless the response has status, and returns it.
func (f *fixture) wantStatus(r response, status int) response {
	f.t.Helper()
	if r.status != status {
		f.t.Fatalf("status = %d %s, want %d", r.status, r.body, status)
	}
	return r
}

func (r response) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decoding %s: %v", r.body, err)
	}
}

// commit creates a commit in a hosted repository, as seeding does.
func (f *fixture) commit(repo, id string, files map[string]string, lfs ...string) registry.CommitHFResult {
	f.t.Helper()
	isLFS := map[string]bool{}
	for _, p := range lfs {
		isLFS[p] = true
	}
	var puts []registry.HFPut
	for path, body := range files {
		puts = append(puts, registry.HFPut{Path: path, Body: strings.NewReader(body), Size: int64(len(body)), LFS: isLFS[path]})
	}
	res, err := f.reg.CommitHF(f.t.Context(), registry.CommitHFParams{
		Repo: repo, Kind: model.HFModels, ID: id, Put: puts, Actor: "seed", Message: "seed",
	})
	if err != nil {
		f.t.Fatalf("CommitHF: %v", err)
	}
	return res
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.data.Pool().QueryRow(f.t.Context(), sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// ---- the stub Hub ----

type hubFile struct {
	path string
	body []byte
	lfs  bool
}

type hubRepo struct {
	kind    model.HFKind
	id      string
	commit  string
	files   []hubFile
	gated   string // "" is false
	private bool
	// status makes every API call about the repo answer this, with no error code.
	status   int
	disabled bool
}

// hubStub plays huggingface.co: the API, root-relative 307s for files in git,
// and a 302 to a separate CDN host for LFS files, which is how the real Hub
// answers (ADR 37).
type hubStub struct {
	t   *testing.T
	hub *httptest.Server
	cdn *httptest.Server

	mu    sync.Mutex
	repos map[string]*hubRepo
	hits  map[string]int
	auth  map[string][]string // host label, "hub" or "cdn", to the Authorization values seen
	// ranges records the Range header of CDN requests.
	ranges    []string
	cdnServed int

	// corrupt names a file path the CDN serves with its first byte changed.
	corrupt string
	// cut names a file path the CDN serves half of and then drops, every time.
	cut string
	// cutFirst is cut for the first CDN answer only.
	cutFirst string
	// slowFirst, when positive, makes the first CDN answer send that many bytes
	// and then trickle, as the Hub's CDN did in SIN-139.
	slowFirst int
	// ignoreRange makes the CDN answer 200 with the whole file whatever Range says.
	ignoreRange bool
	// delay slows every CDN answer, so concurrent requests overlap.
	delay time.Duration
	// delayFirst slows only the first CDN answer, so a slow leader can be
	// overtaken by a follower that goes upstream itself.
	delayFirst time.Duration
	// badCommitHeader makes file answers carry a malformed X-Repo-Commit.
	badCommitHeader bool
	// badTreePath adds a traversal path to every tree.
	badTreePath bool
	// repoCommitHeaderOnRevision adds an X-Repo-Commit that is not the sha.
	revisionCommitHeader string
}

func newHubStub(t *testing.T) *hubStub {
	t.Helper()
	h := &hubStub{t: t, repos: map[string]*hubRepo{}, hits: map[string]int{}, auth: map[string][]string{}}
	h.hub = httptest.NewServer(http.HandlerFunc(h.serveHub))
	h.cdn = httptest.NewServer(http.HandlerFunc(h.serveCDN))
	t.Cleanup(h.hub.Close)
	t.Cleanup(h.cdn.Close)
	return h
}

func (h *hubStub) cdnHost() string { return strings.TrimPrefix(h.cdn.URL, "http://") }

// add registers a repository with files and returns its commit. The commit is a
// sha1-shaped id derived from the id.
func (h *hubStub) add(kind model.HFKind, id string, files ...hubFile) *hubRepo {
	h.mu.Lock()
	defer h.mu.Unlock()
	sum := sha256.Sum256([]byte(string(kind) + id))
	r := &hubRepo{kind: kind, id: id, commit: hex.EncodeToString(sum[:20]), files: files}
	h.repos[string(kind)+"/"+id] = r
	return r
}

func (h *hubStub) count(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for k, v := range h.hits {
		if strings.HasPrefix(k, prefix) {
			n += v
		}
	}
	return n
}

func (h *hubStub) authSeen(host string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.auth[host]...)
}

func (h *hubStub) record(host string, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hits[host+" "+r.Method+" "+r.URL.Path]++
	h.auth[host] = append(h.auth[host], r.Header.Get("Authorization"))
}

func (h *hubStub) lookup(kind, id string) *hubRepo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.repos[kind+"/"+id]
}

func stubError(w http.ResponseWriter, status int, code, msg string) {
	if code != "" {
		w.Header().Set("X-Error-Code", code)
	}
	w.Header().Set("X-Error-Message", msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%q}`, msg)
}

func (f hubFile) oid() string {
	if f.lfs {
		return model.GitBlobOID(model.HFLFSPointer(sha256Hex(f.body), int64(len(f.body))))
	}
	return model.GitBlobOID(f.body)
}

func (h *hubStub) serveHub(w http.ResponseWriter, r *http.Request) {
	h.record("hub", r)
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/resolve-cache/"):
		h.serveResolveCache(w, r)
	case strings.HasPrefix(path, "/api/"):
		h.serveAPI(w, r)
	default:
		h.serveResolve(w, r)
	}
}

func (h *hubStub) serveAPI(w http.ResponseWriter, r *http.Request) {
	// /api/{kind}/{id...}/{revision|tree}/{rev}[/...]
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api/")
	kind, rest, _ := strings.Cut(rest, "/")
	var repo *hubRepo
	var tail string
	for _, n := range []int{2, 1} {
		parts := strings.SplitN(rest, "/", n+1)
		if len(parts) <= n {
			continue
		}
		if cand := h.lookup(kind, strings.Join(parts[:n], "/")); cand != nil {
			repo, tail = cand, parts[n]
			break
		}
	}
	if repo == nil {
		stubError(w, http.StatusNotFound, "RepoNotFound", "Repository not found")
		return
	}
	if repo.status != 0 {
		stubError(w, repo.status, "", "Invalid username or password.")
		return
	}
	op, arg, _ := strings.Cut(tail, "/")
	rev, _ := url.PathUnescape(strings.SplitN(arg, "/", 2)[0])
	if rev != "main" && rev != repo.commit {
		stubError(w, http.StatusNotFound, "RevisionNotFound", "Invalid rev id: "+rev)
		return
	}
	switch op {
	case "revision":
		if h.revisionCommitHeader != "" {
			w.Header().Set("X-Repo-Commit", h.revisionCommitHeader)
		}
		var siblings []map[string]string
		for _, f := range repo.files {
			siblings = append(siblings, map[string]string{"rfilename": f.path})
		}
		gated := any(false)
		if repo.gated != "" {
			gated = repo.gated
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"_id": "abc", "id": repo.id, "sha": repo.commit, "private": repo.private, "gated": gated, "disabled": repo.disabled,
			"siblings": siblings, "cardData": map[string]any{"license": "mit"}, "xetEnabled": true,
		})
	case "tree":
		var entries []map[string]any
		for _, f := range repo.files {
			e := map[string]any{"type": "file", "oid": f.oid(), "size": len(f.body), "path": f.path, "xetHash": "deadbeef"}
			if f.lfs {
				e["lfs"] = map[string]any{"oid": sha256Hex(f.body), "size": len(f.body), "pointerSize": 134}
			}
			entries = append(entries, e)
		}
		entries = append(entries, map[string]any{"type": "directory", "oid": strings.Repeat("e", 40), "size": 0, "path": "onnx"})
		if h.badTreePath {
			entries = append(entries, map[string]any{"type": "file", "oid": strings.Repeat("a", 40), "size": 1, "path": "../escape"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(entries)
	default:
		stubError(w, http.StatusNotFound, "", "no such route")
	}
}

// serveResolve answers /{id}/resolve/{rev}/{path} the way the Hub does: a
// root-relative 307 for a file in git, a 302 to the CDN for an LFS file.
func (h *hubStub) serveResolve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	kind := model.HFModels
	if rest, ok := strings.CutPrefix(path, "datasets/"); ok {
		kind, path = model.HFDatasets, rest
	}
	idPart, tail, ok := strings.Cut(path, "/resolve/")
	repo := h.lookup(string(kind), idPart)
	if !ok || repo == nil {
		stubError(w, http.StatusNotFound, "RepoNotFound", "Repository not found")
		return
	}
	// The real Hub serves a gated or private repository to a caller whose token
	// may read it; the stub takes any Authorization header for one.
	if (repo.gated != "" || repo.private) && r.Header.Get("Authorization") == "" {
		stubError(w, http.StatusForbidden, "GatedRepo", "Access to this repo is restricted")
		return
	}
	rev, file, _ := strings.Cut(tail, "/")
	if rev != "main" && rev != repo.commit {
		stubError(w, http.StatusNotFound, "RevisionNotFound", "Invalid rev id: "+rev)
		return
	}
	for _, f := range repo.files {
		if f.path != file {
			continue
		}
		commit := repo.commit
		if h.badCommitHeader {
			commit = "not-a-commit"
		}
		w.Header().Set("X-Repo-Commit", commit)
		w.Header().Set("X-Linked-Size", fmt.Sprint(len(f.body)))
		w.Header().Set("X-Xet-Hash", "deadbeef")
		if f.lfs {
			w.Header().Set("X-Linked-ETag", `"`+sha256Hex(f.body)+`"`)
			w.Header().Set("Location", h.cdn.URL+"/xet-bridge-us/"+sha256Hex(f.body))
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("X-Linked-ETag", `"`+f.oid()+`"`)
		w.Header().Set("Location", "/api/resolve-cache/"+string(kind)+"/"+idPart+"/"+repo.commit+"/"+file)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	stubError(w, http.StatusNotFound, "EntryNotFound", "Entry not found")
}

func (h *hubStub) serveResolveCache(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/resolve-cache/")
	for _, repo := range h.snapshot() {
		prefix := string(repo.kind) + "/" + repo.id + "/" + repo.commit + "/"
		if file, ok := strings.CutPrefix(rest, prefix); ok {
			for _, f := range repo.files {
				if f.path == file {
					w.Header().Set("ETag", `"`+f.oid()+`"`)
					_, _ = w.Write(f.body)
					return
				}
			}
		}
	}
	http.NotFound(w, r)
}

func (h *hubStub) snapshot() []*hubRepo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*hubRepo, 0, len(h.repos))
	for _, r := range h.repos {
		out = append(out, r)
	}
	return out
}

// trickle answers the whole body, sending fast bytes at full speed and the rest
// at about 12 KiB/s until the client hangs up.
func trickle(w http.ResponseWriter, r *http.Request, body []byte, fast int) {
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	fl := w.(http.Flusher)
	fast = min(fast, len(body))
	_, _ = w.Write(body[:fast])
	fl.Flush()
	for off := fast; off < len(body); off += 256 {
		if _, err := w.Write(body[off:min(off+256, len(body))]); err != nil {
			return
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (h *hubStub) serveCDN(w http.ResponseWriter, r *http.Request) {
	h.record("cdn", r)
	h.mu.Lock()
	if rg := r.Header.Get("Range"); rg != "" {
		h.ranges = append(h.ranges, rg)
	}
	delay, corrupt, cut := h.delay, h.corrupt, h.cut
	first := h.cdnServed == 0
	if h.delayFirst > 0 && first {
		delay = h.delayFirst
	}
	if first && h.cutFirst != "" {
		cut = h.cutFirst
	}
	slow := 0
	if first {
		slow = h.slowFirst
	}
	if h.ignoreRange {
		r.Header.Del("Range")
	}
	h.cdnServed++
	h.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	sha := strings.TrimPrefix(r.URL.Path, "/xet-bridge-us/")
	for _, repo := range h.snapshot() {
		for _, f := range repo.files {
			if !f.lfs || sha256Hex(f.body) != sha {
				continue
			}
			body := append([]byte(nil), f.body...)
			if corrupt == f.path {
				body[0] ^= 0xff
			}
			if cut == f.path {
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				_, _ = w.Write(body[:len(body)/2])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
			if slow > 0 {
				trickle(w, r, body, slow)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
			return
		}
	}
	http.NotFound(w, r)
}
