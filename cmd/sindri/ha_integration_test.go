//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/spj/sindri/internal/auth/oidctest"
	"github.com/spj/sindri/internal/storage/s3store"
	"github.com/spj/sindri/internal/testsupport"
)

// haCluster is several `serve` stacks over one database and one object-store
// prefix, behind a balancer that sends every request to the next replica. That
// is the deployment ADR 39 makes legal: no sticky sessions, nothing shared but
// Postgres and the bucket.
type haCluster struct {
	t        *testing.T
	replicas []*stack
	// lb is a stack that talks to the balancer, for its request helper.
	lb *stack

	mu   sync.Mutex
	hits []int // the replica each balanced request went to, in order
}

func startCluster(t *testing.T, n int) *haCluster {
	t.Helper()
	return startClusterWith(t, n, nil, "", nil)
}

// replicaHeader pins a balanced request to one replica, by index, so a test can
// put each step of a flow on a chosen replica. Without it the balancer rotates.
const replicaHeader = "X-Test-Replica"

// startClusterWith starts n replicas that share one configuration. The balancer
// listens before the replicas start, so authLines can name its address (an OIDC
// redirect URL does). extra is applied to each replica's hooks.
func startClusterWith(t *testing.T, n int, authLines func(balancerAddr string) string, cfgBody string, extra func(*serveHooks)) *haCluster {
	t.Helper()
	minio := testsupport.StartMinIO(t)
	dbURL := testsupport.DatabaseURL(t)
	c := &haCluster{t: t}

	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	auth := ""
	if authLines != nil {
		auth = authLines(lis.Addr().String())
	}

	// Started one after the other: the first migrates the database.
	for range n {
		blobs, err := s3store.New(t.Context(), minio.Config("ha"))
		if err != nil {
			t.Fatalf("s3store.New: %v", err)
		}
		c.replicas = append(c.replicas, startServeOn(t, "127.0.0.1:0", dbURL, auth, cfgBody, func(h *serveHooks) {
			h.build.Blobs = blobs
			if extra != nil {
				extra(h)
			}
		}))
	}

	var next atomic.Uint64
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			i := int(next.Add(1)-1) % len(c.replicas)
			if pin := pr.In.Header.Get(replicaHeader); pin != "" {
				if j, err := strconv.Atoi(pin); err == nil && j >= 0 && j < len(c.replicas) {
					i = j
				}
			}
			c.mu.Lock()
			c.hits = append(c.hits, i)
			c.mu.Unlock()
			target, err := url.Parse(c.replicas[i].base)
			if err != nil {
				panic(fmt.Sprintf("replica address %q: %v", c.replicas[i].base, err))
			}
			pr.SetURL(target)
		},
	}
	balancer := httptest.NewUnstartedServer(proxy)
	_ = balancer.Listener.Close()
	balancer.Listener = lis
	balancer.Start()
	t.Cleanup(balancer.Close)
	c.lb = &stack{t: t, base: balancer.URL}
	return c
}

// served is how many distinct replicas the balanced requests reached.
func (c *haCluster) served() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[int]bool{}
	for _, i := range c.hits {
		seen[i] = true
	}
	return len(seen)
}

func chunked(data []byte, size int) [][]byte {
	var out [][]byte
	for len(data) > 0 {
		n := min(size, len(data))
		out = append(out, data[:n])
		data = data[n:]
	}
	return out
}

func asAdmin(r *http.Request) { bearer(bootstrapToken)(r) }

// startUpload opens a chunked session and returns its path (the Location).
func (s *stack) startUpload(repo string) string {
	s.t.Helper()
	r := s.request(http.MethodPost, "/v2/"+repo+"/blobs/uploads/", nil, asAdmin)
	if r.status != http.StatusAccepted {
		s.t.Fatalf("starting an upload: %d %s", r.status, r.body)
	}
	loc := r.header.Get("Location")
	if loc == "" || r.header.Get("Docker-Upload-UUID") == "" {
		s.t.Fatalf("start answered without Location or Docker-Upload-UUID: %v", r.header)
	}
	return loc
}

// patch sends one chunk that starts at offset and returns the response.
func (s *stack) patch(loc string, offset int, chunk []byte) response {
	s.t.Helper()
	return s.request(http.MethodPatch, loc, bytes.NewReader(chunk), func(r *http.Request) {
		asAdmin(r)
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("Content-Range", fmt.Sprintf("%d-%d", offset, offset+len(chunk)-1))
	})
}

func (s *stack) finish(loc, dgst string, last []byte) response {
	s.t.Helper()
	return s.request(http.MethodPut, loc+"?digest="+url.QueryEscape(dgst), bytes.NewReader(last), asAdmin)
}

// pushChunked uploads data in chunks of the given size and returns the status
// of the finishing PUT.
func (s *stack) pushChunked(repo string, data []byte, chunk int) response {
	s.t.Helper()
	loc := s.startUpload(repo)
	offset := 0
	for _, c := range chunked(data, chunk) {
		r := s.patch(loc, offset, c)
		if r.status != http.StatusAccepted {
			s.t.Fatalf("PATCH at %d: %d %s", offset, r.status, r.body)
		}
		offset += len(c)
		if want := "0-" + strconv.Itoa(offset-1); r.header.Get("Range") != want {
			s.t.Fatalf("Range after %d bytes = %q, want %q", offset, r.header.Get("Range"), want)
		}
	}
	return s.finish(loc, sha(data), nil)
}

func (s *stack) mustGetBlob(repo, dgst string, want []byte) {
	s.t.Helper()
	r := s.request(http.MethodGet, "/v2/"+repo+"/blobs/"+dgst, nil, asAdmin)
	if r.status != http.StatusOK || !bytes.Equal(r.body, want) {
		s.t.Fatalf("GET blob %s: %d, %d bytes (want %d)", dgst, r.status, len(r.body), len(want))
	}
}

// patterned is data a wrong splice would not reproduce.
func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + i>>8)
	}
	return b
}

func TestHA_ChunkedPushWithEveryRequestOnADifferentReplica(t *testing.T) {
	c := startCluster(t, 3)
	// Past the 5 MiB an object store needs of every part but the last, in chunks
	// that never line up with it.
	data := patterned(11<<20 + 4321)

	resp := c.lb.pushChunked("ha/chunked", data, 1<<20+333)
	if resp.status != http.StatusCreated {
		t.Fatalf("finishing the push: %d %s", resp.status, resp.body)
	}
	if got := resp.header.Get("Docker-Content-Digest"); got != sha(data) {
		t.Fatalf("committed digest = %s, want %s", got, sha(data))
	}
	if c.served() != 3 {
		t.Fatalf("the push reached %d replicas, want all 3 (hits %v)", c.served(), c.hits)
	}
	// Consecutive requests of the push never went to the same replica.
	for i := 1; i < len(c.hits); i++ {
		if c.hits[i] == c.hits[i-1] {
			t.Fatalf("requests %d and %d both went to replica %d", i-1, i, c.hits[i])
		}
	}
	for _, r := range c.replicas {
		r.mustGetBlob("ha/chunked", sha(data), data)
	}
}

func TestHA_OutOfOrderChunkIs416OnAnyReplica(t *testing.T) {
	c := startCluster(t, 3)
	data := patterned(3<<20 + 7)
	first, second := data[:1<<20], data[1<<20:]

	loc := c.replicas[0].startUpload("ha/ordered")
	if r := c.replicas[1].patch(loc, 0, first); r.status != http.StatusAccepted {
		t.Fatalf("first chunk: %d %s", r.status, r.body)
	}

	wantRange := "0-" + strconv.Itoa(len(first)-1)
	for i, replica := range c.replicas {
		// A chunk that starts past the end, and a chunk that repeats the start.
		for _, offset := range []int{len(first) + 5, 0} {
			r := replica.patch(loc, offset, second[:100])
			if r.status != http.StatusRequestedRangeNotSatisfiable {
				t.Fatalf("replica %d, chunk at %d: %d, want 416", i, offset, r.status)
			}
			if got := r.header.Get("Range"); got != wantRange {
				t.Fatalf("replica %d: Range = %q, want %q", i, got, wantRange)
			}
			if r.header.Get("Location") != loc || r.header.Get("Docker-Upload-UUID") == "" {
				t.Fatalf("replica %d: 416 without Location and Docker-Upload-UUID: %v", i, r.header)
			}
		}
		st := replica.request(http.MethodGet, loc, nil, asAdmin)
		if st.status != http.StatusNoContent || st.header.Get("Range") != wantRange {
			t.Fatalf("replica %d status: %d Range %q, want 204 %q", i, st.status, st.header.Get("Range"), wantRange)
		}
	}

	// The refusals changed nothing: the right chunk on yet another replica
	// completes the blob.
	if r := c.replicas[2].patch(loc, len(first), second); r.status != http.StatusAccepted {
		t.Fatalf("second chunk: %d %s", r.status, r.body)
	}
	if r := c.replicas[0].finish(loc, sha(data), nil); r.status != http.StatusCreated {
		t.Fatalf("finishing: %d %s", r.status, r.body)
	}
	c.replicas[1].mustGetBlob("ha/ordered", sha(data), data)
}

func TestHA_ImagePushAndPullThroughTheBalancer(t *testing.T) {
	c := startCluster(t, 3)
	config := []byte(`{"architecture":"amd64","os":"linux"}`)
	layer := patterned(6<<20 + 11)

	for _, blob := range [][]byte{config, layer} {
		if r := c.lb.pushChunked("ha/app", blob, 2<<20); r.status != http.StatusCreated {
			t.Fatalf("pushing a blob: %d %s", r.status, r.body)
		}
	}
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: digest.Digest(sha(config)), Size: int64(len(config))},
		Layers:    []ocispec.Descriptor{{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.Digest(sha(layer)), Size: int64(len(layer))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	put := c.lb.request(http.MethodPut, "/v2/ha/app/manifests/v1", bytes.NewReader(manifest), func(r *http.Request) {
		asAdmin(r)
		r.Header.Set("Content-Type", ocispec.MediaTypeImageManifest)
	})
	if put.status != http.StatusCreated {
		t.Fatalf("pushing the manifest: %d %s", put.status, put.body)
	}

	// Pull it back through the balancer, enough times to reach every replica.
	for range 6 {
		got := c.lb.request(http.MethodGet, "/v2/ha/app/manifests/v1", nil, asAdmin)
		if got.status != http.StatusOK || !bytes.Equal(got.body, manifest) {
			t.Fatalf("pulling the manifest: %d", got.status)
		}
		c.lb.mustGetBlob("ha/app", sha(layer), layer)
		c.lb.mustGetBlob("ha/app", sha(config), config)
	}
	if !slices.Contains(c.hits, 0) || c.served() != 3 {
		t.Fatalf("requests reached %d replicas, want 3", c.served())
	}
}

// The last bytes may ride on the PUT that commits, and that PUT may land on a
// replica that has seen neither of the other requests.
func TestHA_FinalChunkInThePUTOnAnotherReplica(t *testing.T) {
	c := startCluster(t, 3)
	data := patterned(6<<20 + 99)
	head, last := data[:4<<20], data[4<<20:]

	loc := c.replicas[0].startUpload("ha/final")
	if r := c.replicas[1].patch(loc, 0, head); r.status != http.StatusAccepted {
		t.Fatalf("PATCH: %d %s", r.status, r.body)
	}
	r := c.replicas[2].finish(loc, sha(data), last)
	if r.status != http.StatusCreated {
		t.Fatalf("PUT with a final chunk: %d %s", r.status, r.body)
	}
	c.replicas[0].mustGetBlob("ha/final", sha(data), data)
}

// A browser signs in through the balancer: the login starts on one replica, the
// identity provider's callback lands on another, and a page and an asset come
// from a third. The login state and the session live in cookies and the ID
// token, not in a replica, so no replica needs to have seen the others' steps.
func TestHA_UISignInAndPagesAcrossReplicas(t *testing.T) {
	idp := oidctest.New(t)
	idp.SetUser(oidctest.User{Subject: "u-a", Email: "alice@example.com", Groups: []string{"team:a"}})
	idp.LoginAs("u-a")
	c := startClusterWith(t, 3, func(addr string) string {
		return fmt.Sprintf("  oidc:\n    issuer: %s\n    clientId: %s\n    redirectUrl: http://%s/auth/callback\n",
			idp.Issuer(), oidctest.ClientID, addr)
	}, uiRepos, func(h *serveHooks) { h.build.OIDCClient = idp.Client() })

	on := func(replica int) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set(replicaHeader, strconv.Itoa(replica)) }
	}
	b := browser(t, false)

	// Replica 0 sends the signed-out browser to sign-in, then starts the login.
	status, _, hdr := visit(t, b, http.MethodGet, c.lb.base+"/ui/", on(0))
	if status != http.StatusFound {
		t.Fatalf("signed-out /ui/ on replica 0: %d", status)
	}
	status, _, hdr = visit(t, b, http.MethodGet, c.lb.base+hdr.Get("Location"), on(0))
	if status != http.StatusFound {
		t.Fatalf("login start on replica 0: %d", status)
	}
	// The identity provider signs her in and sends her back to the callback.
	status, _, hdr = visit(t, b, http.MethodGet, hdr.Get("Location"), nil)
	if status != http.StatusFound || !strings.Contains(hdr.Get("Location"), "/auth/callback") {
		t.Fatalf("identity provider: %d %q, want a redirect to the callback", status, hdr.Get("Location"))
	}
	// The callback lands on replica 1.
	status, body, _ := visit(t, b, http.MethodGet, hdr.Get("Location"), on(1))
	if status != http.StatusFound {
		t.Fatalf("callback on replica 1: %d %s", status, body)
	}

	// A page from replica 2, and the stylesheet it links from replica 1.
	status, body, _ = visit(t, b, http.MethodGet, c.lb.base+"/ui/", on(2))
	if status != http.StatusOK || !strings.Contains(body, "user:alice@example.com") || !strings.Contains(body, `href="/ui/r/team-a"`) {
		t.Fatalf("the home page on replica 2: %d\n%s", status, body)
	}
	const marker = `<link rel="stylesheet" href="`
	start := strings.Index(body, marker)
	if start < 0 {
		t.Fatal("the page links no stylesheet")
	}
	href := body[start+len(marker):]
	href = href[:strings.IndexByte(href, '"')]
	status, css, _ := visit(t, b, http.MethodGet, c.lb.base+href, on(1))
	if status != http.StatusOK || !strings.Contains(css, "--accent") {
		t.Fatalf("stylesheet %s on replica 1: %d", href, status)
	}
	if got := c.served(); got != 3 {
		t.Errorf("the flow reached %d replicas, want 3", got)
	}
}
