package xet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// ErrMalformedIndex reports a chunk index that DecodeIndex refuses.
var ErrMalformedIndex = errors.New("malformed xorb chunk index")

const (
	// indexVersion is byte 0 of an encoded index.
	indexVersion = 1
	// indexRecordSize is one chunk's record: hash (32), offset (8),
	// compressed size (4), uncompressed size (4), scheme (1).
	indexRecordSize = 32 + 8 + 4 + 4 + 1
)

// EncodeIndex serializes a parsed xorb's chunks into the compact index stored
// beside a staged xorb: a version byte, then one fixed-size little-endian
// record per chunk. A later read uses it to find chunk i at its Offset.
func EncodeIndex(chunks []XorbChunk) []byte {
	b := make([]byte, 1+len(chunks)*indexRecordSize)
	b[0] = indexVersion
	for i, c := range chunks {
		r := b[1+i*indexRecordSize:]
		copy(r[:32], c.Hash[:])
		binary.LittleEndian.PutUint64(r[32:], uint64(c.Offset)) //nolint:gosec // G115: a negative offset encodes huge and DecodeIndex refuses it
		binary.LittleEndian.PutUint32(r[40:], c.CompressedSize)
		binary.LittleEndian.PutUint32(r[44:], c.UncompressedSize)
		r[48] = byte(c.Scheme)
	}
	return b
}

// DecodeIndex parses an index and trusts nothing in it: the version, the
// length, the chunk count, strictly increasing offsets, and each chunk's sizes
// and scheme are checked. Every refusal wraps ErrMalformedIndex.
func DecodeIndex(b []byte) ([]XorbChunk, error) {
	if len(b) == 0 || b[0] != indexVersion {
		return nil, fmt.Errorf("%w: unsupported version", ErrMalformedIndex)
	}
	body := b[1:]
	if len(body)%indexRecordSize != 0 {
		return nil, fmt.Errorf("%w: length %d is not 1 + n*%d", ErrMalformedIndex, len(b), indexRecordSize)
	}
	n := len(body) / indexRecordSize
	if n > MaxXorbChunks {
		return nil, fmt.Errorf("%w: %d chunks exceeds %d", ErrMalformedIndex, n, MaxXorbChunks)
	}
	chunks := make([]XorbChunk, n)
	for i := range chunks {
		r := body[i*indexRecordSize:]
		off := binary.LittleEndian.Uint64(r[32:])
		if off > math.MaxInt64 {
			return nil, fmt.Errorf("%w: chunk %d offset out of range", ErrMalformedIndex, i)
		}
		c := XorbChunk{
			Offset:           int64(off),
			CompressedSize:   binary.LittleEndian.Uint32(r[40:]),
			UncompressedSize: binary.LittleEndian.Uint32(r[44:]),
			Scheme:           Scheme(r[48]),
		}
		copy(c.Hash[:], r[:32])
		if i > 0 && c.Offset <= chunks[i-1].Offset {
			return nil, fmt.Errorf("%w: chunk %d offset %d does not follow %d",
				ErrMalformedIndex, i, c.Offset, chunks[i-1].Offset)
		}
		if c.UncompressedSize == 0 || c.UncompressedSize > MaxChunkSize {
			return nil, fmt.Errorf("%w: chunk %d uncompressed size %d", ErrMalformedIndex, i, c.UncompressedSize)
		}
		if c.CompressedSize > MaxCompressedChunkSize {
			return nil, fmt.Errorf("%w: chunk %d compressed size %d", ErrMalformedIndex, i, c.CompressedSize)
		}
		if c.Scheme > SchemeByteGroup4LZ4 {
			return nil, fmt.Errorf("%w: chunk %d unknown scheme %d", ErrMalformedIndex, i, c.Scheme)
		}
		chunks[i] = c
	}
	return chunks, nil
}
