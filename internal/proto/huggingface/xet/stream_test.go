package xet

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"strconv"
	"testing"
)

func streamRoots(refs []ChunkRef) (xorb, file Hash) {
	var xs XorbHashStream
	var fs FileHashStream
	for _, r := range refs {
		xs.Add(r)
		fs.Add(r)
	}
	return xs.Root(), fs.Root()
}

func requireStreamMatchesBatch(t testing.TB, name string, refs []ChunkRef) {
	t.Helper()
	x, f := streamRoots(refs)
	if want := XorbHash(refs); x != want {
		t.Fatalf("%s: XorbHashStream %s, XorbHash %s", name, x, want)
	}
	if want := FileHash(refs); f != want {
		t.Fatalf("%s: FileHashStream %s, FileHash %s", name, f, want)
	}
}

func TestHashStreams_MatchBatchOnPackageVectors(t *testing.T) {
	csv := csvChunks(t)
	requireStreamMatchesBatch(t, "csv", csv)
	requireStreamMatchesBatch(t, "prefix", csv[:3])
	raw, err := os.ReadFile("testdata/aggregated_hashes_reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Chunks []struct {
			Hash string `json:"hash"`
			Size uint64 `json:"size"`
		} `json:"chunks"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		refs := make([]ChunkRef, len(c.Chunks))
		for j, ch := range c.Chunks {
			refs[j] = ChunkRef{Hash: mustParse(t, ch.Hash), Size: ch.Size}
		}
		requireStreamMatchesBatch(t, "reference case "+strconv.Itoa(i), refs)
	}
}

func syntheticRefs(n int, seed uint64) []ChunkRef {
	refs := make([]ChunkRef, n)
	var b [16]byte
	binary.LittleEndian.PutUint64(b[:], seed)
	for i := range refs {
		binary.LittleEndian.PutUint64(b[8:], uint64(i))
		refs[i] = ChunkRef{Hash: ChunkHash(b[:]), Size: uint64(i%1000 + 1)}
	}
	return refs
}

func TestHashStreams_MatchBatchForLengthsUpTo5000(t *testing.T) {
	all := syntheticRefs(5000, 7)
	step := 1
	for n := 0; n <= 5000; n += step {
		if n >= 100 {
			step = 37 // every length up to 100, then a stride coprime with the group sizes
		}
		requireStreamMatchesBatch(t, "n="+strconv.Itoa(n), all[:n])
	}
}

func FuzzHashStreamsMatchBatch(f *testing.F) {
	f.Add([]byte{}, uint8(0))
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, uint8(5))
	f.Fuzz(func(t *testing.T, seed []byte, n uint8) {
		refs := make([]ChunkRef, int(n)*4)
		for i := range refs {
			refs[i] = ChunkRef{Hash: ChunkHash(append([]byte{byte(i), byte(i >> 8)}, seed...)), Size: uint64(i + 1)}
		}
		requireStreamMatchesBatch(t, "fuzz", refs)
	})
}

func TestHashStreams_MatchBatchOnForcedCutPatterns(t *testing.T) {
	// mod4 is byte 24 & 3. Force every hash to cut, none to cut, or alternate.
	patterns := map[string]func(i int) byte{
		"AllCut":      func(int) byte { return 0 },
		"NoCut":       func(int) byte { return 1 },
		"Alternating": func(i int) byte { return byte(i % 2 * 3) },
	}
	for name, mod := range patterns {
		for n := 1; n <= 30; n++ {
			refs := syntheticRefs(n, 11)
			for i := range refs {
				refs[i].Hash[24] = refs[i].Hash[24]&^3 | mod(i)
			}
			requireStreamMatchesBatch(t, name+" n="+strconv.Itoa(n), refs)
		}
	}
}
