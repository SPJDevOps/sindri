package xet

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Shard layout, from xet-core's metadata_shard module. Every record is 48
// bytes: the header, each file term, each verification entry, the metadata
// extension, each CAS-info header and each CAS chunk.
const (
	shardRecordSize = 48
	shardVersion    = 2

	fileFlagVerification = 1 << 31
	fileFlagMetadataExt  = 1 << 30
)

// shardTag is MDB_SHARD_HEADER_TAG.
var shardTag = [32]byte{
	'H', 'F', 'R', 'e', 'p', 'o', 'M', 'e', 't', 'a', 'D', 'a', 't', 'a', 0, 85,
	105, 103, 69, 106, 123, 129, 87, 131, 165, 189, 217, 92, 205, 209, 74, 169,
}

// Term is one FileDataSequenceEntry: a run of chunks of one xorb that makes up
// part of a file.
type Term struct {
	XorbHash      Hash
	ChunkStart    uint32 // chunk_index_start
	ChunkEnd      uint32 // chunk_index_end, exclusive
	UnpackedBytes uint32 // unpacked_segment_bytes
}

// FileInfo is one file reconstruction in a shard.
type FileInfo struct {
	Hash  Hash
	Terms []Term
	// Verification holds one range hash per term; nil when the file's
	// verification flag is unset.
	Verification []Hash
	// SHA256 is the file's SHA-256 in plain byte order, from the metadata
	// extension; nil when the extension is absent.
	SHA256 *[32]byte
}

// CASChunk is one XorbChunkSequenceEntry, without its flags field.
type CASChunk struct {
	Hash          Hash
	ByteStart     uint32 // chunk_byte_range_start
	UnpackedBytes uint32 // unpacked_segment_bytes
}

// CASInfo describes one xorb the shard's files refer to.
//
// CASChunk omits the per-chunk flags the format carries; nothing here uses them.
type CASInfo struct {
	Hash   Hash
	Chunks []CASChunk
	// NumBytesInXorb is num_bytes_in_xorb: the xorb's uncompressed size as the
	// client wrote it. Nothing in parsing checks it against the chunks.
	NumBytesInXorb uint32
	// NumBytesOnDisk is num_bytes_on_disk. Clients always write 0 here
	// (xet-core XorbChunkSequenceHeader::new), so it carries no information:
	// never compare it with a staged size. Unchecked here.
	NumBytesOnDisk uint32
}

// Shard is a parsed upload shard. Parsing checks structure only; no hash in it
// has been compared with anything.
type Shard struct {
	Files []FileInfo
	Xorbs []CASInfo
}

// shardReader walks the shard bytes. Every read is bounds-checked.
type shardReader struct {
	b   []byte
	off int
}

func (r *shardReader) remaining() int { return len(r.b) - r.off }

// record returns the next 48-byte record.
func (r *shardReader) record(what string) ([]byte, error) {
	if r.remaining() < shardRecordSize {
		return nil, fmt.Errorf("%w: truncated %s at offset %d", ErrMalformedShard, what, r.off)
	}
	rec := r.b[r.off : r.off+shardRecordSize]
	r.off += shardRecordSize
	return rec, nil
}

// records returns n further records, checking n against the bytes left
// before anything is sized by it.
func (r *shardReader) records(n uint32, what string) ([]byte, error) {
	// n is a u32 and a shard is at most 64 MiB, so this cannot overflow an int.
	if int64(n) > int64(r.remaining())/shardRecordSize {
		return nil, fmt.Errorf("%w: %d %s entries need more bytes than the %d left", ErrMalformedShard, n, what, r.remaining())
	}
	size := int(int64(n)) * shardRecordSize
	out := r.b[r.off : r.off+size]
	r.off += size
	return out, nil
}

func isBookend(rec []byte) bool {
	for _, c := range rec[:len(Hash{})] {
		if c != 0xff {
			return false
		}
	}
	return true
}

// shardBuild accumulates a parse. With fill unset it only validates and
// counts, and allocates nothing. With fill set, the slabs were allocated at
// the counted sizes, so every append stays within capacity.
type shardBuild struct {
	fill bool

	nFiles, nTerms, nVerifs, nSHAs, nXorbs, nChunks int

	files  []FileInfo
	terms  []Term
	verifs []Hash
	shas   [][32]byte
	xorbs  []CASInfo
	chunks []CASChunk
}

// ParseShard reads a shard as a client uploads it: header, file-info section
// ending in a bookend, CAS-info section ending in a bookend, and nothing
// after. The footer is not allowed. At most MaxShardSize bytes are read.
//
// The input is parsed twice over the same bytes. The first pass validates the
// whole structure and counts what it finds without allocating; the second
// allocates every result slice at its exact size and fills it. A hostile shard
// of millions of tiny records therefore costs about its own size in results,
// not the several times that append growth would.
func ParseShard(r io.Reader) (Shard, error) {
	data, err := readBounded(io.LimitReader(r, MaxShardSize+1))
	if err != nil {
		return Shard{}, fmt.Errorf("reading shard: %w", err)
	}
	if len(data) > MaxShardSize {
		return Shard{}, fmt.Errorf("%w: shard exceeds %d bytes", ErrLimit, MaxShardSize)
	}

	var counts shardBuild
	if err := parseShardPass(data, &counts); err != nil {
		return Shard{}, err
	}
	b := shardBuild{
		fill:   true,
		files:  make([]FileInfo, 0, counts.nFiles),
		terms:  make([]Term, 0, counts.nTerms),
		verifs: make([]Hash, 0, counts.nVerifs),
		shas:   make([][32]byte, 0, counts.nSHAs),
		xorbs:  make([]CASInfo, 0, counts.nXorbs),
		chunks: make([]CASChunk, 0, counts.nChunks),
	}
	if err := parseShardPass(data, &b); err != nil {
		return Shard{}, err
	}
	return Shard{Files: b.files, Xorbs: b.xorbs}, nil
}

// readBounded reads in blocks that start small and double up to
// shardReadBlockMax, so a small shard does not pay for a large block.
const (
	shardReadBlockMin = 16 << 10
	shardReadBlockMax = 1 << 20
)

// readBounded reads r to the end into blocks and joins them once into a buffer
// of exactly the input's length. Growing one buffer by doubling costs about
// three times the input in total allocation; this costs two.
func readBounded(r io.Reader) ([]byte, error) {
	var blocks [][]byte
	total := 0
	size := shardReadBlockMin
	for {
		block := make([]byte, size)
		size = min(size*2, shardReadBlockMax)
		n, err := io.ReadFull(r, block)
		if n > 0 {
			blocks = append(blocks, block[:n])
			total += n
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading block %d: %w", len(blocks), err)
		}
	}
	if len(blocks) == 1 {
		return blocks[0], nil
	}
	out := make([]byte, 0, total)
	for _, b := range blocks {
		out = append(out, b...)
	}
	return out, nil
}

func parseShardPass(data []byte, b *shardBuild) error {
	sr := &shardReader{b: data}

	hdr, err := sr.record("header")
	if err != nil {
		return err
	}
	if !bytes.Equal(hdr[:32], shardTag[:]) {
		return fmt.Errorf("%w: wrong header tag", ErrMalformedShard)
	}
	if v := binary.LittleEndian.Uint64(hdr[32:]); v != shardVersion {
		return fmt.Errorf("%w: header version %d, want %d", ErrMalformedShard, v, shardVersion)
	}
	if fs := binary.LittleEndian.Uint64(hdr[40:]); fs != 0 {
		return fmt.Errorf("%w: footer size %d, an uploaded shard has no footer", ErrMalformedShard, fs)
	}

	for {
		more, err := sr.fileInfo(b)
		if err != nil {
			return fmt.Errorf("file %d: %w", b.nFiles, err)
		}
		if !more {
			break
		}
	}
	for {
		more, err := sr.casInfo(b)
		if err != nil {
			return fmt.Errorf("xorb %d: %w", b.nXorbs, err)
		}
		if !more {
			break
		}
	}
	if n := sr.remaining(); n != 0 {
		return fmt.Errorf("%w: %d bytes after the CAS-info bookend", ErrMalformedShard, n)
	}
	return nil
}

// fileInfo reads one file block; more is false at the bookend.
func (r *shardReader) fileInfo(b *shardBuild) (more bool, err error) {
	rec, err := r.record("file header")
	if err != nil {
		return false, err
	}
	if isBookend(rec) {
		return false, nil
	}
	var file FileInfo
	file.Hash = Hash(rec[:32])
	flags := binary.LittleEndian.Uint32(rec[32:])
	n := binary.LittleEndian.Uint32(rec[36:])

	terms, err := r.records(n, "term")
	if err != nil {
		return false, err
	}
	for i := range int(n) {
		t := terms[i*shardRecordSize:]
		term := Term{
			XorbHash:      Hash(t[:32]),
			UnpackedBytes: binary.LittleEndian.Uint32(t[36:]),
			ChunkStart:    binary.LittleEndian.Uint32(t[40:]),
			ChunkEnd:      binary.LittleEndian.Uint32(t[44:]),
		}
		if term.ChunkStart >= term.ChunkEnd {
			return false, fmt.Errorf("%w: term %d has chunk range [%d,%d)",
				ErrMalformedShard, i, term.ChunkStart, term.ChunkEnd)
		}
		if b.fill {
			b.terms = append(b.terms, term)
		}
	}
	if n > 0 && b.fill {
		end := len(b.terms)
		file.Terms = b.terms[end-int(n) : end : end]
	}
	b.nTerms += int(n)
	if flags&fileFlagVerification != 0 {
		// One verification entry per term, so the count is n, already bounded.
		vs, err := r.records(n, "verification")
		if err != nil {
			return false, err
		}
		b.nVerifs += int(n)
		if b.fill {
			start := len(b.verifs)
			for i := range int(n) {
				b.verifs = append(b.verifs, Hash(vs[i*shardRecordSize:][:32]))
			}
			// A flagged file with no terms still has a non-nil, empty slice.
			file.Verification = b.verifs[start:len(b.verifs):len(b.verifs)]
		}
	}
	if flags&fileFlagMetadataExt != 0 {
		ext, err := r.record("metadata extension")
		if err != nil {
			return false, err
		}
		b.nSHAs++
		if b.fill {
			var sum [32]byte
			for g := range 4 {
				for i := range 8 {
					sum[g*8+i] = ext[g*8+7-i]
				}
			}
			b.shas = append(b.shas, sum)
			file.SHA256 = &b.shas[len(b.shas)-1]
		}
	}
	b.nFiles++
	if b.fill {
		b.files = append(b.files, file)
	}
	return true, nil
}

// casInfo reads one CAS-info block; more is false at the bookend.
func (r *shardReader) casInfo(b *shardBuild) (more bool, err error) {
	rec, err := r.record("CAS-info header")
	if err != nil {
		return false, err
	}
	if isBookend(rec) {
		return false, nil
	}
	x := CASInfo{
		Hash:           Hash(rec[:32]),
		NumBytesInXorb: binary.LittleEndian.Uint32(rec[40:]),
		NumBytesOnDisk: binary.LittleEndian.Uint32(rec[44:]),
	}
	n := binary.LittleEndian.Uint32(rec[36:])
	if n > MaxXorbChunks {
		return false, fmt.Errorf("%w: CAS-info entry lists %d chunks, at most %d", ErrLimit, n, MaxXorbChunks)
	}
	chunks, err := r.records(n, "chunk")
	if err != nil {
		return false, err
	}
	b.nChunks += int(n)
	if b.fill {
		start := len(b.chunks)
		for i := range int(n) {
			c := chunks[i*shardRecordSize:]
			b.chunks = append(b.chunks, CASChunk{
				Hash:          Hash(c[:32]),
				ByteStart:     binary.LittleEndian.Uint32(c[32:]),
				UnpackedBytes: binary.LittleEndian.Uint32(c[36:]),
			})
		}
		x.Chunks = b.chunks[start:len(b.chunks):len(b.chunks)]
		b.xorbs = append(b.xorbs, x)
	}
	b.nXorbs++
	return true, nil
}
