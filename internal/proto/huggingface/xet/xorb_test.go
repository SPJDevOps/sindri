package xet

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/pierrec/lz4/v4"
)

const referenceXorb = "eea25d6ee393ccae385820daed127b96ef0ea034dfb7cf6da3a950ce334b7632"

// header builds a serialized chunk header.
func header(version uint8, compressed uint32, scheme Scheme, uncompressed uint32) []byte {
	return []byte{
		version, byte(compressed), byte(compressed >> 8), byte(compressed >> 16),
		byte(scheme), byte(uncompressed), byte(uncompressed >> 8), byte(uncompressed >> 16),
	}
}

func lz4FrameOf(t testing.TB, data []byte) []byte {
	t.Helper()
	return lz4FrameWithBlockSize(t, data, lz4.Block64Kb)
}

// bg4Group is the forward byte-grouping 4 of bg4_split in bg4.rs.
func bg4Group(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for g := range 4 {
		for i := g; i < len(data); i += 4 {
			out = append(out, data[i])
		}
	}
	return out
}

// encodeChunk serializes one chunk with the given scheme.
func encodeChunk(t testing.TB, data []byte, scheme Scheme) []byte {
	t.Helper()
	var payload []byte
	switch scheme {
	case SchemeNone:
		payload = data
	case SchemeLZ4:
		payload = lz4FrameOf(t, data)
	case SchemeByteGroup4LZ4:
		payload = lz4FrameOf(t, bg4Group(data))
	}
	return append(header(0, uint32(len(payload)), scheme, uint32(len(data))), payload...)
}

func sampleData(n int, seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, 1))
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(rng.IntN(5)) // compressible
	}
	return out
}

func TestDecodeChunk_RoundTripsEveryScheme(t *testing.T) {
	for _, scheme := range []Scheme{SchemeNone, SchemeLZ4, SchemeByteGroup4LZ4} {
		for _, n := range []int{1, 2, 3, 4, 5, 7, 8, 1000, 1001, 1002, 1003, MaxChunkSize} {
			t.Run("scheme"+strconv.Itoa(int(scheme))+"_len"+strconv.Itoa(n), func(t *testing.T) {
				data := sampleData(n, uint64(n))
				enc := encodeChunk(t, data, scheme)
				h, err := ParseChunkHeader([8]byte(enc[:8]))
				if err != nil {
					t.Fatalf("ParseChunkHeader: %v", err)
				}
				got, err := DecodeChunk(h, enc[8:])
				if err != nil {
					t.Fatalf("DecodeChunk: %v", err)
				}
				if !bytes.Equal(got, data) {
					t.Fatalf("decoded bytes differ")
				}
			})
		}
	}
}

func TestParseChunkHeader_FieldOrderAndEndianness(t *testing.T) {
	h, err := ParseChunkHeader([8]byte{0, 0x03, 0x02, 0x01, 1, 0x30, 0x20, 0x01})
	if err != nil {
		t.Fatalf("ParseChunkHeader: %v", err)
	}
	if h.CompressedSize != 0x010203 || h.Scheme != SchemeLZ4 || h.UncompressedSize != 0x012030 {
		t.Fatalf("header = %+v", h)
	}
}

// withMagic returns a copy of frame whose first four bytes are the given
// little-endian magic.
func withMagic(frame []byte, magic uint32) []byte {
	out := bytes.Clone(frame)
	binary.LittleEndian.PutUint32(out, magic)
	return out
}

func TestDecodeChunk_RejectsBadInput(t *testing.T) {
	data := sampleData(1000, 7)
	frame := lz4FrameOf(t, data)
	short := lz4FrameOf(t, data[:500])
	long := lz4FrameOf(t, sampleData(2000, 8))
	cases := []struct {
		name    string
		h       ChunkHeader
		payload []byte
		want    error
	}{
		{"BadVersion", ChunkHeader{Version: 1, CompressedSize: 1000, Scheme: SchemeNone, UncompressedSize: 1000}, data, ErrMalformedXorb},
		{"UnknownType", ChunkHeader{CompressedSize: 1000, Scheme: 3, UncompressedSize: 1000}, data, ErrMalformedXorb},
		{"TypeZeroSizeMismatch", ChunkHeader{CompressedSize: 1000, Scheme: SchemeNone, UncompressedSize: 999}, data, ErrMalformedXorb},
		{"UncompressedOverLimit", ChunkHeader{CompressedSize: 10, Scheme: SchemeLZ4, UncompressedSize: MaxChunkSize + 1}, make([]byte, 10), ErrLimit},
		{"CompressedOverLimit", ChunkHeader{CompressedSize: MaxCompressedChunkSize + 1, Scheme: SchemeLZ4, UncompressedSize: 10}, make([]byte, MaxCompressedChunkSize+1), ErrLimit},
		{"EmptyChunk", ChunkHeader{Scheme: SchemeNone}, nil, ErrMalformedXorb},
		{"PayloadLengthDiffersFromHeader", ChunkHeader{CompressedSize: uint32(len(frame)) + 1, Scheme: SchemeLZ4, UncompressedSize: 1000}, frame, ErrMalformedXorb},
		{"LZ4OutputShorterThanDeclared", ChunkHeader{CompressedSize: uint32(len(short)), Scheme: SchemeLZ4, UncompressedSize: 1000}, short, ErrMalformedXorb},
		{"LZ4OutputLongerThanDeclared", ChunkHeader{CompressedSize: uint32(len(long)), Scheme: SchemeLZ4, UncompressedSize: 1000}, long, ErrMalformedXorb},
		{"BG4OutputLongerThanDeclared", ChunkHeader{CompressedSize: uint32(len(long)), Scheme: SchemeByteGroup4LZ4, UncompressedSize: 1000}, long, ErrMalformedXorb},
		{"LZ4NotAFrame", ChunkHeader{CompressedSize: 10, Scheme: SchemeLZ4, UncompressedSize: 10}, []byte("not a frame"[:10]), ErrMalformedXorb},
		{"LZ4LegacyFrameMagic", ChunkHeader{CompressedSize: uint32(len(frame)), Scheme: SchemeLZ4, UncompressedSize: 1000}, withMagic(frame, 0x184C2102), ErrMalformedXorb},
		{"LZ4LeadingSkippableFrame", ChunkHeader{CompressedSize: uint32(len(frame)), Scheme: SchemeLZ4, UncompressedSize: 1000}, withMagic(frame, 0x184D2A50), ErrMalformedXorb},
		{"LZ4PayloadShorterThanMagic", ChunkHeader{CompressedSize: 3, Scheme: SchemeLZ4, UncompressedSize: 10}, []byte{0x04, 0x22, 0x4D}, ErrMalformedXorb},
		{"LZ4TruncatedFrame", ChunkHeader{CompressedSize: uint32(len(frame) / 2), Scheme: SchemeLZ4, UncompressedSize: 1000}, frame[:len(frame)/2], ErrMalformedXorb},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := DecodeChunk(c.h, c.payload)
			if !errors.Is(err, c.want) {
				t.Fatalf("DecodeChunk error = %v, want %v", err, c.want)
			}
		})
	}
}

func TestDecodeChunk_LZ4OutputCapHoldsAgainstBomb(t *testing.T) {
	// 4 MiB of zeros compresses to a few KiB; the header declares 1000 bytes.
	bomb := lz4FrameOf(t, make([]byte, 4<<20))
	for _, tc := range []struct {
		name   string
		scheme Scheme
	}{{"LZ4", SchemeLZ4}, {"ByteGroup4LZ4", SchemeByteGroup4LZ4}} {
		t.Run(tc.name, func(t *testing.T) {
			h := ChunkHeader{CompressedSize: uint32(len(bomb)), Scheme: tc.scheme, UncompressedSize: 1000}
			// DecodeChunk returns nil on error, so the output cap is
			// structural (reading stops at the declared size plus one) and
			// is not observable here; the error is the assertion.
			_, err := DecodeChunk(h, bomb)
			if !errors.Is(err, ErrMalformedXorb) {
				t.Fatalf("DecodeChunk error = %v, want ErrMalformedXorb", err)
			}
		})
	}
}

func TestBG4Regroup_InvertsGroupingForAnyLength(t *testing.T) {
	for n := range 40 {
		data := sampleData(n, uint64(n)+100)
		if got := bg4Regroup(bg4Group(data)); !bytes.Equal(got, data) {
			t.Fatalf("len %d: regroup(group(x)) != x", n)
		}
	}
}

// buildXorb serializes chunks and returns the bytes and the chunk data.
func buildXorb(t testing.TB, schemes ...Scheme) ([]byte, [][]byte) {
	t.Helper()
	var buf bytes.Buffer
	var chunks [][]byte
	for i, s := range schemes {
		d := sampleData(300+i*37, uint64(i)+1)
		chunks = append(chunks, d)
		buf.Write(encodeChunk(t, d, s))
	}
	return buf.Bytes(), chunks
}

func TestParseXorb_RoundTripsMixedSchemes(t *testing.T) {
	schemes := []Scheme{SchemeNone, SchemeLZ4, SchemeByteGroup4LZ4, SchemeLZ4, SchemeByteGroup4LZ4}
	raw, chunks := buildXorb(t, schemes...)
	x, err := ParseXorb(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatalf("ParseXorb: %v", err)
	}
	if len(x.Chunks) != len(chunks) {
		t.Fatalf("chunks = %d, want %d", len(x.Chunks), len(chunks))
	}
	var refs []ChunkRef
	var off int64
	for i, c := range x.Chunks {
		want := ChunkHash(chunks[i])
		if c.Hash != want || c.Scheme != schemes[i] || int(c.UncompressedSize) != len(chunks[i]) || c.Offset != off {
			t.Errorf("chunk %d = %+v, want hash %s scheme %d size %d offset %d", i, c, want, schemes[i], len(chunks[i]), off)
		}
		off += ChunkHeaderSize + int64(c.CompressedSize)
		refs = append(refs, ChunkRef{Hash: want, Size: uint64(len(chunks[i]))})
	}
	if x.Hash != XorbHash(refs) {
		t.Errorf("xorb hash = %s, want %s", x.Hash, XorbHash(refs))
	}
	if x.Size != int64(len(raw)) || x.Size != off {
		t.Errorf("Size = %d, want %d", x.Size, len(raw))
	}
}

func TestParseXorb_RejectsMalformed(t *testing.T) {
	good, _ := buildXorb(t, SchemeLZ4, SchemeNone)
	one, _ := buildXorb(t, SchemeLZ4)
	small := Limits{MaxChunks: 2, MaxUncompressed: 1 << 20, MaxSerialized: 1 << 20}
	three, _ := buildXorb(t, SchemeNone, SchemeNone, SchemeNone)
	cases := []struct {
		name   string
		body   []byte
		limits Limits
		want   error
	}{
		{"Empty", nil, DefaultLimits(), ErrMalformedXorb},
		{"BadVersion", append(header(1, 3, SchemeNone, 3), 1, 2, 3), DefaultLimits(), ErrMalformedXorb},
		{"UnknownType", append(header(0, 3, 9, 3), 1, 2, 3), DefaultLimits(), ErrMalformedXorb},
		{"CompressedSizeLargerThanBody", append(header(0, 1000, SchemeNone, 1000), make([]byte, 10)...), DefaultLimits(), ErrMalformedXorb},
		{"UncompressedOver128KiB", append(header(0, 10, SchemeLZ4, MaxChunkSize+1), make([]byte, 10)...), DefaultLimits(), ErrLimit},
		{"Type0SizeMismatch", append(header(0, 4, SchemeNone, 3), 1, 2, 3, 4), DefaultLimits(), ErrMalformedXorb},
		{"TruncatedHeader", good[:5], DefaultLimits(), ErrMalformedXorb},
		{"TruncatedPayload", good[:len(good)-1], DefaultLimits(), ErrMalformedXorb},
		{"TooManyChunks", three, small, ErrLimit},
		{"TrailingPartialHeader", append(append([]byte(nil), one...), 0, 0, 0), DefaultLimits(), ErrMalformedXorb},
		{"TrailingBytesAfterLastChunk", append(append([]byte(nil), one...), make([]byte, 8)...), DefaultLimits(), ErrMalformedXorb},
		{"SerializedOverLimit", good, Limits{MaxChunks: 10, MaxUncompressed: 1 << 20, MaxSerialized: 100}, ErrLimit},
		{"UncompressedTotalOverLimit", good, Limits{MaxChunks: 10, MaxUncompressed: 400, MaxSerialized: 1 << 20}, ErrLimit},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseXorb(bytes.NewReader(c.body), c.limits)
			if !errors.Is(err, c.want) {
				t.Fatalf("ParseXorb error = %v, want %v", err, c.want)
			}
		})
	}
}

func TestParseXorb_ReaderErrorIsNotMalformed(t *testing.T) {
	boom := errors.New("boom")
	r := io.MultiReader(bytes.NewReader(header(0, 4, SchemeNone, 4)), errReader{boom})
	_, err := ParseXorb(r, DefaultLimits())
	if !errors.Is(err, boom) {
		t.Fatalf("ParseXorb error = %v, want the reader's error", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func referenceDir(t testing.TB) string {
	t.Helper()
	dir := os.Getenv("SINDRI_XET_REFERENCE_DIR")
	if dir == "" {
		t.Skip("set SINDRI_XET_REFERENCE_DIR to the directory holding the reference xorb")
	}
	return dir
}

// referenceBody returns the reference xorb's chunk bytes and what follows
// them. The published file is not a bare xorb: four bytes, "XETB", follow the
// last chunk. Sindri accepts only the chunks (ADR 37).
func referenceBody(t testing.TB, dir string, nChunks int) (body, footer []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, referenceXorb+".xorb"))
	if err != nil {
		t.Fatalf("reading reference xorb: %v", err)
	}
	off := 0
	for range nChunks {
		h, err := ParseChunkHeader([8]byte(raw[off : off+8]))
		if err != nil {
			t.Fatalf("walking reference xorb at %d: %v", off, err)
		}
		off += 8 + int(h.CompressedSize)
	}
	return raw[:off], raw[off:]
}

func TestParseXorb_ReferenceXorb(t *testing.T) {
	dir := referenceDir(t)
	list, err := os.ReadFile(filepath.Join(dir, referenceXorb+".xorb.chunks"))
	if err != nil {
		t.Fatalf("reading chunk list: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(list)), "\n")
	body, footer := referenceBody(t, dir, len(lines))
	if string(footer) != "XETB" {
		t.Fatalf("reference trailer = %q, want XETB", footer)
	}
	x, err := ParseXorb(bytes.NewReader(body), DefaultLimits())
	if err != nil {
		t.Fatalf("ParseXorb: %v", err)
	}
	if x.Hash.String() != referenceXorb {
		t.Errorf("xorb hash = %s, want %s", x.Hash, referenceXorb)
	}
	if len(lines) != len(x.Chunks) {
		t.Fatalf("chunks = %d, want %d", len(x.Chunks), len(lines))
	}
	for i, line := range lines {
		fields := strings.Fields(line)
		size, err := strconv.ParseUint(fields[1], 10, 32)
		if err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		if x.Chunks[i].Hash.String() != fields[0] || uint64(x.Chunks[i].UncompressedSize) != size {
			t.Errorf("chunk %d = %s/%d, want %s/%d", i, x.Chunks[i].Hash, x.Chunks[i].UncompressedSize, fields[0], size)
		}
	}
}

func TestParseXorb_RefusesReferenceTrailer(t *testing.T) {
	dir := referenceDir(t)
	list, err := os.ReadFile(filepath.Join(dir, referenceXorb+".xorb.chunks"))
	if err != nil {
		t.Fatalf("reading chunk list: %v", err)
	}
	body, footer := referenceBody(t, dir, len(strings.Split(strings.TrimSpace(string(list)), "\n")))
	_, err = ParseXorb(bytes.NewReader(append(body, footer...)), DefaultLimits())
	if !errors.Is(err, ErrMalformedXorb) {
		t.Fatalf("ParseXorb with footer error = %v, want ErrMalformedXorb", err)
	}
}

func TestParseXorb_CommittedReferencePrefixMatchesReferenceHashes(t *testing.T) {
	// The first three chunks of the reference xorb, as lz4_flex wrote them,
	// so CI always decodes real client output without the external vectors.
	raw := readShardFile(t, "reference-xorb-prefix-3.xorb")
	var want []ChunkRef
	for _, line := range strings.Split(readTrimmed(t, "reference-xorb-prefix-3.chunks"), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			t.Fatalf("bad chunk line %q", line)
		}
		size, err := strconv.ParseUint(f[1], 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, ChunkRef{Hash: mustParse(t, f[0]), Size: size})
	}
	if len(want) != 3 {
		t.Fatalf("chunk list has %d lines, want 3", len(want))
	}
	x, err := ParseXorb(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatalf("ParseXorb: %v", err)
	}
	if len(x.Chunks) != len(want) {
		t.Fatalf("got %d chunks, want %d", len(x.Chunks), len(want))
	}
	for i, c := range x.Chunks {
		if c.Hash != want[i].Hash || uint64(c.UncompressedSize) != want[i].Size {
			t.Errorf("chunk %d = %s/%d, want %s/%d", i, c.Hash, c.UncompressedSize, want[i].Hash, want[i].Size)
		}
	}
	if got, wantHash := x.Hash, XorbHash(want); got != wantHash {
		t.Errorf("xorb hash = %s, want XorbHash of the three chunks %s", got, wantHash)
	}
}

// lz4FrameWithBlockSize encodes data as an LZ4 frame with the given block
// maximum size.
func lz4FrameWithBlockSize(t testing.TB, data []byte, size lz4.BlockSize) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := lz4.NewWriter(&buf)
	if err := w.Apply(lz4.BlockSizeOption(size)); err != nil {
		t.Fatalf("lz4 block size: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("lz4 write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("lz4 close: %v", err)
	}
	return buf.Bytes()
}

// xxh32Short is XXH32 with seed 0 for inputs under 16 bytes, enough for an
// LZ4 frame descriptor (FLG, BD and the optional fields it announces).
func xxh32Short(b []byte) uint32 {
	const p1, p2, p3, p4, p5 = 2654435761, 2246822519, 3266489917, 668265263, 374761393
	rotl := func(x uint32, r int) uint32 { return x<<r | x>>(32-r) }
	h := uint32(p5) + uint32(len(b))
	for len(b) >= 4 {
		h = rotl(h+binary.LittleEndian.Uint32(b)*p3, 17) * p4
		b = b[4:]
	}
	for _, c := range b {
		h = rotl(h+uint32(c)*p5, 11) * p1
	}
	h ^= h >> 15
	h *= p2
	h ^= h >> 13
	h *= p3
	h ^= h >> 16
	return h
}

// lz4Hand assembles an LZ4 frame without a content size or checksums from
// raw blocks, each given as its size word (high bit: stored) and body. flg and
// bd are written as given and the header checksum is computed for them.
func lz4Hand(flg, bd byte, blocks ...lz4HandBlock) []byte {
	f := []byte{0x04, 0x22, 0x4D, 0x18, flg, bd, 0}
	f[6] = byte(xxh32Short(f[4:6]) >> 8)
	for _, b := range blocks {
		word := uint32(len(b.body))
		if b.stored {
			word |= 0x80000000
		}
		f = binary.LittleEndian.AppendUint32(f, word)
		f = append(f, b.body...)
	}
	return append(f, 0, 0, 0, 0)
}

type lz4HandBlock struct {
	stored bool
	body   []byte
}

// lz4LinkedFrame is a frame of two linked blocks (FLG bit 5 clear). The second
// block is "X", a four byte match 10 bytes back (into the first block), and
// five literals, so it only decodes with the first block as its dictionary.
func lz4LinkedFrame(independent bool) (frame, want []byte) {
	first := []byte("0123456789abcdefghij")
	second := append([]byte{0x10, 'X', 0x0a, 0x00, 0x50}, "hello"...)
	want = append(append(append([]byte(nil), first...), 'X'), first[11:15]...)
	want = append(want, "hello"...)
	flg := byte(0x40)
	if independent {
		flg |= 0x20
	}
	return lz4Hand(flg, 4<<4, lz4HandBlock{true, first}, lz4HandBlock{false, second}), want
}

func TestDecodeChunk_AcceptsEveryStandardLZ4BlockSize(t *testing.T) {
	data := sampleData(3000, 9)
	for _, size := range []struct {
		name string
		size lz4.BlockSize
	}{
		{"64KiB", lz4.Block64Kb}, {"256KiB", lz4.Block256Kb},
		{"1MiB", lz4.Block1Mb}, {"4MiB", lz4.Block4Mb},
	} {
		t.Run(size.name, func(t *testing.T) {
			got, err := lz4Frame(lz4FrameWithBlockSize(t, data, size.size), len(data))
			if err != nil {
				t.Fatalf("lz4Frame: %v", err)
			}
			if !bytes.Equal(got, data) {
				t.Fatal("decoded bytes differ from the input")
			}
		})
	}
}

func TestDecodeChunk_DecodesLZ4FrameVariants(t *testing.T) {
	data := sampleData(70000, 4) // more than one 64 KiB block
	linked, linkedWant := lz4LinkedFrame(false)
	stored := bytes.Repeat([]byte{0xA5, 0x5A, 0x01}, 21846)[:64<<10] // exactly the 64 KiB block maximum
	withExtras := func(opts ...lz4.Option) []byte {
		var buf bytes.Buffer
		w := lz4.NewWriter(&buf)
		if err := w.Apply(append([]lz4.Option{lz4.BlockSizeOption(lz4.Block64Kb)}, opts...)...); err != nil {
			t.Fatalf("lz4 options: %v", err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("lz4 write: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("lz4 close: %v", err)
		}
		return buf.Bytes()
	}
	cases := []struct {
		name    string
		payload []byte
		want    []byte
	}{
		{"IndependentBlocks", withExtras(), data},
		{"ContentSizePresent", withExtras(lz4.SizeOption(uint64(len(data)))), data},
		{"BlockChecksums", withExtras(lz4.BlockChecksumOption(true)), data},
		{"NoContentChecksum", withExtras(lz4.ChecksumOption(false)), data},
		{"LinkedBlocksUseThePreviousOutputAsDictionary", linked, linkedWant},
		{"StoredBlockOfExactlyTheBlockMaximum", lz4Hand(0x60, 4<<4, lz4HandBlock{true, stored}), stored},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := lz4Frame(c.payload, len(c.want))
			if err != nil {
				t.Fatalf("lz4Frame: %v", err)
			}
			if !bytes.Equal(got, c.want) {
				t.Fatal("decoded bytes differ from the input")
			}
		})
	}
}

func TestDecodeChunk_AcceptsBlockSizeIndexes6And7(t *testing.T) {
	// The index only bounds a block's compressed size, so it can be patched.
	data := sampleData(1000, 9)
	frame := lz4FrameWithBlockSize(t, data, lz4.Block64Kb)
	for _, idx := range []byte{6, 7} {
		f := bytes.Clone(frame)
		f[5] = idx << 4
		f[6] = byte(xxh32Short(f[4:6]) >> 8)
		got, err := lz4Frame(f, len(data))
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("index %d: err = %v, equal = %v", idx, err, bytes.Equal(got, data))
		}
	}
}

func TestDecodeChunk_RefusesAMalformedLZ4Frame(t *testing.T) {
	data := sampleData(1000, 9)
	frame64 := lz4FrameWithBlockSize(t, data, lz4.Block64Kb)
	// patch rewrites FLG and BD and recomputes the header checksum, so the
	// frame is refused by our checks and not by a checksum.
	patch := func(flg, bd byte) []byte {
		f := bytes.Clone(frame64)
		f[4], f[5] = flg, bd
		f[6] = byte(xxh32Short(f[4:6]) >> 8)
		return f
	}
	withBlockWord := func(word uint32) []byte {
		f := bytes.Clone(frame64)
		binary.LittleEndian.PutUint32(f[7:], word)
		return f
	}
	flg := frame64[4]
	independentWithMatch, _ := lz4LinkedFrame(true)
	cases := []struct {
		name    string
		payload []byte
		want    int
		wantMsg string // a fragment only the frame walker's refusal carries
	}{
		{"BlockSizeIndex3", patch(flg, 3<<4), len(data), "block maximum size index 3"},
		{"ReservedBit7InBD", patch(flg, 0x80|4<<4), len(data), "reserved bits"},
		{"ReservedLowBitsInBD", patch(flg, 4<<4|1), len(data), "reserved bits"},
		{"UnsupportedFLGVersion", patch(flg&0x3F|0x80, 4<<4), len(data), "unsupported FLG"},
		{"FLGReservedBit", patch(flg|0x02, 4<<4), len(data), "unsupported FLG"},
		{"PayloadEndingAfterFLG", frame64[:5], len(data), "header is truncated"},
		{"PayloadEndingAfterMagic", frame64[:4], len(data), "header is truncated"},
		{"SecondFrameWith4MiBBlocks", append(lz4FrameOf(t, data[:500]), lz4FrameWithBlockSize(t, data[500:], lz4.Block4Mb)...), len(data), "after the end of the frame"},
		{"SecondFrameWith64KiBBlocks", append(lz4FrameOf(t, data[:500]), lz4FrameOf(t, data[500:])...), len(data), "after the end of the frame"},
		{"TrailingGarbageAfterTheEndMark", append(bytes.Clone(frame64), 0xFF), len(data), "after the end of the frame"},
		{"BlockWordAboveTheBlockMaximum", withBlockWord(64<<10 + 1), len(data), "exceeds the 65536 byte block maximum"},
		{"StoredBlockWordAboveTheBlockMaximum", withBlockWord(0x80000000 | (64<<10 + 1)), len(data), "exceeds the 65536 byte block maximum"},
		{"TruncatedBlock", frame64[:len(frame64)-8], len(data), "truncated"},
		{"MissingEndMark", frame64[:len(frame64)-8], len(data), "truncated before the end mark"},
		{"MissingContentChecksum", frame64[:len(frame64)-4], len(data), "truncated content checksum"},
		{"BlockDecompressingPastTheDeclaredSize", frame64, len(data) - 1, "does not decode within"},
		{"StoredBlockPastTheDeclaredSize", lz4Hand(0x60, 4<<4, lz4HandBlock{true, make([]byte, 100)}), 99, "more than 99 bytes"},
		{"OutputShorterThanDeclared", frame64, len(data) + 1, "decodes to 1000 bytes"},
		{"MatchIntoThePreviousBlockOfAnIndependentFrame", independentWithMatch, 30, "does not decode"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := lz4Frame(c.payload, c.want)
			if !errors.Is(err, ErrMalformedXorb) {
				t.Fatalf("lz4Frame error = %v, want ErrMalformedXorb", err)
			}
			if !strings.Contains(err.Error(), "lz4 frame: ") || !strings.Contains(err.Error(), c.wantMsg) {
				t.Fatalf("lz4Frame error = %q, want the frame walker's %q", err, c.wantMsg)
			}
		})
	}
}

func TestDecodeChunk_LZ4MemoryIsBoundedByTheDeclaredSizeNotTheBlockIndex(t *testing.T) {
	// A 4 MiB-block frame whose chunk declares 1000 bytes allocates about
	// that, not a 4 MiB block buffer.
	data := sampleData(1000, 9)
	frame := lz4FrameWithBlockSize(t, data, lz4.Block4Mb)
	allocs := testing.AllocsPerRun(1, func() { _, _ = lz4Frame(frame, len(data)) })
	var m1, m2 runtime.MemStats
	runtime.ReadMemStats(&m1)
	if _, err := lz4Frame(frame, len(data)); err != nil {
		t.Fatalf("lz4Frame: %v", err)
	}
	runtime.ReadMemStats(&m2)
	if got := m2.TotalAlloc - m1.TotalAlloc; got > 64<<10 {
		t.Errorf("decoding allocated %d bytes (%v allocs), want far below a 4 MiB block", got, allocs)
	}
}

func TestParseXorb_RealHFXetBG4Vector(t *testing.T) {
	raw := readShardFile(t, "hfxet-1.8.0-bg4.xorb")
	input := readShardFile(t, "hfxet-1.8.0-bg4.input")
	x, err := ParseXorb(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatalf("ParseXorb: %v", err)
	}
	if len(x.Chunks) != 4 {
		t.Errorf("chunks = %d, want 4", len(x.Chunks))
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(input)); got != "162be1c31960c888430069e56795abebd2b60f5ea0e0e51a3172c9063967e6c8" {
		t.Errorf("input sha256 = %s", got)
	}
	if x.Size != int64(len(raw)) || x.UncompressedSize != int64(len(input)) {
		t.Fatalf("sizes = %d/%d, want %d/%d", x.Size, x.UncompressedSize, len(raw), len(input))
	}
	refs := make([]ChunkRef, len(x.Chunks))
	for i, c := range x.Chunks {
		if c.Scheme != SchemeByteGroup4LZ4 {
			t.Errorf("chunk %d scheme = %d, want bg4", i, c.Scheme)
		}
		refs[i] = ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)}
	}
	if got := x.Hash.String(); got != hfxetBG4XorbHash {
		t.Errorf("xorb hash = %s, want %s", got, hfxetBG4XorbHash)
	}
	if got := FileHash(refs).String(); got != hfxetBG4FileHash {
		t.Errorf("file hash = %s, want %s", got, hfxetBG4FileHash)
	}
	// Decode every chunk again and compare the concatenation with the input.
	var joined []byte
	off := 0
	for i, c := range x.Chunks {
		h, err := ParseChunkHeader([ChunkHeaderSize]byte(raw[off : off+ChunkHeaderSize]))
		if err != nil {
			t.Fatalf("chunk %d header: %v", i, err)
		}
		end := off + ChunkHeaderSize + int(h.CompressedSize)
		data, err := DecodeChunk(h, raw[off+ChunkHeaderSize:end])
		if err != nil {
			t.Fatalf("chunk %d decode: %v", i, err)
		}
		if ChunkHash(data) != c.Hash {
			t.Errorf("chunk %d hash differs after decoding", i)
		}
		joined = append(joined, data...)
		off = end
	}
	if sha256.Sum256(joined) != sha256.Sum256(input) {
		t.Errorf("decoded chunks do not concatenate to the input")
	}
}

const (
	hfxetBG4XorbHash = "8ef32a6e6b824e9e67ec1952ebd63d9e09e84c93b5fb21e4002c42f300464b7f"
	hfxetBG4FileHash = "c0e7af0b07bdcdd010194f81c7562e3316a03746a1aa3d215bc48aa1e506bcef"
)
