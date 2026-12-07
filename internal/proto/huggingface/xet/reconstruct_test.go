package xet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const referenceFileSize = 63527244

// syntheticStaged builds the staged form of the reference xorb from the CSV
// chunk list: stored chunks, offsets consistent with the sizes.
func syntheticStaged(t *testing.T) StagedXorb {
	t.Helper()
	var chunks []XorbChunk
	var off int64
	for _, c := range csvChunks(t) {
		chunks = append(chunks, XorbChunk{
			Hash: c.Hash, Offset: off,
			CompressedSize: uint32(c.Size), UncompressedSize: uint32(c.Size), Scheme: SchemeNone,
		})
		off += ChunkHeaderSize + int64(c.Size)
	}
	return StagedXorb{Hash: mustParse(t, referenceXorb), Size: off, Chunks: chunks}
}

func referenceFile(t *testing.T) FileInfo {
	t.Helper()
	s, err := ParseShard(bytes.NewReader(readShardFile(t, shardNoFooter)))
	if err != nil {
		t.Fatal(err)
	}
	return s.Files[0]
}

func cloneFile(f FileInfo) FileInfo {
	f.Terms = append([]Term(nil), f.Terms...)
	f.Verification = append([]Hash(nil), f.Verification...)
	return f
}

func TestPlanFile_AcceptsReferenceFile(t *testing.T) {
	x := syntheticStaged(t)
	f := referenceFile(t)
	plan, err := PlanFile(f, map[Hash]StagedXorb{x.Hash: x}, 1<<40)
	if err != nil {
		t.Fatalf("PlanFile: %v", err)
	}
	if plan.Size != referenceFileSize {
		t.Errorf("size = %d, want %d", plan.Size, referenceFileSize)
	}
	if len(plan.Terms) != len(f.Terms) {
		t.Errorf("%d plan terms, want %d", len(plan.Terms), len(f.Terms))
	}
	var n int
	for _, term := range f.Terms {
		n += int(term.ChunkEnd - term.ChunkStart)
	}
	reads := collectReads(plan)
	if len(reads) != n {
		t.Errorf("%d reads, want %d", len(reads), n)
	}
	first := x.Chunks[f.Terms[0].ChunkStart]
	want := ChunkRead{Xorb: x.Hash, Hash: first.Hash, Offset: first.Offset, CompressedSize: first.CompressedSize,
		UncompressedSize: first.UncompressedSize, Scheme: first.Scheme}
	if reads[0] != want {
		t.Errorf("first read = %+v, want %+v", reads[0], want)
	}
}

func collectReads(p FilePlan) []ChunkRead {
	var out []ChunkRead
	for r := range p.Reads {
		out = append(out, r)
	}
	return out
}

func TestPlanFile_ManyRepeatedFullXorbTermsKeepMemoryIndependentOfChunkCount(t *testing.T) {
	x := syntheticStaged(t)
	n := len(x.Chunks)
	var refs []ChunkRef
	var hs []Hash
	var sum uint32
	for _, c := range x.Chunks {
		refs = append(refs, ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)})
		hs = append(hs, c.Hash)
		sum += c.UncompressedSize
	}
	const terms = 400
	f := FileInfo{}
	var all []ChunkRef
	for range terms {
		f.Terms = append(f.Terms, Term{XorbHash: x.Hash, ChunkStart: 0, ChunkEnd: uint32(n), UnpackedBytes: sum})
		f.Verification = append(f.Verification, VerificationHash(hs))
		all = append(all, refs...)
	}
	f.Hash = FileHash(all)
	xorbs := map[Hash]StagedXorb{x.Hash: x}
	// This measures retained size (heap live after a GC), not allocation churn:
	// merge hashing allocates per chunk, but nothing may be kept per chunk.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	plan, err := PlanFile(f, xorbs, 1<<50)
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	chunkEntries := int64(terms) * int64(n) // a per-chunk slice would retain 120 bytes each
	if retained > chunkEntries {            // allow 1 byte per chunk entry, 100x under the old cost
		t.Errorf("plan retains %d bytes for %d chunk entries", retained, chunkEntries)
	}
	if len(plan.Terms) != terms {
		t.Fatalf("%d plan terms, want %d", len(plan.Terms), terms)
	}
	var count int
	for range plan.Reads {
		count++
	}
	if count != terms*n {
		t.Errorf("Reads yielded %d, want %d", count, terms*n)
	}
}

func TestPlanFile_RefusesTermsOverTheLimit(t *testing.T) {
	x := syntheticStaged(t)
	f := referenceFile(t)
	xorbs := map[Hash]StagedXorb{x.Hash: x}
	// maxFileTerms+1 terms, every one short of a verification entry's worth of
	// work: the count is refused before any term is looked at.
	big := FileInfo{Terms: make([]Term, maxFileTerms+1), Verification: make([]Hash, maxFileTerms+1)}
	if _, err := PlanFile(big, xorbs, 1<<40); !errors.Is(err, ErrBadReconstruction) || !strings.Contains(err.Error(), "terms, more than") {
		t.Fatalf("PlanFile with maxFileTerms+1 terms = %v, want the term-count refusal", err)
	}
	// The chunk-step cap counts repeats and is checked before hashing: lower
	// it so the reference file's chunk count passes it by one.
	plan, err := PlanFile(f, xorbs, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	lim := planLimits{maxSize: 1 << 40, maxTerms: maxFileTerms, maxChunks: plan.Chunks - 1}
	if _, err := planFile(f, xorbs, lim); !errors.Is(err, ErrBadReconstruction) || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("planFile over the chunk cap = %v, want refusal", err)
	}
	lim.maxChunks = plan.Chunks
	if _, err := planFile(f, xorbs, lim); err != nil {
		t.Fatalf("planFile at the chunk cap: %v", err)
	}
}

func TestPlanFile_ChunkCapIsCheckedBeforeHashingAndCountsRepeats(t *testing.T) {
	x := syntheticStaged(t)
	n := len(x.Chunks)
	xorbs := map[Hash]StagedXorb{x.Hash: x}
	// A term with a wrong verification hash and size: only a cap checked
	// before hashing refuses it with the chunk-step message.
	bad := FileInfo{Terms: []Term{{XorbHash: x.Hash, ChunkStart: 0, ChunkEnd: uint32(n)}}, Verification: make([]Hash, 1)}
	lim := planLimits{maxSize: 1 << 40, maxTerms: maxFileTerms, maxChunks: int64(n) - 1}
	if _, err := planFile(bad, xorbs, lim); err == nil || !strings.Contains(err.Error(), "follows more than") {
		t.Fatalf("error = %v, want the chunk-step refusal", err)
	}
	// The same valid term twice costs 2n steps.
	var refs []ChunkRef
	var hs []Hash
	var sum uint32
	for _, c := range x.Chunks {
		refs = append(refs, ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)})
		hs = append(hs, c.Hash)
		sum += c.UncompressedSize
	}
	term := Term{XorbHash: x.Hash, ChunkEnd: uint32(n), UnpackedBytes: sum}
	twice := FileInfo{Hash: FileHash(append(append([]ChunkRef(nil), refs...), refs...)),
		Terms: []Term{term, term}, Verification: []Hash{VerificationHash(hs), VerificationHash(hs)}}
	lim.maxChunks = int64(n)
	if _, err := planFile(twice, xorbs, lim); err == nil || !strings.Contains(err.Error(), "follows more than") {
		t.Fatalf("repeat under cap n: error = %v, want the chunk-step refusal", err)
	}
	lim.maxChunks = 2 * int64(n)
	plan, err := planFile(twice, xorbs, lim)
	if err != nil || plan.Chunks != 2*int64(n) {
		t.Fatalf("repeat at cap 2n: plan.Chunks %d, error %v", plan.Chunks, err)
	}
}

func TestPlanFile_CopiesTheXorbsItReferences(t *testing.T) {
	x := syntheticStaged(t)
	f := referenceFile(t)
	xorbs := map[Hash]StagedXorb{x.Hash: x}
	plan, err := PlanFile(f, xorbs, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	want := collectReads(plan)
	delete(xorbs, x.Hash)
	xorbs[Hash{1}] = StagedXorb{}
	if got := collectReads(plan); len(got) != len(want) || got[0] != want[0] {
		t.Fatal("plan reads changed when the caller's map changed")
	}
}

func TestPlanFile_RefusesWhatItCannotVerify(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(f *FileInfo, x *StagedXorb)
		maxSize int64
		rule    string
	}{
		{name: "UnstagedXorb", rule: "not staged", mutate: func(f *FileInfo, _ *StagedXorb) { f.Terms[0].XorbHash[0] ^= 1 }},
		{name: "ChunkEndPastIndex", rule: "outside", mutate: func(f *FileInfo, x *StagedXorb) {
			f.Terms[0].ChunkEnd = uint32(len(x.Chunks)) + 1
		}},
		{name: "EmptyRange", rule: "outside", mutate: func(f *FileInfo, _ *StagedXorb) { f.Terms[0].ChunkEnd = f.Terms[0].ChunkStart }},
		{name: "UnpackedBytesWrong", rule: "its chunks hold", mutate: func(f *FileInfo, _ *StagedXorb) { f.Terms[0].UnpackedBytes++ }},
		{name: "NoTerms", rule: "no terms", mutate: func(f *FileInfo, _ *StagedXorb) { f.Terms, f.Verification = nil, nil }},
		{name: "NoVerification", rule: "verification entries", mutate: func(f *FileInfo, _ *StagedXorb) { f.Verification = nil }},
		{name: "VerificationTooShort", rule: "verification entries", mutate: func(f *FileInfo, _ *StagedXorb) { f.Verification = f.Verification[1:] }},
		{name: "VerificationHashWrong", rule: "verification hash does not", mutate: func(f *FileInfo, _ *StagedXorb) { f.Verification[0][0] ^= 1 }},
		{name: "FileHashWrong", rule: "file hash does not", mutate: func(f *FileInfo, _ *StagedXorb) { f.Hash[0] ^= 1 }},
		{name: "OverMaxSize", rule: "file exceeds", maxSize: referenceFileSize - 1, mutate: func(*FileInfo, *StagedXorb) {}},
		{name: "KeyMismatch", rule: "filed under", mutate: func(_ *FileInfo, x *StagedXorb) { x.Hash[0] ^= 1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := syntheticStaged(t)
			key := x.Hash
			x.Chunks = append([]XorbChunk(nil), x.Chunks...)
			f := cloneFile(referenceFile(t))
			tt.mutate(&f, &x)
			max := tt.maxSize
			if max == 0 {
				max = 1 << 40
			}
			_, err := PlanFile(f, map[Hash]StagedXorb{key: x}, max)
			if !errors.Is(err, ErrBadReconstruction) {
				t.Fatalf("PlanFile error = %v, want ErrBadReconstruction", err)
			}
			if !strings.Contains(err.Error(), tt.rule) {
				t.Fatalf("PlanFile error = %q, want the %q rule", err, tt.rule)
			}
		})
	}
}

func TestPlanFile_FollowsOverlappingAndRepeatedTermsInOrder(t *testing.T) {
	x := syntheticStaged(t)
	refs := func(a, b int) []ChunkRef {
		var r []ChunkRef
		for _, c := range x.Chunks[a:b] {
			r = append(r, ChunkRef{Hash: c.Hash, Size: uint64(c.UncompressedSize)})
		}
		return r
	}
	var terms []Term
	var ver []Hash
	var all []ChunkRef
	var total int64
	for _, rg := range [][2]int{{2, 5}, {0, 3}, {2, 5}} {
		r := refs(rg[0], rg[1])
		var hs []Hash
		var sum uint32
		for _, c := range r {
			hs = append(hs, c.Hash)
			sum += uint32(c.Size)
		}
		terms = append(terms, Term{XorbHash: x.Hash, ChunkStart: uint32(rg[0]), ChunkEnd: uint32(rg[1]), UnpackedBytes: sum})
		ver = append(ver, VerificationHash(hs))
		all = append(all, r...)
		total += int64(sum)
	}
	f := FileInfo{Hash: FileHash(all), Terms: terms, Verification: ver}
	plan, err := PlanFile(f, map[Hash]StagedXorb{x.Hash: x}, 1<<40)
	if err != nil {
		t.Fatalf("PlanFile: %v", err)
	}
	reads, size := collectReads(plan), plan.Size
	if size != total || len(reads) != 9 {
		t.Fatalf("size %d reads %d, want %d and 9", size, len(reads), total)
	}
	wantIdx := []int{2, 3, 4, 0, 1, 2, 2, 3, 4}
	for i, w := range wantIdx {
		if reads[i].Offset != x.Chunks[w].Offset {
			t.Errorf("read %d offset %d, want chunk %d at %d", i, reads[i].Offset, w, x.Chunks[w].Offset)
		}
	}
}

func TestCheckCASInfo(t *testing.T) {
	x := syntheticStaged(t)
	good := func() CASInfo {
		c := CASInfo{Hash: x.Hash}
		var off, total uint32
		for _, ch := range x.Chunks {
			c.Chunks = append(c.Chunks, CASChunk{Hash: ch.Hash, ByteStart: off, UnpackedBytes: ch.UncompressedSize})
			off += ch.UncompressedSize
		}
		total = off
		c.NumBytesInXorb = total
		return c
	}
	tests := []struct {
		name    string
		mutate  func(c *CASInfo)
		wantErr bool
	}{
		{name: "MatchesWithZeroBytesOnDisk", mutate: func(c *CASInfo) { c.NumBytesOnDisk = 0 }},
		{name: "IgnoresBytesOnDisk", mutate: func(c *CASInfo) { c.NumBytesOnDisk = 12345 }},
		{name: "WrongChunkCount", mutate: func(c *CASInfo) { c.Chunks = c.Chunks[1:] }, wantErr: true},
		{name: "WrongChunkHash", mutate: func(c *CASInfo) { c.Chunks[7].Hash[0] ^= 1 }, wantErr: true},
		{name: "WrongTotal", mutate: func(c *CASInfo) { c.NumBytesInXorb++ }, wantErr: true},
		{name: "WrongXorb", mutate: func(c *CASInfo) { c.Hash[0] ^= 1 }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := good()
			tt.mutate(&c)
			err := CheckCASInfo(c, x)
			if tt.wantErr != errors.Is(err, ErrBadReconstruction) || (!tt.wantErr && err != nil) {
				t.Fatalf("CheckCASInfo = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestDecodeChunkAt_ReadsEveryIndexedChunkOfCommittedPrefix(t *testing.T) {
	raw := readShardFile(t, "reference-xorb-prefix-3.xorb")
	x, err := ParseXorb(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range x.Chunks {
		want := ChunkRead{Hash: c.Hash, Offset: c.Offset, CompressedSize: c.CompressedSize, UncompressedSize: c.UncompressedSize, Scheme: c.Scheme}
		data, err := DecodeChunkAt(bytes.NewReader(raw[c.Offset:]), want)
		if err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
		if ChunkHash(data) != c.Hash {
			t.Errorf("chunk %d decodes to hash %s, want %s", i, ChunkHash(data), c.Hash)
		}
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestDecodeChunkAt_ConsumesExactlyHeaderPlusPayload(t *testing.T) {
	raw := readShardFile(t, "reference-xorb-prefix-3.xorb")
	x, err := ParseXorb(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	c := x.Chunks[1]
	cr := &countingReader{r: bytes.NewReader(raw[c.Offset:])}
	want := ChunkRead{Hash: c.Hash, Offset: c.Offset, CompressedSize: c.CompressedSize, UncompressedSize: c.UncompressedSize, Scheme: c.Scheme}
	if _, err := DecodeChunkAt(cr, want); err != nil {
		t.Fatal(err)
	}
	if wantN := ChunkHeaderSize + int(c.CompressedSize); cr.n != wantN {
		t.Errorf("consumed %d bytes, want %d", cr.n, wantN)
	}
}

func TestDecodeChunkAt_RefusesWhatTheIndexDoesNotDescribe(t *testing.T) {
	raw := readShardFile(t, "reference-xorb-prefix-3.xorb")
	x, err := ParseXorb(bytes.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	c := x.Chunks[1]
	base := ChunkRead{Hash: c.Hash, Offset: c.Offset, CompressedSize: c.CompressedSize, UncompressedSize: c.UncompressedSize, Scheme: c.Scheme}
	tests := []struct {
		name   string
		mutate func(r *ChunkRead)
		src    func() io.Reader
	}{
		{name: "CompressedSizeDiffers", mutate: func(r *ChunkRead) { r.CompressedSize++ }},
		{name: "UncompressedSizeDiffers", mutate: func(r *ChunkRead) { r.UncompressedSize++ }},
		{name: "HashDiffers", mutate: func(r *ChunkRead) { r.Hash[0] ^= 1 }},
		{name: "SchemeDiffers", mutate: func(r *ChunkRead) { r.Scheme = SchemeByteGroup4LZ4 }},
		{name: "Truncated", mutate: func(*ChunkRead) {}, src: func() io.Reader { return bytes.NewReader(raw[c.Offset : c.Offset+20]) }},
		{name: "ShortHeader", mutate: func(*ChunkRead) {}, src: func() io.Reader { return bytes.NewReader(raw[c.Offset : c.Offset+3]) }},
		{name: "WrongPosition", mutate: func(*ChunkRead) {}, src: func() io.Reader { return bytes.NewReader(raw[c.Offset+1:]) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := base
			tt.mutate(&r)
			var src io.Reader = bytes.NewReader(raw[c.Offset:])
			if tt.src != nil {
				src = tt.src()
			}
			if _, err := DecodeChunkAt(src, r); err == nil {
				t.Fatal("DecodeChunkAt accepted a chunk the index does not describe")
			}
		})
	}
}

func TestPlanFile_RebuildsReferenceFile(t *testing.T) {
	dir := referenceDir(t)
	list, err := os.ReadFile(filepath.Join(dir, referenceXorb+".xorb.chunks"))
	if err != nil {
		t.Fatal(err)
	}
	body, footer := referenceBody(t, dir, len(strings.Split(strings.TrimSpace(string(list)), "\n")))
	if len(body) != 14737813 || string(footer) != "XETB" {
		t.Fatalf("body %d bytes, footer %q", len(body), footer)
	}
	parsed, err := ParseXorb(bytes.NewReader(body), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	x := StagedXorb{Hash: parsed.Hash, Size: parsed.Size, Chunks: parsed.Chunks}
	decoded, err := DecodeIndex(EncodeIndex(x.Chunks))
	if err != nil {
		t.Fatal(err)
	}
	x.Chunks = decoded
	f := referenceFile(t)
	plan, err := PlanFile(f, map[Hash]StagedXorb{x.Hash: x}, 1<<40)
	if err != nil {
		t.Fatalf("PlanFile: %v", err)
	}
	size := plan.Size
	if size != referenceFileSize {
		t.Fatalf("size = %d, want %d", size, referenceFileSize)
	}
	sum := sha256.New()
	var n int64
	i := -1
	for r := range plan.Reads {
		i++
		data, err := DecodeChunkAt(io.NewSectionReader(bytes.NewReader(body), r.Offset, int64(r.CompressedSize)+ChunkHeaderSize), r)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		sum.Write(data)
		n += int64(len(data))
	}
	if n != size {
		t.Errorf("rebuilt %d bytes, plan said %d", n, size)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != referenceSHA256 {
		t.Errorf("rebuilt sha256 %s, want %s", got, referenceSHA256)
	}
	if csv, err := os.ReadFile(filepath.Join(dir, csvName)); err == nil {
		if got := sha256.Sum256(csv); hex.EncodeToString(got[:]) != referenceSHA256 {
			t.Errorf("CSV file sha256 %x does not match the constant", got)
		}
	}
}

func TestPlanFileContext_StopsAtACancelledContext(t *testing.T) {
	x := syntheticStaged(t)
	n := len(x.Chunks)
	var hs []Hash
	var sum uint32
	for _, c := range x.Chunks {
		hs = append(hs, c.Hash)
		sum += c.UncompressedSize
	}
	// Enough repeated terms to pass one cancel check; the hashes need not be
	// right, since the cancel comes first.
	terms := cancelCheckSteps/n + 2
	f := FileInfo{}
	for range terms {
		f.Terms = append(f.Terms, Term{XorbHash: x.Hash, ChunkStart: 0, ChunkEnd: uint32(n), UnpackedBytes: sum})
		f.Verification = append(f.Verification, VerificationHash(hs))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := PlanFileContext(ctx, f, map[Hash]StagedXorb{x.Hash: x}, 1<<50)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("PlanFileContext with a cancelled context = %v, want context.Canceled", err)
	}
}

func TestFilePlan_TermReadsYieldsOneContiguousRangePerTerm(t *testing.T) {
	x := syntheticStaged(t)
	f := referenceFile(t)
	plan, err := PlanFile(f, map[Hash]StagedXorb{x.Hash: x}, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	var terms, chunks int
	for tr := range plan.TermReads {
		first, last := tr.At(0), tr.At(tr.Len()-1)
		if tr.Offset != first.Offset || tr.Offset+tr.Length != last.Offset+ChunkHeaderSize+int64(last.CompressedSize) {
			t.Errorf("term %d range [%d,+%d) does not span chunks %d..%d", terms, tr.Offset, tr.Length, first.Offset, last.Offset)
		}
		if tr.Offset+tr.Length > x.Size {
			t.Errorf("term %d range runs past the blob", terms)
		}
		terms++
		chunks += tr.Len()
	}
	if terms != len(plan.Terms) || int64(chunks) != plan.Chunks {
		t.Errorf("TermReads gave %d terms and %d chunks, want %d and %d", terms, chunks, len(plan.Terms), plan.Chunks)
	}
}

func TestStagedXorb_CheckLayoutRefusesIndexesThatDoNotFitTheBlob(t *testing.T) {
	tests := []struct {
		name   string
		rule   string
		mutate func(x *StagedXorb)
	}{
		{"ChunkOverlapsNext", "overruns", func(x *StagedXorb) { x.Chunks[3].CompressedSize += 5 }},
		{"LastChunkPastBlob", "overruns", func(x *StagedXorb) { x.Size-- }},
		{"OffsetsNotIncreasing", "overruns", func(x *StagedXorb) { x.Chunks[4].Offset = x.Chunks[3].Offset }},
		{"NegativeOffset", "negative offset", func(x *StagedXorb) { x.Chunks[0].Offset = -1 }},
		{"NegativeBlobSize", "negative size", func(x *StagedXorb) { x.Size = -1 }},
	}
	good := syntheticStaged(t)
	if err := good.CheckLayout(); err != nil {
		t.Fatalf("CheckLayout of a consistent xorb: %v", err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := syntheticStaged(t)
			x.Chunks = append([]XorbChunk(nil), x.Chunks...)
			tt.mutate(&x)
			err := x.CheckLayout()
			if !errors.Is(err, ErrBadReconstruction) || !strings.Contains(err.Error(), tt.rule) {
				t.Fatalf("CheckLayout = %v, want the %q refusal", err, tt.rule)
			}
		})
	}
}
