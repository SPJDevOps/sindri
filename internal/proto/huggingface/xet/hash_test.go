package xet

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const csvName = "Electric_Vehicle_Population_Data_20250917.csv"

func mustParse(t *testing.T, s string) Hash {
	t.Helper()
	h, err := ParseHash(s)
	if err != nil {
		t.Fatalf("ParseHash(%q): %v", s, err)
	}
	return h
}

func readTrimmed(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// csvChunks loads the "<hash> <size>" list for the reference CSV.
func csvChunks(t *testing.T) []ChunkRef {
	t.Helper()
	var refs []ChunkRef
	for _, line := range strings.Split(readTrimmed(t, csvName+".chunks"), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			t.Fatalf("bad chunk line %q", line)
		}
		size, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ChunkRef{Hash: mustParse(t, f[0]), Size: size})
	}
	return refs
}

func TestChunkHash_ChunkFilesHashToTheirName(t *testing.T) {
	files, err := filepath.Glob("testdata/*.chunk")
	if err != nil || len(files) != 3 {
		t.Fatalf("want 3 chunk files, got %d (%v)", len(files), err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			want := strings.TrimSuffix(filepath.Base(f), ".chunk")
			if got := ChunkHash(data).String(); got != want {
				t.Errorf("ChunkHash = %s, want %s", got, want)
			}
		})
	}
}

func TestXorbHash_ReferenceCSV(t *testing.T) {
	got := XorbHash(csvChunks(t)).String()
	want := readTrimmed(t, csvName+".xet-xorb-hash")
	if got != want {
		t.Errorf("XorbHash = %s, want %s", got, want)
	}
}

func TestFileHash_ReferenceCSV(t *testing.T) {
	got := FileHash(csvChunks(t)).String()
	want := readTrimmed(t, csvName+".xet-file-hash")
	if got != want {
		t.Errorf("FileHash = %s, want %s", got, want)
	}
}

func TestVerificationHash_ReferenceCSV(t *testing.T) {
	refs := csvChunks(t)
	hashes := make([]Hash, len(refs))
	for i, r := range refs {
		hashes[i] = r.Hash
	}
	got := VerificationHash(hashes).String()
	want := "d81c11b1fc9bc2a25587108c675bbfe65ca2e5d350b0cd92c58329fcc8444178"
	if got != want {
		t.Errorf("VerificationHash = %s, want %s", got, want)
	}
	// The xorb's range-hash vector covers all of its chunks, the same list.
	if rh := readTrimmed(t, "eea25d6ee393ccae385820daed127b96ef0ea034dfb7cf6da3a950ce334b7632.xorb.range-hash"); rh != got {
		t.Errorf("range-hash vector = %s, want %s", rh, got)
	}
}

func TestAggregatedHashes_ReferenceCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/aggregated_hashes_reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Chunks []struct {
			Hash string `json:"hash"`
			Size uint64 `json:"size"`
		} `json:"chunks"`
		Xorb string `json:"xorb"`
		File string `json:"file"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no reference cases")
	}
	for i, c := range cases {
		t.Run("case"+strconv.Itoa(i)+"_"+strconv.Itoa(len(c.Chunks))+"_chunks", func(t *testing.T) {
			refs := make([]ChunkRef, len(c.Chunks))
			for j, ch := range c.Chunks {
				refs[j] = ChunkRef{Hash: mustParse(t, ch.Hash), Size: ch.Size}
			}
			if got := XorbHash(refs).String(); got != c.Xorb {
				t.Errorf("XorbHash = %s, want %s", got, c.Xorb)
			}
			if got := FileHash(refs).String(); got != c.File {
				t.Errorf("FileHash = %s, want %s", got, c.File)
			}
		})
	}
}

func TestXorbHash_EmptyIsZero(t *testing.T) {
	if got := XorbHash(nil); got != (Hash{}) {
		t.Errorf("XorbHash(nil) = %s, want zero", got)
	}
	if got := FileHash(nil); got != (Hash{}) {
		t.Errorf("FileHash(nil) = %s, want zero", got)
	}
}

func TestParseHash(t *testing.T) {
	const good = "b10aa1dc71c61661de92280c41a188aabc47981739b785724a099945d8dc5ce4"
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"accepts 64 lowercase hex", good, false},
		{"refuses uppercase", strings.ToUpper(good), true},
		{"refuses too short", good[:63], true},
		{"refuses too long", good + "0", true},
		{"refuses empty", "", true},
		{"refuses non-hex", strings.Repeat("g", 64), true},
		{"refuses a 0x prefix", "0x" + good[2:], true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, err := ParseHash(tc.in)
			if tc.wantErr {
				if !errors.Is(err, ErrBadHash) {
					t.Fatalf("err = %v, want ErrBadHash", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.String() != tc.in {
				t.Errorf("round trip = %s, want %s", h, tc.in)
			}
		})
	}
}

func TestHashString_ReversesEachEightByteGroup(t *testing.T) {
	var h Hash
	for i := range h {
		h[i] = byte(i)
	}
	want := "0706050403020100" + "0f0e0d0c0b0a0908" + "1716151413121110" + "1f1e1d1c1b1a1918"
	if got := h.String(); got != want {
		t.Errorf("String = %s, want %s", got, want)
	}
	if mustParse(t, want) != h {
		t.Error("ParseHash did not invert String")
	}
}
