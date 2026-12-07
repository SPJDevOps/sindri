//go:build integration

package huggingface

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/proto/huggingface/xet"
)

// referenceXorb is the committed three-chunk xorb and its Xet hash, computed from
// the chunk list beside it.
func referenceXorb(t *testing.T) (raw []byte, hash string) {
	t.Helper()
	dir := filepath.Join("xet", "testdata")
	raw, err := os.ReadFile(filepath.Join(dir, "reference-xorb-prefix-3.xorb"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile(filepath.Join(dir, "reference-xorb-prefix-3.chunks"))
	if err != nil {
		t.Fatal(err)
	}
	var chunks []xet.ChunkRef
	for _, line := range strings.Split(strings.TrimSpace(string(list)), "\n")[:3] {
		fl := strings.Fields(line)
		h, err := xet.ParseHash(fl[0])
		if err != nil {
			t.Fatal(err)
		}
		size, err := strconv.ParseUint(fl[1], 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, xet.ChunkRef{Hash: h, Size: size})
	}
	return raw, xet.XorbHash(chunks).String()
}

// xetToken gets a write token through the route a client uses.
func (f *fixture) xetToken(bearer, repo string) string {
	f.t.Helper()
	r := f.do(bearer, http.MethodGet, "/huggingface/"+repo+xetWritePath, nil)
	f.wantStatus(r, http.StatusOK)
	var body struct {
		AccessToken string `json:"accessToken"`
	}
	r.json(f.t, &body)
	return body.AccessToken
}

func casXorbPath(repo, hash string) string {
	return "/huggingface/" + repo + "/cas/v1/xorbs/default/" + hash
}

func (f *fixture) staged() int {
	return f.count("SELECT count(*) FROM hf_staged_xorbs")
}

func wasInserted(t *testing.T, r response) bool {
	t.Helper()
	var body struct {
		WasInserted bool `json:"was_inserted"`
	}
	r.json(t, &body)
	return body.WasInserted
}

func TestHFXetUpload_StagesAXorbOnceForEachActor(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	raw, hash := referenceXorb(t)
	path := casXorbPath(hostedRepo, hash)
	mine := f.xetToken(writerToken, hostedRepo)
	theirs := f.xetToken(adminToken, hostedRepo)

	if got := wasInserted(t, f.wantStatus(f.do(mine, http.MethodPost, path, raw), http.StatusOK)); !got {
		t.Errorf("first upload was_inserted = false, want true")
	}
	if got := wasInserted(t, f.wantStatus(f.do(mine, http.MethodPost, path, raw), http.StatusOK)); got {
		t.Errorf("repeat upload was_inserted = true, want false")
	}
	// Another actor's staging is its own scope: no oracle for what others hold.
	if got := wasInserted(t, f.wantStatus(f.do(theirs, http.MethodPost, path, raw), http.StatusOK)); !got {
		t.Errorf("another actor's upload was_inserted = false, want true")
	}
	if n := f.staged(); n != 2 {
		t.Errorf("staged xorbs = %d, want 2", n)
	}
}

func TestHFXetUpload_RefusesABadToken(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	f.createID(otherToken, otherRepo, "acme/widget")
	raw, hash := referenceXorb(t)
	path := casXorbPath(hostedRepo, hash)
	good := f.xetToken(writerToken, hostedRepo)
	elsewhere := f.xetToken(otherToken, otherRepo)
	f.clock.Advance(xetTokenLife + time.Minute)
	expired := good
	// The expired token, and a fresh one for the repository, are told apart by
	// the clock: mint after advancing to have a good one again.
	fresh := f.xetToken(writerToken, hostedRepo)

	tests := []struct {
		name, token string
	}{
		{"NoToken", ""},
		{"TokenForAnotherRepository", elsewhere},
		{"ExpiredToken", expired},
		{"OIDCBearerInsteadOfAXetToken", writerToken},
		{"AdminBearerInsteadOfAXetToken", adminToken},
		{"TamperedSignature", fresh[:len(fresh)-1] + flip(fresh[len(fresh)-1])},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := f.do(tc.token, http.MethodPost, path, raw)
			if r.status != http.StatusUnauthorized {
				t.Fatalf("= %d %s, want 401", r.status, r.body)
			}
			if got := r.header.Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", got)
			}
		})
	}
	if n := f.staged(); n != 0 {
		t.Errorf("a refused upload staged %d xorbs", n)
	}
	f.wantStatus(f.do(fresh, http.MethodPost, path, raw), http.StatusOK)
}

func TestHFXetUpload_TheTokenIsCheckedBeforeTheRepositoryIsLookedUp(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	_, hash := referenceXorb(t)
	// A repository that does not exist and one that does answer a missing token
	// alike.
	a := f.do("", http.MethodPost, casXorbPath("no-such-repo", hash), []byte("x"))
	b := f.do("", http.MethodPost, casXorbPath(hostedRepo, hash), []byte("x"))
	if a.status != http.StatusUnauthorized || b.status != http.StatusUnauthorized || string(a.body) != string(b.body) {
		t.Fatalf("missing-token answers differ: %d %s / %d %s", a.status, a.body, b.status, b.body)
	}
}

func TestHFXetUpload_RefusesABodyThatIsNotTheNamedXorb(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	raw, hash := referenceXorb(t)
	token := f.xetToken(writerToken, hostedRepo)
	otherHash := strings.Repeat("ab", 32)
	limit := xet.DefaultLimits().MaxSerialized

	// How a case is sent: a plain POST, a GET, a chunked POST (no Content-Length),
	// or a POST over a bare connection declaring a length the body need not match.
	const (
		post = iota
		get
		chunked
		declared
	)
	tests := []struct {
		name, path string
		body       []byte
		mode       int
		length     string // the declared Content-Length, for mode declared
		want       int
	}{
		{"WrongPathHash", casXorbPath(hostedRepo, otherHash), raw, post, "", http.StatusBadRequest},
		{"GarbageBody", casXorbPath(hostedRepo, hash), []byte("not a xorb at all"), post, "", http.StatusBadRequest},
		{"TruncatedBody", casXorbPath(hostedRepo, hash), raw[:len(raw)/2], declared, strconv.Itoa(len(raw)), http.StatusBadRequest},
		{"MissingContentLength", casXorbPath(hostedRepo, hash), raw, chunked, "", http.StatusBadRequest},
		{"OversizeContentLength", casXorbPath(hostedRepo, hash), raw[:10], declared, strconv.FormatInt(limit+1, 10), http.StatusBadRequest},
		{"ZeroContentLength", casXorbPath(hostedRepo, hash), nil, declared, "0", http.StatusBadRequest},
		// The header declares 131073 uncompressed bytes (0x020001), one over a chunk.
		{"ChunkOverTheSizeLimit", casXorbPath(hostedRepo, hash), []byte{0, 1, 0, 2, 0, 1, 0, 2}, post, "", http.StatusRequestEntityTooLarge},
		{"WrongMethod", casXorbPath(hostedRepo, hash), raw, get, "", http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var status int
			switch tc.mode {
			case post:
				status = f.do(token, http.MethodPost, tc.path, tc.body).status
			case get:
				status = f.do(token, http.MethodGet, tc.path, nil).status
			case chunked:
				status = f.rawPost(tc.path, token, tc.body, "")
			default:
				status = f.rawPost(tc.path, token, tc.body, tc.length)
			}
			if status != tc.want {
				t.Fatalf("= %d, want %d", status, tc.want)
			}
			if n := f.staged(); n != 0 {
				t.Errorf("a refused upload staged %d xorbs", n)
			}
		})
	}
}

func TestHFXetUpload_ADeletedRepositoryAnswers404AfterAValidToken(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	raw, hash := referenceXorb(t)
	token := f.xetToken(writerToken, hostedRepo)
	if err := f.reg.DeleteRepository(t.Context(), hostedRepo); err != nil {
		t.Fatal(err)
	}
	if r := f.do(token, http.MethodPost, casXorbPath(hostedRepo, hash), raw); r.status != http.StatusNotFound {
		t.Fatalf("upload to a deleted repository = %d %s, want 404", r.status, r.body)
	}
}

// rawPost sends a POST over a bare connection so a test can declare a
// Content-Length the body does not match, or none (an empty length sends a chunked
// body), and returns the status.
func (f *fixture) rawPost(path, token string, body []byte, length string) int {
	f.t.Helper()
	conn, err := (&net.Dialer{}).DialContext(f.t.Context(), "tcp", strings.TrimPrefix(f.ts.URL, "http://"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	var req strings.Builder
	fmt.Fprintf(&req, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nConnection: close\r\n", path, token)
	if length == "" {
		fmt.Fprintf(&req, "Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body)
	} else {
		fmt.Fprintf(&req, "Content-Length: %s\r\n\r\n%s", length, body)
	}
	if _, err := conn.Write([]byte(req.String())); err != nil {
		f.t.Fatal(err)
	}
	// A body that ends short of a Content-Length the server would accept needs the
	// write side closed, or the server waits for the rest. Closing it on a request
	// the server refuses up front would cancel that request's context instead.
	if n, err := strconv.ParseInt(length, 10, 64); err == nil && n > int64(len(body)) && n <= xet.DefaultLimits().MaxSerialized {
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		f.t.Fatalf("reading the answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	return res.StatusCode
}

func TestHFXetUpload_CASRoutesAnswerOnlyToAValidToken(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	_, hash := referenceXorb(t)
	token := f.xetToken(writerToken, hostedRepo)
	base := "/huggingface/" + hostedRepo + "/cas/v1/"
	paths := map[string]struct{ method, path string }{
		"Xorb":        {http.MethodPost, base + "xorbs/default/" + hash},
		"Chunk":       {http.MethodGet, base + "chunks/default-merkledb/" + hash},
		"Grant":       {http.MethodPost, base + "xorb-grants/default/" + hash},
		"CommitGrant": {http.MethodPost, base + "xorb-commits/default/" + hash + "/grant/g1"},
		"ShardV1":     {http.MethodPost, base + "shards"},
		"ShardV2":     {http.MethodPost, "/huggingface/" + hostedRepo + "/cas/v2/shards"},
	}
	for name, c := range paths {
		t.Run(name, func(t *testing.T) {
			rt, ok := parseRoute(strings.TrimPrefix(c.path, "/huggingface/"))
			if !ok || !rt.kind.xetToken() {
				t.Fatalf("%s does not parse as a Xet-token route: %+v", c.path, rt)
			}
			for _, bearer := range []string{"", writerToken, adminToken} {
				if r := f.do(bearer, c.method, c.path, []byte("{}")); r.status != http.StatusUnauthorized {
					t.Errorf("bearer %q = %d, want 401", bearer, r.status)
				}
			}
		})
	}
	// With a valid token the chunk and grant routes are 404 with a JSON error.
	for _, name := range []string{"Chunk", "Grant", "CommitGrant"} {
		c := paths[name]
		r := f.do(token, c.method, c.path, nil)
		var body map[string]string
		if r.status != http.StatusNotFound || json.Unmarshal(r.body, &body) != nil || body["error"] == "" {
			t.Errorf("%s with a token = %d %s, want a 404 JSON error", name, r.status, r.body)
		}
	}
}

func TestHFXetUpload_AProxyRepositoryTakesNoToken(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	r := f.do(adminToken, http.MethodGet, "/huggingface/"+proxyRepo+xetWritePath, nil)
	if r.status != http.StatusMethodNotAllowed || r.header.Get("X-Xet-Access-Token") != "" {
		t.Fatalf("xet-write-token on a proxy = %d %s, want 405 and no token", r.status, r.body)
	}
}

func TestHFXetUpload_WithXetDisabledNoTokenIsMinted(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	r := f.do(writerToken, http.MethodGet, "/huggingface/"+hostedRepo+xetWritePath, nil)
	if r.status != http.StatusMethodNotAllowed {
		t.Fatalf("xet-write-token = %d, want 405", r.status)
	}
}

// flip returns a different base64url character.
func flip(c byte) string {
	if c == 'A' {
		return "B"
	}
	return "A"
}
