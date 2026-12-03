package remote

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestDefaultHFRedirects_AllowsTheHubsCDNOnlyForTheHub(t *testing.T) {
	tests := []struct {
		name     string
		upstream string
		target   string
		want     bool
	}{
		{"SameOriginRelativeTarget", "https://huggingface.co", "https://huggingface.co/api/resolve-cache/models/a/b/c/d", true},
		{"TheHubsCDN", "https://huggingface.co", "https://us.aws.cdn.hf.co/xet-bridge-us/abc?sig=1", true},
		{"AnHFCoSubdomain", "https://huggingface.co", "https://cas-bridge.xethub.hf.co/x", true},
		{"AnOlderCDNHost", "https://huggingface.co", "https://cdn-lfs.huggingface.co/x", true},
		{"TheHubItself", "https://huggingface.co", "https://huggingface.co/x", true},
		{"PlainHTTPCDNIsRefused", "https://huggingface.co", "http://us.aws.cdn.hf.co/x", false},
		{"ALookalikeSuffixIsRefused", "https://huggingface.co", "https://evilhf.co/x", false},
		{"ALookalikePrefixIsRefused", "https://huggingface.co", "https://hf.co.evil.example/x", false},
		{"AnotherPortIsRefused", "https://huggingface.co", "https://us.aws.cdn.hf.co:8443/x", false},
		{"UserinfoIsRefused", "https://huggingface.co", "https://user@us.aws.cdn.hf.co/x", false},
		{"AnUnrelatedHostIsRefused", "https://huggingface.co", "https://169.254.169.254/latest", false},
		{"AMirrorGetsSameOriginOnly", "https://hub-mirror.corp.example", "https://us.aws.cdn.hf.co/x", false},
		{"AMirrorMayRedirectWithinItself", "https://hub-mirror.corp.example", "https://hub-mirror.corp.example/files/x", true},
		{"AMirrorOnAnotherPortIsAnotherOrigin", "https://hub-mirror.corp.example", "https://hub-mirror.corp.example:8443/x", false},
		{"APlainHTTPHubIsNotTheHub", "http://huggingface.co", "https://us.aws.cdn.hf.co/x", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DefaultHFRedirects(mustURL(t, tt.upstream), mustURL(t, tt.target)); got != tt.want {
				t.Errorf("DefaultHFRedirects(%s, %s) = %v, want %v", tt.upstream, tt.target, got, tt.want)
			}
		})
	}
}

func TestCheckStrictJSON_RefusesDuplicateKeysAndDeepNesting(t *testing.T) {
	deep := strings.Repeat("[", 20) + strings.Repeat("]", 20)
	tests := []struct {
		name string
		body string
		ok   bool
	}{
		{"Plain", `{"a":1,"b":{"c":[1,2,{"d":3}]}}`, true},
		{"DuplicateTopLevelKey", `{"sha":"a","sha":"b"}`, false},
		{"DuplicateNestedKey", `{"a":{"x":1,"x":2}}`, false},
		{"SameKeyInSiblingObjects", `{"a":{"x":1},"b":{"x":2}}`, true},
		{"SameKeyInArrayElements", `[{"x":1},{"x":2}]`, true},
		{"ADuplicateAfterANestedValue", `{"a":{"b":1},"a":2}`, false},
		{"TooDeep", deep, false},
		{"Truncated", `{"a":`, false},
		{"NotJSON", `<html>`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkStrictJSON([]byte(tt.body))
			if (err == nil) != tt.ok {
				t.Errorf("checkStrictJSON(%q) = %v, want ok=%v", tt.body, err, tt.ok)
			}
		})
	}
}

func TestParseHFRevision_KeepsTheAllowlistAndRefusesBadShas(t *testing.T) {
	sha := strings.Repeat("a", 40)
	tests := []struct {
		name string
		body string
		ok   bool
	}{
		{"Plain", `{"id":"acme/w","sha":"` + sha + `","private":false,"gated":false,"siblings":[{"rfilename":"config.json"}]}`, true},
		{"GatedAsAString", `{"id":"acme/w","sha":"` + sha + `","gated":"manual"}`, true},
		{"ExtraFieldsAreDropped", `{"id":"acme/w","sha":"` + sha + `","xetEnabled":true,"cardData":{"a":1}}`, true},
		{"ShortSha", `{"id":"acme/w","sha":"abc"}`, false},
		{"UppercaseSha", `{"id":"acme/w","sha":"` + strings.ToUpper(sha) + `"}`, false},
		{"NoSha", `{"id":"acme/w"}`, false},
		{"BadID", `{"id":"../w","sha":"` + sha + `"}`, false},
		{"SiblingTraversal", `{"id":"acme/w","sha":"` + sha + `","siblings":[{"rfilename":"../x"}]}`, false},
		{"DuplicateKey", `{"id":"acme/w","sha":"` + sha + `","sha":"` + sha + `"}`, false},
		{"GatedOfTheWrongType", `{"id":"acme/w","sha":"` + sha + `","gated":[1]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rev, err := parseHFRevision([]byte(tt.body))
			if (err == nil) != tt.ok {
				t.Fatalf("parseHFRevision = %+v, %v; want ok=%v", rev, err, tt.ok)
			}
		})
	}
	rev, err := parseHFRevision([]byte(`{"id":"acme/w","sha":"` + sha + `","gated":"manual","private":true}`))
	if err != nil || !rev.Gated || !rev.Private {
		t.Errorf("gated and private = %+v, %v, want both set", rev, err)
	}
}

func TestParseHFTreePage_RefusesUnsafePathsAndInconsistentLFSData(t *testing.T) {
	oid, lfsOID := strings.Repeat("b", 40), strings.Repeat("c", 64)
	file := func(path, extra string) string {
		return `{"type":"file","path":"` + path + `","size":10,"oid":"` + oid + `"` + extra + `}`
	}
	tests := []struct {
		name string
		body string
		ok   bool
		want int
	}{
		{"FilesAndADirectory", `[` + file("a.txt", "") + `,{"type":"directory","path":"d","oid":"` + oid + `","size":0}]`, true, 1},
		{"XetHashIsDropped", `[` + file("a.txt", `,"xetHash":"abc"`) + `]`, true, 1},
		{"LFS", `[` + file("m.bin", `,"lfs":{"oid":"`+lfsOID+`","size":10,"pointerSize":134}`) + `]`, true, 1},
		{"LFSSizeDisagrees", `[` + file("m.bin", `,"lfs":{"oid":"`+lfsOID+`","size":11,"pointerSize":134}`) + `]`, false, 0},
		{"LFSOIDNotSha256", `[` + file("m.bin", `,"lfs":{"oid":"abc","size":10,"pointerSize":134}`) + `]`, false, 0},
		{"TraversalPath", `[` + file("../x", "") + `]`, false, 0},
		{"AbsolutePath", `[` + file("/etc/passwd", "") + `]`, false, 0},
		{"DotGitSegment", `[` + file("a/.git/config", "") + `]`, false, 0},
		{"BackslashPath", `[` + file(`a\\b`, "") + `]`, false, 0},
		{"BadOID", `[{"type":"file","path":"a","size":1,"oid":"zz"}]`, false, 0},
		{"NegativeSize", `[{"type":"file","path":"a","size":-1,"oid":"` + oid + `"}]`, false, 0},
		{"UnknownType", `[{"type":"submodule","path":"a","oid":"` + oid + `"}]`, false, 0},
		{"DirectoryWithATraversalPathStillRefusesThePage", `[{"type":"directory","path":"../d","oid":"` + oid + `","size":0}]`, false, 0},
		{"Empty", `[]`, true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseHFTreePage([]byte(tt.body))
			if (err == nil) != tt.ok || len(got) != tt.want {
				t.Errorf("parseHFTreePage = %d entries, %v; want ok=%v with %d", len(got), err, tt.ok, tt.want)
			}
		})
	}
}

func TestHFStatusError_MapsHubAnswersToWhatResolutionActsOn(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		code, msg string
		want      error
	}{
		{"GatedRepoIsHidden", 403, "GatedRepo", "", ErrUpstreamHidden},
		{"RevisionNotFound", 404, "RevisionNotFound", "", ErrHFRevisionNotFound},
		{"RepoNotFound", 404, "RepoNotFound", "", ErrUpstreamNotFound},
		{"PlainNotFound", 404, "", "", ErrUpstreamNotFound},
		{"An401WithNoCodeIsAHiddenRepository", 401, "", "Invalid username or password.", ErrUpstreamHidden},
		{"An401ForABadTokenIsADenial", 401, "", "Invalid credentials in Authorization header", ErrUpstreamDenied},
		{"A403IsHidden", 403, "", "", ErrUpstreamHidden},
		{"A500IsUnavailable", 500, "", "", ErrUpstreamUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			if tt.code != "" {
				h.Set("X-Error-Code", tt.code)
			}
			if tt.msg != "" {
				h.Set("X-Error-Message", tt.msg)
			}
			resp := &http.Response{StatusCode: tt.status, Header: h, Body: http.NoBody}
			defer func() { _ = resp.Body.Close() }()
			if got := hfStatusError(resp); !errors.Is(got, tt.want) {
				t.Errorf("hfStatusError = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHFURLs_EscapeEveryPart(t *testing.T) {
	const up = "https://huggingface.co/"
	if got, want := hfRevisionURL(up, "models", "acme/w", "refs/heads/dev"), "https://huggingface.co/api/models/acme/w/revision/refs%2Fheads%2Fdev"; got != want {
		t.Errorf("revision url = %s, want %s", got, want)
	}
	if got, want := hfResolveURL(up, "datasets", "acme/d", "abc", "dir/a b.txt"), "https://huggingface.co/datasets/acme/d/resolve/abc/dir/a%20b.txt"; got != want {
		t.Errorf("resolve url = %s, want %s", got, want)
	}
	if got, want := hfTreeURL(up, "models", "gpt2", "abc"), "https://huggingface.co/api/models/gpt2/tree/abc?recursive=true&expand=false"; got != want {
		t.Errorf("tree url = %s, want %s", got, want)
	}
}

func TestHFLinkNext_PicksTheNextPageOnly(t *testing.T) {
	m := hfLinkNext.FindStringSubmatch(`<https://huggingface.co/api/models/a/b/tree/abc?cursor=xyz&recursive=true>; rel="next"`)
	if m == nil || m[1] != "https://huggingface.co/api/models/a/b/tree/abc?cursor=xyz&recursive=true" {
		t.Errorf("Link next = %v", m)
	}
	if hfLinkNext.MatchString(`<https://x>; rel="prev"`) {
		t.Error("a prev link matched as next")
	}
}

func TestCanonicalHFRev_RefusesWhatShouldNeverGoUpstream(t *testing.T) {
	commit := strings.Repeat("a", 40)
	tests := []struct {
		name string
		rev  string
		want string
		ok   bool
	}{
		{"CommitIdAsIs", commit, commit, true},
		{"PlainBranch", "main", "main", true},
		{"HeadsRefKeepsItsKind", "refs/heads/dev", "refs/heads/dev", true},
		{"TagsRefKeepsItsKind", "refs/tags/v1", "refs/tags/v1", true},
		{"SlashedBranch", "feature/x", "feature/x", true},
		{"PullRequestRef", "refs/pr/1", "", false},
		{"ConvertRef", "refs/convert/parquet", "", false},
		{"DotDot", "a/../b", "", false},
		{"ControlCharacter", "a\x00b", "", false},
		{"Newline", "a\nb", "", false},
		{"CommitShapedName", strings.Repeat("b", 64), "", false},
		{"UppercaseCommitShapedName", strings.ToUpper(commit), "", false},
		{"Empty", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := canonicalHFRev(tt.rev)
			if ok != tt.ok || got != tt.want {
				t.Errorf("canonicalHFRev(%q) = %q, %v; want %q, %v", tt.rev, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestSizedLRU_EvictsTheLeastRecentlyUsedOnceTheByteBoundIsPassed(t *testing.T) {
	c := newSizedLRU[string](100)
	c.put("a", "A", 40)
	c.put("b", "B", 40)
	if _, ok := c.get("a"); !ok { // a is now the most recent
		t.Fatal("a missing")
	}
	c.put("c", "C", 40) // 120 bytes: b, the least recent, goes
	if _, ok := c.get("b"); ok {
		t.Error("the least recently used entry stayed past the bound")
	}
	if _, ok := c.get("a"); !ok {
		t.Error("the recently used entry was dropped")
	}
	if _, ok := c.get("c"); !ok {
		t.Error("the new entry is missing")
	}
	c.put("huge", "H", 101)
	if _, ok := c.get("huge"); ok {
		t.Error("a value larger than the whole bound was kept")
	}
	c.put("a", "A2", 10)
	if v, _ := c.get("a"); v != "A2" || c.len() != 2 {
		t.Errorf("replacing a key left %q and %d entries", v, c.len())
	}
}
