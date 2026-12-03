package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// goldenHFTree is three files: a plain one, a path that needs JSON escaping
// (a quote and a tab, which the manifest holds even where a path rule would later refuse it), and a
// non-ASCII one. Order is deliberately not sorted.
func goldenHFTree() []HFManifestFile {
	d := func(c string) Digest {
		got, err := ParseDigest("sha256:" + strings.Repeat(c, 64))
		if err != nil {
			panic(err) // a fixed literal
		}
		return got
	}
	return []HFManifestFile{
		{Path: "weights/über.bin", SHA256: d("c"), Size: 3},
		{Path: "config.json", SHA256: d("a"), Size: 548},
		{Path: "odd \"q\"\tname", SHA256: d("0"), Size: 0},
	}
}

// TestCanonicalHFManifest_BytesAndDigestAreGolden pins the canonical form: any
// change to it changes every commit id and every approval keyed by one.
func TestCanonicalHFManifest_BytesAndDigestAreGolden(t *testing.T) {
	const wantBytes = `{"files":[{"path":"config.json","sha256":"` +
		`aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":548},` +
		`{"path":"odd \"q\"\tname","sha256":"` +
		`0000000000000000000000000000000000000000000000000000000000000000","size":0},` +
		`{"path":"weights/über.bin","sha256":"` +
		`cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","size":3}],"version":1}`
	const wantDigest = "1a18f655cc9bb1d8d2f6bc9e9f3ca28e4ec928a2832946a19c5637663b925650"

	got := CanonicalHFManifest(goldenHFTree())
	if string(got) != wantBytes {
		t.Fatalf("canonical manifest =\n%s\nwant\n%s", got, wantBytes)
	}
	sum := sha256.Sum256(got)
	if d := hex.EncodeToString(sum[:]); d != wantDigest {
		t.Errorf("manifest sha256 = %s, want %s", d, wantDigest)
	}
	if id := HFCommitID(NewDigest(AlgorithmSHA256, sum[:])); id != wantDigest[:40] {
		t.Errorf("commit id = %s, want %s", id, wantDigest[:40])
	}
}

func TestCanonicalHFManifest_ControlCharactersAndSeparatorsFollowJCS(t *testing.T) {
	got := string(appendJCSString(nil, "a\x01b c\u007f"))
	if want := "\"a\\u0001b c\u007f\""; got != want {
		t.Errorf("escaped = %q, want %q", got, want)
	}
}

func TestParseHFRef_CanonicalisesAndRefusesCommitShapedNames(t *testing.T) {
	hex40 := strings.Repeat("a", 40)
	tests := []struct {
		name     string
		in       string
		wantName string
		wantKind string
		wantErr  bool
	}{
		{"PlainBranch", "main", "main", "", false},
		{"HeadsPrefix", "refs/heads/dev", "dev", "branch", false},
		{"TagsPrefix", "refs/tags/v1", "v1", "tag", false},
		{"Slash", "feature/x", "feature/x", "", false},
		{"Hex40", hex40, "", "", true},
		{"Hex40WithHeadsPrefix", "refs/heads/" + hex40, "", "", true},
		{"Hex64", strings.Repeat("0", 64), "", "", true},
		{"DotDot", "a..b", "", "", true},
		{"At", "@", "", "", true},
		{"AtBrace", "a@{b", "", "", true},
		{"Space", "a b", "", "", true},
		{"LockSuffix", "a.lock", "", "", true},
		{"LeadingDotComponent", "a/.b", "", "", true},
		{"DoubleSlash", "a//b", "", "", true},
		{"TrailingDot", "a.", "", "", true},
		{"Empty", "", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := ParseHFRef(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseHFRef(%q) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if err == nil && (ref.Name != tt.wantName || ref.Kind != tt.wantKind) {
				t.Errorf("ParseHFRef(%q) = %+v", tt.in, ref)
			}
		})
	}
}

func TestValidHFRepoID_FollowsTheClientsOwnRulesAndReservesPathWords(t *testing.T) {
	tests := []struct {
		name      string
		id        string
		namespace bool
		ok        bool
	}{
		{"Namespaced", "hf-internal-testing/tiny-random-bert", true, true},
		{"RootForProxy", "gpt2", false, true},
		{"RootRefusedForHosted", "gpt2", true, false},
		{"ThreeParts", "a/b/c", false, false},
		{"DoubleDash", "a/b--c", false, false},
		{"LeadingDash", "-a/b", false, false},
		{"TrailingDot", "a/b.", false, false},
		{"DotGit", "a/b.git", false, false},
		{"ReservedSegment", "a/resolve", false, false},
		{"ReservedNamespace", "datasets/x", false, false},
		{"APIKeywordIsReserved", "acme/revision", false, false},
		{"APIKeywordNamespaceIsReserved", "refs/x", false, false},
		{"EveryAPIKeywordIsReserved", "acme/paths-info", false, false},
		{"NonASCII", "a/bü", false, false},
		{"DotDot", "a/b..c", false, false},
		{"Overlong", "a/" + strings.Repeat("x", 97), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidHFRepoID(tt.id, tt.namespace); (err == nil) != tt.ok {
				t.Errorf("ValidHFRepoID(%q) = %v, want ok=%v", tt.id, err, tt.ok)
			}
		})
	}
}

func TestValidHFFilePath_RefusesTraversalAndControlCharacters(t *testing.T) {
	tests := []struct {
		name string
		path string
		ok   bool
	}{
		{"Plain", "config.json", true},
		{"Nested", "onnx/model.onnx", true},
		{"NonASCII", "w/über", true},
		{"Empty", "", false},
		{"Leading", "/a", false},
		{"Trailing", "a/", false},
		{"DotDot", "a/../b", false},
		{"Dot", "./a", false},
		{"EmptySegment", "a//b", false},
		{"Backslash", `a\b`, false},
		{"GitSegment", "a/.git/b", false},
		{"Control", "a\x00b", false},
		{"Tab", "a\tb", false},
		{"Overlong", strings.Repeat("a", 1025), false},
		{"BadUTF8", "a\xffb", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidHFFilePath(tt.path); (err == nil) != tt.ok {
				t.Errorf("ValidHFFilePath(%q) = %v, want ok=%v", tt.path, err, tt.ok)
			}
		})
	}
}

func TestListHFTree_DerivesDirectoriesFromFilePaths(t *testing.T) {
	files := []HFEntry{
		{Type: "file", Path: "config.json", Size: 1, OID: "a"},
		{Type: "file", Path: "onnx/model.onnx", Size: 2, OID: "b"},
		{Type: "file", Path: "onnx/deep/x.bin", Size: 3, OID: "c"},
	}
	paths := func(es []HFEntry) string {
		var p []string
		for _, e := range es {
			p = append(p, e.Type[:1]+":"+e.Path)
		}
		return strings.Join(p, ",")
	}
	if got, want := paths(ListHFTree(files, "", false)), "f:config.json,d:onnx"; got != want {
		t.Errorf("root = %s, want %s", got, want)
	}
	if got, want := paths(ListHFTree(files, "onnx", false)), "d:onnx/deep,f:onnx/model.onnx"; got != want {
		t.Errorf("onnx = %s, want %s", got, want)
	}
	if got, want := paths(ListHFTree(files, "", true)), "f:config.json,d:onnx,d:onnx/deep,f:onnx/deep/x.bin,f:onnx/model.onnx"; got != want {
		t.Errorf("recursive = %s, want %s", got, want)
	}
}

func TestGitBlobOID_MatchesGit(t *testing.T) {
	// `printf 'hello\n' | git hash-object --stdin`
	if got, want := GitBlobOID([]byte("hello\n")), "ce013625030ba8dba906f756967f9e9ca394464a"; got != want {
		t.Errorf("GitBlobOID = %s, want %s", got, want)
	}
}
