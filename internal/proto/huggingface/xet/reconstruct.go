package xet

import (
	"errors"
	"fmt"
	"io"
)

// ErrBadReconstruction means a shard's file or CAS info does not match the
// xorbs the client staged, or cannot be read back safely.
var ErrBadReconstruction = errors.New("xet reconstruction refused")

// StagedXorb is a xorb this actor staged: the decoded chunk index and the
// serialized blob's size. Sindri wrote the index, but PlanFile still bounds
// checks it.
type StagedXorb struct {
	Hash Hash
	// Size is the blob's length in bytes, headers included.
	Size   int64
	Chunks []XorbChunk
}

// ChunkRead is one bounded range read of a staged xorb: the chunk's header and
// payload, 8 + CompressedSize bytes at Offset.
type ChunkRead struct {
	Xorb             Hash
	Offset           int64
	CompressedSize   uint32
	UncompressedSize uint32
	Scheme           Scheme
}

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadReconstruction, fmt.Sprintf(format, args...))
}

// checkLayout verifies the index fits the blob: offsets are non-negative and
// every chunk, header included, ends at or before the next chunk (or the
// blob's end), so no read reaches into a neighbour or past the blob.
func (x StagedXorb) checkLayout() error {
	for i, c := range x.Chunks {
		if c.Offset < 0 {
			return refuse("xorb %s chunk %d has a negative offset", x.Hash, i)
		}
		limit := x.Size
		if i+1 < len(x.Chunks) {
			limit = x.Chunks[i+1].Offset
		}
		if c.Offset > limit-ChunkHeaderSize || limit-c.Offset-ChunkHeaderSize < int64(c.CompressedSize) {
			return refuse("xorb %s chunk %d at %d with %d stored bytes overruns its bound %d",
				x.Hash, i, c.Offset, c.CompressedSize, limit)
		}
	}
	return nil
}

// PlanFile checks one file of an untrusted shard against the xorbs the actor
// staged and returns the chunk reads that rebuild it, in order, and its size.
// Terms may overlap and repeat. Every verification hash and the file hash are
// recomputed; none is trusted. A file with no terms is refused: a Xet file
// must have content. maxSize bounds the rebuilt size.
func PlanFile(f FileInfo, xorbs map[Hash]StagedXorb, maxSize int64) (reads []ChunkRead, size int64, err error) {
	if len(f.Terms) == 0 {
		return nil, 0, refuse("file has no terms")
	}
	if len(f.Verification) != len(f.Terms) {
		return nil, 0, refuse("file has %d terms but %d verification entries", len(f.Terms), len(f.Verification))
	}
	checked := make(map[Hash]bool)
	var refs []ChunkRef
	var hashes []Hash
	for i, t := range f.Terms {
		x, ok := xorbs[t.XorbHash]
		if !ok {
			return nil, 0, refuse("term %d names xorb %s, which is not staged", i, t.XorbHash)
		}
		if x.Hash != t.XorbHash {
			return nil, 0, refuse("staged xorb filed under %s is %s", t.XorbHash, x.Hash)
		}
		if !checked[x.Hash] {
			if err := x.checkLayout(); err != nil {
				return nil, 0, err
			}
			checked[x.Hash] = true
		}
		if t.ChunkStart >= t.ChunkEnd || uint64(t.ChunkEnd) > uint64(len(x.Chunks)) {
			return nil, 0, refuse("term %d range [%d,%d) is outside xorb %s's %d chunks",
				i, t.ChunkStart, t.ChunkEnd, x.Hash, len(x.Chunks))
		}
		var sum int64
		hashes = hashes[:0]
		for _, c := range x.Chunks[t.ChunkStart:t.ChunkEnd] {
			sum += int64(c.UncompressedSize)
			size += int64(c.UncompressedSize)
			if size > maxSize {
				return nil, 0, refuse("file exceeds %d bytes", maxSize)
			}
			hashes = append(hashes, c.Hash)
			refs = append(refs, ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)})
			reads = append(reads, ChunkRead{
				Xorb: x.Hash, Offset: c.Offset, CompressedSize: c.CompressedSize,
				UncompressedSize: c.UncompressedSize, Scheme: c.Scheme,
			})
		}
		if sum != int64(t.UnpackedBytes) {
			return nil, 0, refuse("term %d says %d bytes, its chunks hold %d", i, t.UnpackedBytes, sum)
		}
		if VerificationHash(hashes) != f.Verification[i] {
			return nil, 0, refuse("term %d verification hash does not match its chunks", i)
		}
	}
	if FileHash(refs) != f.Hash {
		return nil, 0, refuse("file hash does not match its chunks")
	}
	return reads, size, nil
}

// CheckCASInfo checks that a shard's CAS-info entry for a staged xorb agrees
// with the staged index: the same chunks, and NumBytesInXorb equal to the
// uncompressed total. NumBytesOnDisk is ignored; clients write 0.
func CheckCASInfo(c CASInfo, x StagedXorb) error {
	if c.Hash != x.Hash {
		return refuse("CAS info names xorb %s, staged xorb is %s", c.Hash, x.Hash)
	}
	if len(c.Chunks) != len(x.Chunks) {
		return refuse("CAS info for xorb %s lists %d chunks, staged has %d", x.Hash, len(c.Chunks), len(x.Chunks))
	}
	var total int64
	for i, sc := range x.Chunks {
		if c.Chunks[i].Hash != sc.Hash {
			return refuse("CAS info for xorb %s differs from the staged index at chunk %d", x.Hash, i)
		}
		total += int64(sc.UncompressedSize)
	}
	if int64(c.NumBytesInXorb) != total {
		return refuse("CAS info for xorb %s says %d bytes, staged chunks hold %d", x.Hash, c.NumBytesInXorb, total)
	}
	return nil
}

// DecodeChunkAt reads one chunk (header and payload) from r, which must be
// positioned at want.Offset, checks that the header equals the index's sizes
// and scheme, and returns the decoded bytes. It reads at most
// 8 + want.CompressedSize bytes.
func DecodeChunkAt(r io.Reader, want ChunkRead) ([]byte, error) {
	var hdr [ChunkHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("reading chunk header at %d of xorb %s: %w", want.Offset, want.Xorb, err)
	}
	h, err := ParseChunkHeader(hdr)
	if err != nil {
		return nil, fmt.Errorf("chunk at %d of xorb %s: %w", want.Offset, want.Xorb, err)
	}
	if h.CompressedSize != want.CompressedSize || h.UncompressedSize != want.UncompressedSize || h.Scheme != want.Scheme {
		return nil, fmt.Errorf("%w: chunk at %d of xorb %s does not match its index entry", ErrMalformedXorb, want.Offset, want.Xorb)
	}
	payload := make([]byte, h.CompressedSize)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, fmt.Errorf("reading chunk payload at %d of xorb %s: %w", want.Offset, want.Xorb, err)
	}
	data, err := DecodeChunk(h, payload)
	if err != nil {
		return nil, fmt.Errorf("chunk at %d of xorb %s: %w", want.Offset, want.Xorb, err)
	}
	return data, nil
}
