package xet

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/pierrec/lz4/v4"
)

// referencePrefix returns the first 64 KiB of the reference xorb, or nil when
// SINDRI_XET_REFERENCE_DIR is unset.
func referencePrefix() []byte {
	dir := os.Getenv("SINDRI_XET_REFERENCE_DIR")
	if dir == "" {
		return nil
	}
	f, err := os.Open(filepath.Join(dir, referenceXorb+".xorb"))
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	n, _ := f.Read(buf)
	return buf[:n]
}

func FuzzDecodeChunk(f *testing.F) {
	for _, s := range []Scheme{SchemeNone, SchemeLZ4, SchemeByteGroup4LZ4} {
		enc := encodeChunk(f, sampleData(500, 3), s)
		f.Add(enc[:8], enc[8:])
	}
	{
		// Two frames: a valid 64 KiB one followed by one with 4 MiB blocks.
		data := sampleData(500, 3)
		two := append(lz4FrameOf(f, data[:250]), lz4FrameWithBlockSize(f, data[250:], lz4.Block4Mb)...)
		f.Add(header(0, uint32(len(two)), SchemeLZ4, 500), two)
		// One frame with 4 MiB blocks (index 7), as huggingface.js writes.
		big := lz4FrameWithBlockSize(f, data, lz4.Block4Mb)
		f.Add(header(0, uint32(len(big)), SchemeLZ4, 500), big)
		linked, _ := lz4LinkedFrame(false)
		f.Add(header(0, uint32(len(linked)), SchemeLZ4, 30), linked)
	}
	if p := referencePrefix(); len(p) > 8 {
		h, err := ParseChunkHeader([8]byte(p[:8]))
		if err == nil && int(h.CompressedSize) <= len(p)-8 {
			f.Add(p[:8], p[8:8+h.CompressedSize])
		}
	}
	f.Fuzz(func(t *testing.T, hdr, payload []byte) {
		if len(hdr) != ChunkHeaderSize {
			return
		}
		h, err := ParseChunkHeader([8]byte(hdr))
		if err != nil {
			return
		}
		out, err := DecodeChunk(h, payload)
		if err == nil && len(out) != int(h.UncompressedSize) {
			t.Fatalf("decoded %d bytes, header says %d", len(out), h.UncompressedSize)
		}
	})
}

func FuzzParseXorb(f *testing.F) {
	seed, _ := buildXorb(f, SchemeNone, SchemeLZ4, SchemeByteGroup4LZ4)
	f.Add(seed)
	f.Add(seed[:len(seed)-3])
	f.Add([]byte{})
	if p := referencePrefix(); p != nil {
		f.Add(p)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		x, err := ParseXorb(bytes.NewReader(data), DefaultLimits())
		if err != nil {
			return
		}
		if x.Size != int64(len(data)) || len(x.Chunks) == 0 {
			t.Fatalf("accepted xorb has Size %d for %d bytes, %d chunks", x.Size, len(data), len(x.Chunks))
		}
	})
}

func FuzzParseShard(f *testing.F) {
	good := readShardFile(f, shardNoFooter)
	f.Add(good)
	f.Add(good[:len(good)/2])
	f.Add(readShardFile(f, shardFooter))
	f.Add(readShardFile(f, shardDedupe))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := ParseShard(bytes.NewReader(data))
		if err != nil {
			return
		}
		for _, file := range s.Files {
			for _, term := range file.Terms {
				if term.ChunkStart >= term.ChunkEnd {
					t.Fatalf("accepted empty term range [%d,%d)", term.ChunkStart, term.ChunkEnd)
				}
			}
			if file.Verification != nil && len(file.Verification) != len(file.Terms) {
				t.Fatalf("%d verification entries for %d terms", len(file.Verification), len(file.Terms))
			}
		}
	})
}
