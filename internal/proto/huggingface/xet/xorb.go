package xet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/pierrec/lz4/v4"
)

// Protocol limits (ADR 37). The chunk and count limits come from the Xet
// specification; the compressed bound follows xet-core's header validation.
const (
	// ChunkHeaderSize is the serialized size of a chunk header.
	ChunkHeaderSize = 8
	// MaxChunkSize is the largest uncompressed chunk, 128 KiB.
	MaxChunkSize = 128 << 10
	// MaxCompressedChunkSize bounds a chunk's stored bytes: xet-core rejects
	// a compressed length above twice MaxChunkSize.
	MaxCompressedChunkSize = 2 * MaxChunkSize
	// MaxXorbChunks is the most chunks a xorb may hold.
	MaxXorbChunks = 8192
	// MaxXorbUncompressed is the most uncompressed bytes a xorb may hold, 64 MiB.
	MaxXorbUncompressed = 64 << 20
	// MaxXorbSize is the largest serialized xorb: 64 MiB plus a header per
	// possible chunk.
	MaxXorbSize = MaxXorbUncompressed + MaxXorbChunks*ChunkHeaderSize
	// MaxShardSize is the largest shard accepted, 64 MiB.
	MaxShardSize = 64 << 20
)

// Scheme is a chunk compression type.
type Scheme uint8

// Chunk compression types.
const (
	// SchemeNone stores the chunk as is.
	SchemeNone Scheme = 0
	// SchemeLZ4 stores an LZ4 frame.
	SchemeLZ4 Scheme = 1
	// SchemeByteGroup4LZ4 stores an LZ4 frame of byte-grouped (4) data.
	SchemeByteGroup4LZ4 Scheme = 2
)

// ChunkHeader is a parsed 8-byte chunk header.
type ChunkHeader struct {
	Version          uint8
	CompressedSize   uint32
	Scheme           Scheme
	UncompressedSize uint32
}

// ParseChunkHeader parses and validates a chunk header: field order and
// little-endian 3-byte sizes follow xorb_chunk_format.rs.
func ParseChunkHeader(b [ChunkHeaderSize]byte) (ChunkHeader, error) {
	h := ChunkHeader{
		Version:          b[0],
		CompressedSize:   uint32(b[1]) | uint32(b[2])<<8 | uint32(b[3])<<16,
		Scheme:           Scheme(b[4]),
		UncompressedSize: uint32(b[5]) | uint32(b[6])<<8 | uint32(b[7])<<16,
	}
	if err := h.validate(); err != nil {
		return ChunkHeader{}, err
	}
	return h, nil
}

func (h ChunkHeader) validate() error {
	if h.Version != 0 {
		return fmt.Errorf("%w: chunk header version %d, want 0", ErrMalformedXorb, h.Version)
	}
	if h.Scheme > SchemeByteGroup4LZ4 {
		return fmt.Errorf("%w: unknown chunk compression type %d", ErrMalformedXorb, h.Scheme)
	}
	if h.UncompressedSize == 0 {
		return fmt.Errorf("%w: empty chunk", ErrMalformedXorb)
	}
	if h.UncompressedSize > MaxChunkSize {
		return fmt.Errorf("%w: chunk uncompressed size %d exceeds %d", ErrLimit, h.UncompressedSize, MaxChunkSize)
	}
	if h.CompressedSize > MaxCompressedChunkSize {
		return fmt.Errorf("%w: chunk compressed size %d exceeds %d", ErrLimit, h.CompressedSize, MaxCompressedChunkSize)
	}
	if h.Scheme == SchemeNone && h.CompressedSize != h.UncompressedSize {
		return fmt.Errorf("%w: stored chunk has compressed size %d but uncompressed size %d",
			ErrMalformedXorb, h.CompressedSize, h.UncompressedSize)
	}
	return nil
}

// DecodeChunk returns the uncompressed bytes of one chunk. The header is
// validated again, so it need not come from ParseChunkHeader. The output is
// exactly header.UncompressedSize bytes or an error is returned.
func DecodeChunk(header ChunkHeader, payload []byte) ([]byte, error) {
	if err := header.validate(); err != nil {
		return nil, err
	}
	if uint64(len(payload)) != uint64(header.CompressedSize) {
		return nil, fmt.Errorf("%w: chunk payload is %d bytes, header says %d",
			ErrMalformedXorb, len(payload), header.CompressedSize)
	}
	if header.Scheme == SchemeNone {
		return append([]byte(nil), payload...), nil
	}
	want := int(header.UncompressedSize)
	out, err := lz4Frame(payload, want)
	if err != nil {
		return nil, err
	}
	if header.Scheme == SchemeByteGroup4LZ4 {
		out = bg4Regroup(out)
	}
	return out, nil
}

// lz4Magic is the little-endian encoding of the standard LZ4 frame magic
// 0x184D2204. Legacy frames and leading skippable frames are refused.
var lz4Magic = [4]byte{0x04, 0x22, 0x4D, 0x18}

// lz4BDOffset is the offset of the block descriptor byte: magic, then FLG, then BD.
const lz4BDOffset = 5

// lz4Frame decodes an LZ4 frame that must hold exactly want bytes. The
// payload must be exactly one standard frame: pierrec/lz4's stream reader
// follows concatenated frames and buffers a whole block of the frame's declared
// maximum size, so it is not used. The frame is walked and each block decoded
// here, with lz4.UncompressBlock (independent blocks) or
// lz4.UncompressBlockWithDict, the preceding output of up to 64 KiB being the
// dictionary (linked blocks), into one buffer of want bytes. Memory is
// therefore bounded by want plus the payload whatever block maximum size the
// frame declares: hf_xet (lz4_flex) writes 64 KiB or 256 KiB, huggingface.js
// (lz4js) writes 4 MiB. A block that would decompress past want, or a total
// other than want, is ErrMalformedXorb.
//
// Frame, block and content checksums are not verified: every chunk's BLAKE3
// hash is checked against the xorb's declared hashes afterwards, which covers
// the decoded bytes.
func lz4Frame(payload []byte, want int) ([]byte, error) {
	if len(payload) < len(lz4Magic) || [4]byte(payload[:4]) != lz4Magic {
		return nil, fmt.Errorf("%w: lz4 payload does not start with the standard frame magic", ErrMalformedXorb)
	}
	bad := func(format string, args ...any) ([]byte, error) {
		return nil, fmt.Errorf("%w: lz4 frame: "+format, append([]any{ErrMalformedXorb}, args...)...)
	}
	if len(payload) < lz4BDOffset+1 {
		return bad("header is truncated")
	}
	flg, bd := payload[4], payload[lz4BDOffset]
	// FLG: bits 6-7 version (01), 5 block independence, 4 block checksum,
	// 3 content size, 2 content checksum, 1 reserved, 0 dictionary id.
	if flg>>6 != 1 || flg&0x02 != 0 {
		return bad("unsupported FLG byte %#04x", flg)
	}
	// BD: bit 7 and bits 0-3 are reserved; bits 4-6 are the block maximum
	// size index, 4 to 7 meaning 64 KiB, 256 KiB, 1 MiB and 4 MiB.
	if bd&0x8F != 0 {
		return bad("reserved bits set in the block descriptor")
	}
	idx := int(bd >> 4)
	if idx < 4 {
		return bad("block maximum size index %d, want 4 to 7 (64 KiB to 4 MiB)", idx)
	}
	maxBlock := 64 << 10 << (2 * (idx - 4))
	independent := flg&0x20 != 0
	off := lz4BDOffset + 1
	if flg&0x08 != 0 {
		off += 8
	}
	if flg&0x01 != 0 {
		off += 4
	}
	off++ // header checksum
	out := make([]byte, 0, want)
	for {
		if off+4 > len(payload) {
			return bad("truncated before the end mark")
		}
		word := binary.LittleEndian.Uint32(payload[off:])
		off += 4
		if word == 0 {
			break
		}
		size := int(word & 0x7FFFFFFF)
		if size > maxBlock {
			return bad("block of %d bytes exceeds the %d byte block maximum", size, maxBlock)
		}
		if size > len(payload)-off {
			return bad("truncated block")
		}
		block := payload[off : off+size]
		off += size
		if flg&0x10 != 0 {
			off += 4
		}
		if off > len(payload) {
			return bad("truncated block")
		}
		room := out[len(out):want]
		if word&0x80000000 != 0 {
			if size > len(room) {
				return bad("decodes to more than %d bytes, header says %d", want, want)
			}
			out = append(out, block...)
			continue
		}
		var dict []byte
		if !independent {
			dict = out[max(0, len(out)-64<<10):]
		}
		n, err := lz4.UncompressBlockWithDict(block, room, dict)
		if err != nil {
			return bad("block does not decode within %d bytes: %v", want, err)
		}
		out = out[:len(out)+n]
	}
	if flg&0x04 != 0 {
		off += 4
	}
	if off > len(payload) {
		return bad("truncated content checksum")
	}
	if off != len(payload) {
		return bad("%d bytes after the end of the frame", len(payload)-off)
	}
	if len(out) != want {
		return bad("decodes to %d bytes, header says %d", len(out), want)
	}
	return out, nil
}

// bg4Regroup inverts byte-grouping 4 (bg4_regroup in bg4.rs). Group g holds
// bytes g, g+4, g+8, ...; when the length is not a multiple of 4, the first
// len%4 groups are one byte longer.
func bg4Regroup(grouped []byte) []byte {
	n := len(grouped)
	out := make([]byte, n)
	base, rem := n/4, n%4
	start := 0
	for g := range 4 {
		size := base
		if g < rem {
			size++
		}
		for i := range size {
			out[4*i+g] = grouped[start+i]
		}
		start += size
	}
	return out
}

// Limits bounds ParseXorb. Tests may pass smaller values.
type Limits struct {
	// MaxChunks is the most chunks a xorb may hold.
	MaxChunks int
	// MaxUncompressed is the most uncompressed bytes in total.
	MaxUncompressed int64
	// MaxSerialized is the most serialized bytes, headers included.
	MaxSerialized int64
}

// DefaultLimits returns the protocol limits.
func DefaultLimits() Limits {
	return Limits{
		MaxChunks:       MaxXorbChunks,
		MaxUncompressed: MaxXorbUncompressed,
		MaxSerialized:   MaxXorbSize,
	}
}

// XorbChunk describes one chunk of a parsed xorb.
type XorbChunk struct {
	Hash Hash
	// Offset is the byte offset of the chunk's header in the serialized xorb.
	Offset           int64
	CompressedSize   uint32
	UncompressedSize uint32
	Scheme           Scheme
}

// Xorb is a parsed, fully decoded and hashed xorb.
type Xorb struct {
	// Hash is XorbHash of the chunk hashes and sizes. The caller compares it
	// with the hash the client claimed.
	Hash   Hash
	Chunks []XorbChunk
	// Size is the serialized length in bytes.
	Size int64
	// UncompressedSize is the sum of the chunks' uncompressed sizes.
	UncompressedSize int64
}

// ParseXorb reads a serialized xorb to EOF, decoding and hashing every chunk.
// It holds one chunk's bytes at a time. The body must end exactly after a
// chunk: no footer and no trailing bytes. It does not check the xorb hash.
func ParseXorb(r io.Reader, limits Limits) (Xorb, error) {
	var (
		xorb    Xorb
		refs    []ChunkRef
		payload = make([]byte, 0, MaxCompressedChunkSize)
		hdr     [ChunkHeaderSize]byte
	)
	for {
		n, err := io.ReadFull(r, hdr[:])
		if errors.Is(err, io.EOF) && n == 0 {
			break
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return Xorb{}, fmt.Errorf("%w: truncated chunk header at offset %d", ErrMalformedXorb, xorb.Size)
			}
			return Xorb{}, fmt.Errorf("reading chunk header at offset %d: %w", xorb.Size, err)
		}
		if len(xorb.Chunks) >= limits.MaxChunks {
			return Xorb{}, fmt.Errorf("%w: more than %d chunks", ErrLimit, limits.MaxChunks)
		}
		h, err := ParseChunkHeader(hdr)
		if err != nil {
			return Xorb{}, fmt.Errorf("chunk %d: %w", len(xorb.Chunks), err)
		}
		end := xorb.Size + ChunkHeaderSize + int64(h.CompressedSize)
		if end > limits.MaxSerialized {
			return Xorb{}, fmt.Errorf("%w: serialized xorb exceeds %d bytes", ErrLimit, limits.MaxSerialized)
		}
		if xorb.UncompressedSize+int64(h.UncompressedSize) > limits.MaxUncompressed {
			return Xorb{}, fmt.Errorf("%w: xorb uncompressed size exceeds %d bytes", ErrLimit, limits.MaxUncompressed)
		}
		payload = payload[:h.CompressedSize]
		if _, err := io.ReadFull(r, payload); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return Xorb{}, fmt.Errorf("%w: truncated payload of chunk %d", ErrMalformedXorb, len(xorb.Chunks))
			}
			return Xorb{}, fmt.Errorf("reading chunk %d payload: %w", len(xorb.Chunks), err)
		}
		data, err := DecodeChunk(h, payload)
		if err != nil {
			return Xorb{}, fmt.Errorf("chunk %d: %w", len(xorb.Chunks), err)
		}
		ch := ChunkHash(data)
		xorb.Chunks = append(xorb.Chunks, XorbChunk{
			Hash:             ch,
			Offset:           xorb.Size,
			CompressedSize:   h.CompressedSize,
			UncompressedSize: h.UncompressedSize,
			Scheme:           h.Scheme,
		})
		refs = append(refs, ChunkRef{Hash: ch, Size: uint64(h.UncompressedSize)})
		xorb.Size = end
		xorb.UncompressedSize += int64(h.UncompressedSize)
	}
	if len(xorb.Chunks) == 0 {
		return Xorb{}, fmt.Errorf("%w: no chunks", ErrMalformedXorb)
	}
	xorb.Hash = XorbHash(refs)
	return xorb, nil
}
