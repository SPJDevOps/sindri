package huggingface

// Test-only encoders for the Xet upload: a xorb of uncompressed chunks and a
// shard in the layout xet.ParseShard reads. They are written from the layout,
// not from the parser, and TestShardWriter_RoundTripsThroughParseShard keeps the
// two in step.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/spj/sindri/internal/proto/huggingface/xet"
)

// shardTagBytes is MDB_SHARD_HEADER_TAG.
var shardTagBytes = [32]byte{
	'H', 'F', 'R', 'e', 'p', 'o', 'M', 'e', 't', 'a', 'D', 'a', 't', 'a', 0, 85,
	105, 103, 69, 106, 123, 129, 87, 131, 165, 189, 217, 92, 205, 209, 74, 169,
}

// testXorb is a serialized xorb with its parsed form and chunk data.
type testXorb struct {
	raw    []byte
	parsed xet.Xorb
	data   [][]byte
}

func (x testXorb) hash() xet.Hash { return x.parsed.Hash }

// newTestXorb serializes chunks with the "none" scheme.
func newTestXorb(t testing.TB, chunks ...[]byte) testXorb {
	t.Helper()
	var raw bytes.Buffer
	for _, c := range chunks {
		raw.Write([]byte{0, byte(len(c)), byte(len(c) >> 8), byte(len(c) >> 16), byte(xet.SchemeNone), byte(len(c)), byte(len(c) >> 8), byte(len(c) >> 16)})
		raw.Write(c)
	}
	parsed, err := xet.ParseXorb(bytes.NewReader(raw.Bytes()), xet.DefaultLimits())
	if err != nil {
		t.Fatalf("ParseXorb: %v", err)
	}
	return testXorb{raw: raw.Bytes(), parsed: parsed, data: chunks}
}

// span is chunks [start, end) of a xorb, one term of a file.
type span struct {
	xorb       testXorb
	start, end int
}

// newTestFile builds a file out of spans with every hash right, and returns its
// content.
func newTestFile(spans ...span) (xet.FileInfo, []byte) {
	var f xet.FileInfo
	var refs []xet.ChunkRef
	var content []byte
	for _, s := range spans {
		var hashes []xet.Hash
		var unpacked uint32
		for i := s.start; i < s.end; i++ {
			c := s.xorb.parsed.Chunks[i]
			hashes = append(hashes, c.Hash)
			refs = append(refs, xet.ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)})
			unpacked += c.UncompressedSize
			content = append(content, s.xorb.data[i]...)
		}
		f.Terms = append(f.Terms, xet.Term{XorbHash: s.xorb.hash(), ChunkStart: uint32(s.start), ChunkEnd: uint32(s.end), UnpackedBytes: unpacked})
		f.Verification = append(f.Verification, xet.VerificationHash(hashes))
	}
	f.Hash = xet.FileHash(refs)
	sum := sha256.Sum256(content)
	f.SHA256 = &sum
	return f, content
}

// casInfoOf is the CAS-info entry a client writes for a xorb.
func casInfoOf(x testXorb) xet.CASInfo {
	c := xet.CASInfo{Hash: x.hash(), NumBytesInXorb: uint32(x.parsed.UncompressedSize)}
	for _, ch := range x.parsed.Chunks {
		c.Chunks = append(c.Chunks, xet.CASChunk{Hash: ch.Hash, ByteStart: uint32(ch.Offset), UnpackedBytes: ch.UncompressedSize})
	}
	return c
}

// writeShard serializes a shard: the header, the file section ending in a
// bookend, the CAS-info section ending in a bookend, and no footer. A file
// carries verification entries when it has any, and the sha256 extension when
// it has one.
func writeShard(files []xet.FileInfo, xorbs []xet.CASInfo) []byte {
	var b bytes.Buffer
	rec := func() []byte { return make([]byte, 48) }
	hdr := rec()
	copy(hdr, shardTagBytes[:])
	binary.LittleEndian.PutUint64(hdr[32:], 2)
	b.Write(hdr)
	for _, f := range files {
		r := rec()
		copy(r, f.Hash[:])
		var flags uint32
		if f.Verification != nil {
			flags |= 1 << 31
		}
		if f.SHA256 != nil {
			flags |= 1 << 30
		}
		binary.LittleEndian.PutUint32(r[32:], flags)
		binary.LittleEndian.PutUint32(r[36:], uint32(len(f.Terms)))
		b.Write(r)
		for _, t := range f.Terms {
			r := rec()
			copy(r, t.XorbHash[:])
			binary.LittleEndian.PutUint32(r[36:], t.UnpackedBytes)
			binary.LittleEndian.PutUint32(r[40:], t.ChunkStart)
			binary.LittleEndian.PutUint32(r[44:], t.ChunkEnd)
			b.Write(r)
		}
		for _, v := range f.Verification {
			r := rec()
			copy(r, v[:])
			b.Write(r)
		}
		if f.SHA256 != nil {
			// The sha256 is stored as four little-endian 64-bit words of its
			// big-endian reading.
			r := rec()
			for g := range 4 {
				for i := range 8 {
					r[g*8+7-i] = f.SHA256[g*8+i]
				}
			}
			b.Write(r)
		}
	}
	b.Write(bookendRecord())
	for _, x := range xorbs {
		r := rec()
		copy(r, x.Hash[:])
		binary.LittleEndian.PutUint32(r[36:], uint32(len(x.Chunks)))
		binary.LittleEndian.PutUint32(r[40:], x.NumBytesInXorb)
		binary.LittleEndian.PutUint32(r[44:], x.NumBytesOnDisk)
		b.Write(r)
		for _, c := range x.Chunks {
			r := rec()
			copy(r, c.Hash[:])
			binary.LittleEndian.PutUint32(r[32:], c.ByteStart)
			binary.LittleEndian.PutUint32(r[36:], c.UnpackedBytes)
			b.Write(r)
		}
	}
	b.Write(bookendRecord())
	return b.Bytes()
}

func bookendRecord() []byte {
	r := make([]byte, 48)
	for i := range 32 {
		r[i] = 0xff
	}
	return r
}
