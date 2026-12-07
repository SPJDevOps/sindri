package xet

import (
	"context"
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
// payload, 8 + CompressedSize bytes at Offset. Hash is the chunk hash the
// decoded bytes must have.
type ChunkRead struct {
	Xorb             Hash
	Hash             Hash
	Offset           int64
	CompressedSize   uint32
	UncompressedSize uint32
	Scheme           Scheme
}

// TermRead is one verified term of a plan: chunks [Start, End) of a staged
// xorb.
type TermRead struct {
	Xorb       Hash
	Start, End uint32
}

// Chunk-step budgets. A chunk step is one chunk of one term, counting a
// repeated term each time it is followed.
const (
	// MaxFileChunks bounds the chunk steps of one file: 2^25, twice what a 1 TiB
	// file needs at the 64 KiB target chunk size.
	MaxFileChunks = 1 << 25
	// MaxShardChunks is the budget for all files of one shard, 2^26. PlanFile
	// reports each file's steps in FilePlan.Chunks; the handler sums them and
	// refuses a shard over this budget.
	MaxShardChunks = 1 << 26
)

// FilePlan is a verified plan to rebuild one file. It holds one entry per
// term, never one per chunk, so its memory is bounded by the shard's size
// whatever the terms repeat.
type FilePlan struct {
	// Terms are the file's terms in order.
	Terms []TermRead
	// Size is the rebuilt file's length in bytes.
	Size int64
	// Chunks is the chunk-step count: chunks summed over all terms, repeats
	// counted each time. Sum it over a shard's files against MaxShardChunks.
	Chunks int64
	// xorbs holds the referenced staged xorbs, copied from the caller's map.
	// Their Chunks slices are shared and must not be mutated.
	xorbs map[Hash]StagedXorb
}

// Reads yields every chunk read of the file in order, computed from the terms
// and the staged indexes. It allocates nothing per chunk.
func (p FilePlan) Reads(yield func(ChunkRead) bool) {
	for _, t := range p.Terms {
		x := p.xorbs[t.Xorb]
		for _, c := range x.Chunks[t.Start:t.End] {
			if !yield(ChunkRead{
				Xorb: x.Hash, Hash: c.Hash, Offset: c.Offset, CompressedSize: c.CompressedSize,
				UncompressedSize: c.UncompressedSize, Scheme: c.Scheme,
			}) {
				return
			}
		}
	}
}

// TermReads is one term of a plan with its place in the xorb blob: the chunks
// of a term are contiguous, so a reader fetches [Offset, Offset+Length) once and
// decodes its chunks one after another.
type TermReads struct {
	Term TermRead
	// Offset is where the term's first chunk header starts in the xorb blob.
	Offset int64
	// Length is the bytes from Offset to the end of the term's last chunk, which
	// the layout check bounded by the blob's size.
	Length int64
	xorb   Hash
	chunks []XorbChunk
}

// Len is the number of chunks of the term.
func (t TermReads) Len() int { return len(t.chunks) }

// At is the i-th chunk read of the term.
func (t TermReads) At(i int) ChunkRead {
	c := t.chunks[i]
	return ChunkRead{
		Xorb: t.xorb, Hash: c.Hash, Offset: c.Offset, CompressedSize: c.CompressedSize,
		UncompressedSize: c.UncompressedSize, Scheme: c.Scheme,
	}
}

// TermReads yields every term of the file in order with its single byte range.
// It allocates nothing per chunk.
func (p FilePlan) TermReads(yield func(TermReads) bool) {
	for _, t := range p.Terms {
		x := p.xorbs[t.Xorb]
		chunks := x.Chunks[t.Start:t.End]
		last := chunks[len(chunks)-1]
		first := chunks[0]
		if !yield(TermReads{
			Term: t, Offset: first.Offset, Length: last.Offset + ChunkHeaderSize + int64(last.CompressedSize) - first.Offset,
			xorb: x.Hash, chunks: chunks,
		}) {
			return
		}
	}
}

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadReconstruction, fmt.Sprintf(format, args...))
}

// CheckLayout verifies the index fits the blob: offsets are non-negative and
// every chunk, header included, ends at or before the next chunk (or the
// blob's end), so no read reaches into a neighbour or past the blob. A caller
// runs it once per xorb when it decodes the index, before PlanFile, which relies
// on it and does not repeat it per file.
func (x StagedXorb) CheckLayout() error {
	if x.Size < 0 {
		return refuse("xorb %s has a negative size", x.Hash)
	}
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

// termKey identifies a chunk range of a xorb.
type termKey struct {
	xorb       Hash
	start, end uint32
}

// maxFileTerms bounds a file's term count: the most FileDataSequenceEntry
// records (and their verification entries) that fit in a shard.
const maxFileTerms = MaxShardSize / 48

// termCheck is what a distinct term range verifies to.
type termCheck struct {
	size         int64
	verification Hash
}

// PlanFile checks one file of an untrusted shard against the xorbs the actor
// staged and returns the plan that rebuilds it. Terms may overlap and repeat.
// Every verification hash and the file hash are recomputed; none is trusted.
// A file with no terms is refused: a Xet file must have content. maxSize
// bounds the rebuilt size, and MaxFileChunks the chunk steps. Memory is O(terms
// plus distinct ranges), never O(chunks of the file). Every xorb in xorbs must
// have passed StagedXorb.CheckLayout.
func PlanFile(f FileInfo, xorbs map[Hash]StagedXorb, maxSize int64) (FilePlan, error) {
	return planFile(f, xorbs, planLimits{maxSize: maxSize, maxTerms: maxFileTerms, maxChunks: MaxFileChunks})
}

// PlanFileContext is PlanFile that looks at ctx every cancelCheckSteps chunk
// steps and stops with its error once it ends.
func PlanFileContext(ctx context.Context, f FileInfo, xorbs map[Hash]StagedXorb, maxSize int64) (FilePlan, error) {
	return planFile(f, xorbs, planLimits{maxSize: maxSize, maxTerms: maxFileTerms, maxChunks: MaxFileChunks, check: ctx.Err})
}

// planLimits are PlanFile's bounds; tests pass smaller ones.
type planLimits struct {
	maxSize   int64
	maxTerms  int
	maxChunks int64
	// check, when set, is called every cancelCheckSteps chunk steps; an error
	// stops the plan.
	check func() error
}

// cancelCheckSteps is how many chunk steps PlanFileContext follows between
// looks at its context.
const cancelCheckSteps = 4096

func planFile(f FileInfo, xorbs map[Hash]StagedXorb, lim planLimits) (FilePlan, error) {
	if len(f.Terms) == 0 {
		return FilePlan{}, refuse("file has no terms")
	}
	if len(f.Verification) != len(f.Terms) {
		return FilePlan{}, refuse("file has %d terms but %d verification entries", len(f.Terms), len(f.Verification))
	}
	if len(f.Terms) > lim.maxTerms {
		return FilePlan{}, refuse("file has %d terms, more than %d", len(f.Terms), lim.maxTerms)
	}
	ranges := make(map[termKey]termCheck)
	plan := FilePlan{Terms: make([]TermRead, 0, len(f.Terms)), xorbs: make(map[Hash]StagedXorb)}
	var hashes []Hash
	var nextCheck int64
	var fh FileHashStream
	for i, t := range f.Terms {
		x, ok := xorbs[t.XorbHash]
		if !ok {
			return FilePlan{}, refuse("term %d names xorb %s, which is not staged", i, t.XorbHash)
		}
		if x.Hash != t.XorbHash {
			return FilePlan{}, refuse("staged xorb filed under %s is %s", t.XorbHash, x.Hash)
		}
		if t.ChunkStart >= t.ChunkEnd || uint64(t.ChunkEnd) > uint64(len(x.Chunks)) {
			return FilePlan{}, refuse("term %d range [%d,%d) is outside xorb %s's %d chunks",
				i, t.ChunkStart, t.ChunkEnd, x.Hash, len(x.Chunks))
		}
		plan.Chunks += int64(t.ChunkEnd - t.ChunkStart)
		if plan.Chunks > lim.maxChunks {
			return FilePlan{}, refuse("file follows more than %d chunks", lim.maxChunks)
		}
		if lim.check != nil && plan.Chunks >= nextCheck {
			nextCheck = plan.Chunks + cancelCheckSteps
			if err := lim.check(); err != nil {
				return FilePlan{}, fmt.Errorf("planning a file: %w", err)
			}
		}
		plan.xorbs[x.Hash] = x
		chunks := x.Chunks[t.ChunkStart:t.ChunkEnd]
		key := termKey{x.Hash, t.ChunkStart, t.ChunkEnd}
		tc, seen := ranges[key]
		if !seen {
			hashes = hashes[:0]
			for _, c := range chunks {
				tc.size += int64(c.UncompressedSize)
				hashes = append(hashes, c.Hash)
			}
			tc.verification = VerificationHash(hashes)
			ranges[key] = tc
		}
		if tc.size != int64(t.UnpackedBytes) {
			return FilePlan{}, refuse("term %d says %d bytes, its chunks hold %d", i, t.UnpackedBytes, tc.size)
		}
		if tc.verification != f.Verification[i] {
			return FilePlan{}, refuse("term %d verification hash does not match its chunks", i)
		}
		plan.Size += tc.size
		if plan.Size > lim.maxSize {
			return FilePlan{}, refuse("file exceeds %d bytes", lim.maxSize)
		}
		for _, c := range chunks {
			fh.Add(ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)})
		}
		plan.Terms = append(plan.Terms, TermRead{Xorb: x.Hash, Start: t.ChunkStart, End: t.ChunkEnd})
	}
	if fh.Root() != f.Hash {
		return FilePlan{}, refuse("file hash does not match its chunks")
	}
	return plan, nil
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
// and scheme, checks that the decoded bytes hash to want.Hash, and returns them. It reads at most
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
	if ChunkHash(data) != want.Hash {
		return nil, refuse("chunk at %d of xorb %s does not hash to its index entry", want.Offset, want.Xorb)
	}
	return data, nil
}
