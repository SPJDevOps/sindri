// Package xet reads and verifies the Xet upload formats: hashes, xorbs, and
// shards. It does no I/O beyond reading from an io.Reader it is given, imports
// no Sindri package, and treats every byte of its input as hostile.
package xet

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/zeebo/blake3"
)

// Sentinel errors. Parsers wrap them with context; compare with errors.Is.
var (
	// ErrBadHash means a string is not the 64-lowercase-hex form of a Hash.
	ErrBadHash = errors.New("malformed xet hash")
	// ErrMalformedXorb means xorb bytes do not follow the xorb format.
	ErrMalformedXorb = errors.New("malformed xorb")
	// ErrMalformedShard means shard bytes do not follow the shard format.
	ErrMalformedShard = errors.New("malformed shard")
	// ErrLimit means an input exceeds a protocol limit.
	ErrLimit = errors.New("xet limit exceeded")
)

// Hash is a 32-byte Xet hash in raw (digest) byte order. Its string form
// prints each 8-byte group byte-reversed, as xet-core's DataHash::hex does.
type Hash [32]byte

// ChunkRef is a chunk's hash and its uncompressed size.
type ChunkRef struct {
	Hash Hash
	Size uint64
}

// Keys copied byte-for-byte from xet-core's data_hash.rs (DATA_KEY,
// INTERNAL_NODE_HASH) and the spec's hashing.md (VERIFICATION_KEY).
var (
	dataKey = [32]byte{
		102, 151, 245, 119, 91, 149, 80, 222, 49, 53, 203, 172, 165, 151, 24, 28,
		157, 228, 33, 16, 155, 235, 43, 88, 180, 208, 176, 75, 147, 173, 242, 41,
	}
	internalNodeKey = [32]byte{
		1, 126, 197, 199, 165, 71, 41, 150, 253, 148, 102, 102, 180, 138, 2, 230,
		93, 221, 83, 111, 55, 199, 109, 210, 248, 99, 82, 230, 74, 83, 113, 63,
	}
	verificationKey = [32]byte{
		127, 24, 87, 214, 206, 86, 237, 102, 18, 127, 249, 19, 231, 165, 195, 243,
		164, 205, 38, 213, 181, 219, 73, 230, 65, 36, 152, 127, 40, 251, 148, 195,
	}
	zeroKey [32]byte
)

const (
	hexDigits = "0123456789abcdef"
	hashChars = 64

	// meanBranching, minGroup and maxGroup follow aggregated_hashes.rs: a mean
	// branching factor of 4, groups of 2 to 2*4+1 nodes.
	meanBranching = 4
	minGroup      = 2
	maxGroup      = 2*meanBranching + 1
)

// String returns the lowercase hex form used in paths and file names.
func (h Hash) String() string {
	var out [hashChars]byte
	for w := range 4 {
		for i := range 8 {
			b := h[w*8+7-i]
			p := w*16 + i*2
			out[p] = hexDigits[b>>4]
			out[p+1] = hexDigits[b&0xf]
		}
	}
	return string(out[:])
}

// ParseHash parses the string form: exactly 64 lowercase hex characters.
func ParseHash(s string) (Hash, error) {
	var h Hash
	if len(s) != hashChars {
		return Hash{}, fmt.Errorf("%w: want %d characters, got %d", ErrBadHash, hashChars, len(s))
	}
	for w := range 4 {
		for i := range 8 {
			p := w*16 + i*2
			hi, ok1 := unhex(s[p])
			lo, ok2 := unhex(s[p+1])
			if !ok1 || !ok2 {
				return Hash{}, fmt.Errorf("%w: not lowercase hex", ErrBadHash)
			}
			h[w*8+7-i] = hi<<4 | lo
		}
	}
	return h, nil
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}

// keyed returns the BLAKE3 keyed hash of the concatenation of parts.
func keyed(key *[32]byte, parts ...[]byte) Hash {
	h, err := blake3.NewKeyed(key[:])
	if err != nil {
		// The key is a fixed 32 bytes, so this cannot happen.
		panic("xet: blake3 rejected a 32-byte key: " + err.Error())
	}
	for _, p := range parts {
		_, _ = h.Write(p) // blake3 writes never fail
	}
	var out Hash
	h.Sum(out[:0])
	return out
}

// ChunkHash is the hash of one chunk's uncompressed bytes.
func ChunkHash(data []byte) Hash {
	return keyed(&dataKey, data)
}

// mod4 is the "hash mod 4" of the cut rule: xet-core takes the fourth u64
// word of the hash, little-endian, so the low two bits of byte 24.
func (h Hash) mod4() byte {
	return h[24] & (meanBranching - 1)
}

// nextCut returns how many leading nodes form the next group: at most 9, at
// least 2, ending after the first node from index 2 whose hash mod 4 is 0.
func nextCut(nodes []ChunkRef) int {
	if len(nodes) <= minGroup {
		return len(nodes)
	}
	end := min(maxGroup, len(nodes))
	for i := minGroup; i < end; i++ {
		if nodes[i].Hash.mod4() == 0 {
			return i + 1
		}
	}
	return end
}

// mergeGroup hashes a group into its parent node.
func mergeGroup(group []ChunkRef) ChunkRef {
	var buf []byte
	var total uint64
	for _, n := range group {
		buf = append(buf, n.Hash.String()...)
		buf = append(buf, " : "...)
		buf = strconv.AppendUint(buf, n.Size, 10)
		buf = append(buf, '\n')
		total += n.Size
	}
	return ChunkRef{Hash: keyed(&internalNodeKey, buf), Size: total}
}

// aggregate collapses the chunks to the Merkle root. Empty input is the zero hash.
func aggregate(chunks []ChunkRef) Hash {
	if len(chunks) == 0 {
		return Hash{}
	}
	level := append([]ChunkRef(nil), chunks...)
	for len(level) > 1 {
		w := 0
		for r := 0; r < len(level); {
			cut := r + nextCut(level[r:])
			level[w] = mergeGroup(level[r:cut])
			w++
			r = cut
		}
		level = level[:w]
	}
	return level[0].Hash
}

// XorbHash is the Merkle root of a xorb's chunks.
func XorbHash(chunks []ChunkRef) Hash {
	return aggregate(chunks)
}

// FileHash is the Merkle root of a file's chunks, re-hashed with the all-zero
// key (xet-core's file_hash_with_salt with a zero salt). Empty input is zero.
func FileHash(chunks []ChunkRef) Hash {
	if len(chunks) == 0 {
		return Hash{}
	}
	root := aggregate(chunks)
	return keyed(&zeroKey, root[:])
}

// VerificationHash is the hash a shard's verification entry carries for a
// term: the keyed hash of the term's raw chunk hashes, concatenated.
func VerificationHash(chunkHashes []Hash) Hash {
	buf := make([]byte, 0, len(chunkHashes)*len(Hash{}))
	for i := range chunkHashes {
		buf = append(buf, chunkHashes[i][:]...)
	}
	return keyed(&verificationKey, buf)
}

// merkleStream computes the same root as aggregate without holding the chunk
// list: each tree level keeps at most maxGroup pending nodes, decides cuts with
// the nextCut rule (a group ends after its first node from index 2 whose hash
// mod 4 is 0, or at maxGroup nodes, or at the end of the level), and feeds
// each merged node to the level above. Memory is O(log n) in the chunk count.
type merkleStream struct {
	levels []streamLevel
}

type streamLevel struct {
	buf     []ChunkRef
	emitted int // groups already merged out of this level
}

// Add appends the next node.
func (m *merkleStream) Add(n ChunkRef) { m.push(0, n) }

func (m *merkleStream) push(l int, n ChunkRef) {
	if l == len(m.levels) {
		m.levels = append(m.levels, streamLevel{})
	}
	lv := &m.levels[l]
	lv.buf = append(lv.buf, n)
	if len(lv.buf) == maxGroup || (len(lv.buf) > minGroup && n.Hash.mod4() == 0) {
		lv.emitted++
		merged := mergeGroup(lv.buf)
		lv.buf = lv.buf[:0]
		m.push(l+1, merged)
	}
}

// Root flushes the levels and returns the root; no nodes give the zero hash.
// The stream must not be used afterwards.
func (m *merkleStream) Root() Hash {
	for l := 0; l < len(m.levels); l++ {
		lv := &m.levels[l]
		if len(lv.buf) == 0 {
			continue
		}
		if lv.emitted == 0 && len(lv.buf) == 1 {
			return lv.buf[0].Hash
		}
		merged := mergeGroup(lv.buf)
		lv.buf = lv.buf[:0]
		lv.emitted++
		m.push(l+1, merged)
	}
	return Hash{}
}

// XorbHashStream is XorbHash computed incrementally: Add chunks, then Root.
type XorbHashStream struct{ m merkleStream }

// Add appends the next chunk.
func (s *XorbHashStream) Add(c ChunkRef) { s.m.Add(c) }

// Root returns what XorbHash returns for the chunks added.
func (s *XorbHashStream) Root() Hash { return s.m.Root() }

// FileHashStream is FileHash computed incrementally: Add chunks, then Root.
type FileHashStream struct {
	m   merkleStream
	any bool
}

// Add appends the next chunk.
func (s *FileHashStream) Add(c ChunkRef) { s.any = true; s.m.Add(c) }

// Root returns what FileHash returns for the chunks added.
func (s *FileHashStream) Root() Hash {
	if !s.any {
		return Hash{}
	}
	root := s.m.Root()
	return keyed(&zeroKey, root[:])
}
