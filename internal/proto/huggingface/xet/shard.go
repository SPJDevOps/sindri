package xet

import (
	"bytes"
	"encoding/binary"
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

// CASChunk is one XorbChunkSequenceEntry.
type CASChunk struct {
	Hash          Hash
	ByteStart     uint32 // chunk_byte_range_start
	UnpackedBytes uint32 // unpacked_segment_bytes
}

// CASInfo describes one xorb the shard's files refer to.
type CASInfo struct {
	Hash   Hash
	Chunks []CASChunk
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

// ParseShard reads a shard as a client uploads it: header, file-info section
// ending in a bookend, CAS-info section ending in a bookend, and nothing
// after. The footer is not allowed. At most MaxShardSize bytes are read.
func ParseShard(r io.Reader) (Shard, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxShardSize+1))
	if err != nil {
		return Shard{}, fmt.Errorf("reading shard: %w", err)
	}
	if len(data) > MaxShardSize {
		return Shard{}, fmt.Errorf("%w: shard exceeds %d bytes", ErrLimit, MaxShardSize)
	}
	sr := &shardReader{b: data}

	hdr, err := sr.record("header")
	if err != nil {
		return Shard{}, err
	}
	if !bytes.Equal(hdr[:32], shardTag[:]) {
		return Shard{}, fmt.Errorf("%w: wrong header tag", ErrMalformedShard)
	}
	if v := binary.LittleEndian.Uint64(hdr[32:]); v != shardVersion {
		return Shard{}, fmt.Errorf("%w: header version %d, want %d", ErrMalformedShard, v, shardVersion)
	}
	if fs := binary.LittleEndian.Uint64(hdr[40:]); fs != 0 {
		return Shard{}, fmt.Errorf("%w: footer size %d, an uploaded shard has no footer", ErrMalformedShard, fs)
	}

	var shard Shard
	for {
		file, more, err := sr.fileInfo()
		if err != nil {
			return Shard{}, fmt.Errorf("file %d: %w", len(shard.Files), err)
		}
		if !more {
			break
		}
		shard.Files = append(shard.Files, file)
	}
	for {
		x, more, err := sr.casInfo()
		if err != nil {
			return Shard{}, fmt.Errorf("xorb %d: %w", len(shard.Xorbs), err)
		}
		if !more {
			break
		}
		shard.Xorbs = append(shard.Xorbs, x)
	}
	if n := sr.remaining(); n != 0 {
		return Shard{}, fmt.Errorf("%w: %d bytes after the CAS-info bookend", ErrMalformedShard, n)
	}
	return shard, nil
}

// fileInfo reads one file block; more is false at the bookend.
func (r *shardReader) fileInfo() (file FileInfo, more bool, err error) {
	rec, err := r.record("file header")
	if err != nil {
		return FileInfo{}, false, err
	}
	if isBookend(rec) {
		return FileInfo{}, false, nil
	}
	file.Hash = Hash(rec[:32])
	flags := binary.LittleEndian.Uint32(rec[32:])
	n := binary.LittleEndian.Uint32(rec[36:])

	terms, err := r.records(n, "term")
	if err != nil {
		return FileInfo{}, false, err
	}
	file.Terms = make([]Term, n)
	for i := range file.Terms {
		t := terms[i*shardRecordSize:]
		file.Terms[i] = Term{
			XorbHash:      Hash(t[:32]),
			UnpackedBytes: binary.LittleEndian.Uint32(t[36:]),
			ChunkStart:    binary.LittleEndian.Uint32(t[40:]),
			ChunkEnd:      binary.LittleEndian.Uint32(t[44:]),
		}
		if file.Terms[i].ChunkStart >= file.Terms[i].ChunkEnd {
			return FileInfo{}, false, fmt.Errorf("%w: term %d has chunk range [%d,%d)",
				ErrMalformedShard, i, file.Terms[i].ChunkStart, file.Terms[i].ChunkEnd)
		}
	}
	if flags&fileFlagVerification != 0 {
		// One verification entry per term, so the count is n, already bounded.
		vs, err := r.records(n, "verification")
		if err != nil {
			return FileInfo{}, false, err
		}
		file.Verification = make([]Hash, n)
		for i := range file.Verification {
			file.Verification[i] = Hash(vs[i*shardRecordSize:][:32])
		}
	}
	if flags&fileFlagMetadataExt != 0 {
		ext, err := r.record("metadata extension")
		if err != nil {
			return FileInfo{}, false, err
		}
		var sum [32]byte
		for g := range 4 {
			for i := range 8 {
				sum[g*8+i] = ext[g*8+7-i]
			}
		}
		file.SHA256 = &sum
	}
	return file, true, nil
}

// casInfo reads one CAS-info block; more is false at the bookend.
func (r *shardReader) casInfo() (x CASInfo, more bool, err error) {
	rec, err := r.record("CAS-info header")
	if err != nil {
		return CASInfo{}, false, err
	}
	if isBookend(rec) {
		return CASInfo{}, false, nil
	}
	x.Hash = Hash(rec[:32])
	n := binary.LittleEndian.Uint32(rec[36:])
	if n > MaxXorbChunks {
		return CASInfo{}, false, fmt.Errorf("%w: CAS-info entry lists %d chunks, at most %d", ErrLimit, n, MaxXorbChunks)
	}
	chunks, err := r.records(n, "chunk")
	if err != nil {
		return CASInfo{}, false, err
	}
	x.Chunks = make([]CASChunk, n)
	for i := range x.Chunks {
		c := chunks[i*shardRecordSize:]
		x.Chunks[i] = CASChunk{
			Hash:          Hash(c[:32]),
			ByteStart:     binary.LittleEndian.Uint32(c[32:]),
			UnpackedBytes: binary.LittleEndian.Uint32(c[36:]),
		}
	}
	return x, true, nil
}
