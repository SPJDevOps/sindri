package xet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
)

func referenceChunks(t testing.TB) []XorbChunk {
	t.Helper()
	x, err := ParseXorb(bytes.NewReader(readShardFile(t, "reference-xorb-prefix-3.xorb")), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return x.Chunks
}

func TestIndex_RoundTripsReferencePrefix(t *testing.T) {
	chunks := referenceChunks(t)
	enc := EncodeIndex(chunks)
	if want := 1 + len(chunks)*indexRecordSize; len(enc) != want {
		t.Fatalf("encoded length = %d, want %d", len(enc), want)
	}
	if enc[0] != indexVersion {
		t.Fatalf("version byte = %d, want %d", enc[0], indexVersion)
	}
	got, err := DecodeIndex(enc)
	if err != nil {
		t.Fatalf("DecodeIndex: %v", err)
	}
	if !slices.Equal(got, chunks) {
		t.Fatalf("round trip = %+v, want %+v", got, chunks)
	}
}

func TestDecodeIndex_EmptyIndexIsEmpty(t *testing.T) {
	got, err := DecodeIndex(EncodeIndex(nil))
	if err != nil || len(got) != 0 {
		t.Fatalf("DecodeIndex(empty) = %v, %v; want no chunks, nil", got, err)
	}
}

func TestDecodeIndex_RefusesMalformed(t *testing.T) {
	good := func() []XorbChunk {
		return []XorbChunk{
			{Hash: Hash{1}, Offset: 0, CompressedSize: 10, UncompressedSize: 20, Scheme: SchemeLZ4},
			{Hash: Hash{2}, Offset: 18, CompressedSize: 30, UncompressedSize: 30, Scheme: SchemeNone},
		}
	}
	const rec = indexRecordSize
	cases := []struct {
		name string
		make func() []byte
	}{
		{"empty input", func() []byte { return nil }},
		{"wrong version", func() []byte { b := EncodeIndex(good()); b[0] = 2; return b }},
		{"truncated record", func() []byte { b := EncodeIndex(good()); return b[:len(b)-1] }},
		{"trailing byte", func() []byte { return append(EncodeIndex(good()), 0) }},
		{"too many chunks", func() []byte { return make([]byte, 1+(MaxXorbChunks+1)*rec) }},
		{"equal offsets", func() []byte { c := good(); c[1].Offset = 0; return EncodeIndex(c) }},
		{"decreasing offsets", func() []byte { c := good(); c[0].Offset = 100; return EncodeIndex(c) }},
		{"offset beyond int64", func() []byte {
			b := EncodeIndex(good())
			binary.LittleEndian.PutUint64(b[1+32:], 1<<63)
			return b
		}},
		{"compressed size over limit", func() []byte {
			c := good()
			c[0].CompressedSize = MaxCompressedChunkSize + 1
			return EncodeIndex(c)
		}},
		{"uncompressed size over limit", func() []byte {
			c := good()
			c[0].UncompressedSize = MaxChunkSize + 1
			return EncodeIndex(c)
		}},
		{"zero uncompressed size", func() []byte {
			c := good()
			c[0].UncompressedSize = 0
			return EncodeIndex(c)
		}},
		{"unknown scheme", func() []byte {
			c := good()
			c[0].Scheme = SchemeByteGroup4LZ4 + 1
			return EncodeIndex(c)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeIndex(tc.make())
			if !errors.Is(err, ErrMalformedIndex) {
				t.Fatalf("DecodeIndex error = %v, want ErrMalformedIndex", err)
			}
			if got != nil {
				t.Fatalf("DecodeIndex returned %d chunks with an error", len(got))
			}
		})
	}
}

func FuzzDecodeIndex(f *testing.F) {
	f.Add(EncodeIndex(referenceChunks(f)))
	f.Add(EncodeIndex(nil))
	f.Add([]byte{1, 2, 3})
	f.Fuzz(func(t *testing.T, b []byte) {
		chunks, err := DecodeIndex(b)
		if err != nil {
			if !errors.Is(err, ErrMalformedIndex) {
				t.Fatalf("error %v is not ErrMalformedIndex", err)
			}
			return
		}
		if !bytes.Equal(EncodeIndex(chunks), b) {
			t.Fatalf("decoded index does not re-encode to its input")
		}
	})
}
