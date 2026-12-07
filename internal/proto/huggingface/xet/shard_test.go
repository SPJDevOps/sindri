package xet

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const (
	shardNoFooter    = csvName + ".shard.verification-no-footer"
	shardFooter      = csvName + ".shard.verification"
	shardDedupe      = csvName + ".shard.dedupe"
	referenceFileHex = "118a53328412787fee04011dcf82fdc4acf3a4a1eddec341c910d30a306aaf97"
	// referenceSHA256 is the SHA-256 of the reference CSV in plain byte order.
	referenceSHA256 = "f41255b252f776125f2b657136654e4d4d5d2ccf8ef4db0ec186bd1981b69734"
)

func readShardFile(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseShard_ReferenceUpload(t *testing.T) {
	s, err := ParseShard(bytes.NewReader(readShardFile(t, shardNoFooter)))
	if err != nil {
		t.Fatalf("ParseShard: %v", err)
	}
	if len(s.Files) != 1 {
		t.Fatalf("got %d files, want 1", len(s.Files))
	}
	f := s.Files[0]
	if got := f.Hash.String(); got != referenceFileHex {
		t.Errorf("file hash %s, want %s", got, referenceFileHex)
	}
	if len(f.Terms) == 0 || len(f.Verification) != len(f.Terms) {
		t.Fatalf("%d terms, %d verification entries", len(f.Terms), len(f.Verification))
	}
	chunks := csvChunks(t)
	hashes := make([]Hash, len(chunks))
	for i, c := range chunks {
		hashes[i] = c.Hash
	}
	for i, term := range f.Terms {
		if got := term.XorbHash.String(); got != referenceXorb {
			t.Errorf("term %d names xorb %s, want %s", i, got, referenceXorb)
		}
		if term.ChunkStart >= term.ChunkEnd || int(term.ChunkEnd) > len(hashes) {
			t.Fatalf("term %d range [%d,%d)", i, term.ChunkStart, term.ChunkEnd)
		}
		want := VerificationHash(hashes[term.ChunkStart:term.ChunkEnd])
		if f.Verification[i] != want {
			t.Errorf("term %d verification %s, want %s", i, f.Verification[i], want)
		}
	}
	if f.SHA256 == nil {
		t.Fatal("metadata extension SHA-256 missing")
	}
	if got := hex.EncodeToString(f.SHA256[:]); got != referenceSHA256 {
		t.Errorf("sha256 %s, want %s", got, referenceSHA256)
	}
	if len(s.Xorbs) == 0 {
		t.Fatal("no CAS info")
	}
	var total uint32
	for _, term := range f.Terms {
		total += term.UnpackedBytes
	}
	var want uint32
	for _, c := range chunks {
		want += uint32(c.Size)
	}
	if total != want {
		t.Errorf("terms cover %d bytes, CSV chunks sum to %d", total, want)
	}
	x := s.Xorbs[0]
	if got := x.Hash.String(); got != referenceXorb {
		t.Errorf("CAS info hash %s, want %s", got, referenceXorb)
	}
	if len(x.Chunks) != len(chunks) {
		t.Fatalf("CAS info has %d chunks, want %d", len(x.Chunks), len(chunks))
	}
	var off uint32
	for i, c := range x.Chunks {
		if c.Hash != chunks[i].Hash || c.UnpackedBytes != uint32(chunks[i].Size) {
			t.Fatalf("CAS chunk %d is %s/%d, want %s/%d", i, c.Hash, c.UnpackedBytes, chunks[i].Hash, chunks[i].Size)
		}
		if c.ByteStart != off {
			t.Fatalf("CAS chunk %d starts at %d, want %d", i, c.ByteStart, off)
		}
		off += c.UnpackedBytes
	}
}

func TestParseShard_RefusesFooter(t *testing.T) {
	for _, name := range []string{shardFooter, shardDedupe} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseShard(bytes.NewReader(readShardFile(t, name)))
			if !errors.Is(err, ErrMalformedShard) {
				t.Fatalf("got %v, want ErrMalformedShard", err)
			}
		})
	}
}

func TestParseShard_RefusesMalformed(t *testing.T) {
	good := readShardFile(t, shardNoFooter)
	mutate := func(f func(b []byte) []byte) []byte {
		return f(bytes.Clone(good))
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"truncated inside header", good[:20]},
		{"truncated after header", good[:48]},
		{"truncated inside file header", good[:60]},
		{"truncated inside terms", good[:0x70]},
		{"truncated inside verification", good[:0xa0]},
		{"truncated inside metadata extension", good[:0xd0]},
		{"missing file bookend", good[:0xf0]},
		{"missing CAS info", good[:0x120]},
		{"truncated inside CAS chunks", good[:0x120+48+100]},
		{"missing CAS bookend", good[:len(good)-48]},
		{"truncated bookend", good[:len(good)-1]},
		{"flipped tag", mutate(func(b []byte) []byte { b[3] ^= 0xff; return b })},
		{"wrong version", mutate(func(b []byte) []byte { b[32] = 3; return b })},
		{"nonzero footer size", mutate(func(b []byte) []byte { b[40] = 1; return b })},
		{"huge footer size", mutate(func(b []byte) []byte { binary.LittleEndian.PutUint64(b[40:], 1<<40); return b })},
		{"inflated term count", mutate(func(b []byte) []byte { binary.LittleEndian.PutUint32(b[0x30+36:], 0xffffffff); return b })},
		{"term count past the input", mutate(func(b []byte) []byte { binary.LittleEndian.PutUint32(b[0x30+36:], 1000); return b })},
		{"CAS chunk count past the input", mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[0x120+36:], MaxXorbChunks)
			return b
		})},
		{"empty term range", mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[0x60+40:], 0) // chunk_index_start = 0
			binary.LittleEndian.PutUint32(b[0x60+44:], 0) // chunk_index_end = 0
			return b
		})},
		{"reversed term range", mutate(func(b []byte) []byte {
			binary.LittleEndian.PutUint32(b[0x60+40:], 9)
			binary.LittleEndian.PutUint32(b[0x60+44:], 3)
			return b
		})},
		{"trailing byte", append(bytes.Clone(good), 0)},
		{"trailing footer-sized bytes", append(bytes.Clone(good), make([]byte, 200)...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseShard(bytes.NewReader(tc.data))
			if !errors.Is(err, ErrMalformedShard) {
				t.Fatalf("got %v, want ErrMalformedShard", err)
			}
		})
	}
}

func TestParseShard_RefusesCASInfoChunkCountOverLimit(t *testing.T) {
	good := readShardFile(t, shardNoFooter)
	cases := []struct {
		name  string
		count uint32
	}{
		{"OneOverTheMaximum", MaxXorbChunks + 1},
		{"MaxUint32", 0xffffffff},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := bytes.Clone(good)
			binary.LittleEndian.PutUint32(b[0x120+36:], tc.count)
			_, err := ParseShard(bytes.NewReader(b))
			if !errors.Is(err, ErrLimit) {
				t.Fatalf("got %v, want ErrLimit", err)
			}
		})
	}
}

func TestParseShard_RefusesTermCountTooHighByOne(t *testing.T) {
	// Verification entries are counted from the terms, so a term count that is
	// one too high shifts every later section out of place.
	b := readShardFile(t, shardNoFooter)
	n := binary.LittleEndian.Uint32(b[0x30+36:])
	binary.LittleEndian.PutUint32(b[0x30+36:], n+1)
	if _, err := ParseShard(bytes.NewReader(b)); !errors.Is(err, ErrMalformedShard) {
		t.Fatalf("got %v, want ErrMalformedShard", err)
	}
}

func TestParseShard_AcceptsFileWithoutExtensions(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(readShardFile(t, shardNoFooter)[:48])
	var h Hash
	h[0] = 7
	buf.Write(h[:])
	buf.Write(make([]byte, 16)) // flags 0, zero entries, unused
	buf.Write(bookend())
	buf.Write(bookend())
	s, err := ParseShard(&buf)
	if err != nil {
		t.Fatalf("ParseShard: %v", err)
	}
	if len(s.Files) != 1 || s.Files[0].Verification != nil || s.Files[0].SHA256 != nil || len(s.Files[0].Terms) != 0 || len(s.Xorbs) != 0 {
		t.Fatalf("unexpected shard %+v", s)
	}
}

func bookend() []byte {
	b := make([]byte, 48)
	for i := range 32 {
		b[i] = 0xff
	}
	return b
}

func TestParseShard_RefusesOversizedInput(t *testing.T) {
	r := &zeroReader{n: MaxShardSize + 1}
	_, err := ParseShard(r)
	if !errors.Is(err, ErrLimit) {
		t.Fatalf("got %v, want ErrLimit", err)
	}
}

type zeroReader struct{ n int }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.n == 0 {
		return 0, errors.New("eof")
	}
	n := min(len(p), z.n)
	clear(p[:n])
	z.n -= n
	return n, nil
}
