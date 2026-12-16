package npm

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // G505: npm's dist.shasum field, never used for identity
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spj/sindri/internal/model"
)

const (
	// maxUnpackedBytes bounds the decompressed stream, so a gzip bomb costs a
	// fixed amount of CPU.
	maxUnpackedBytes = 1 << 30
	// maxManifestBytes bounds package.json.
	maxManifestBytes = 1 << 20
	// maxPAXBytes bounds a pax header, which only has to hold one long path.
	maxPAXBytes = 16 << 10
	// maxManifestDepth is far deeper than any real package.json. Without it a
	// manifest at encoding/json's own limit would store, then fail to decode once
	// wrapped in files.metadata, and take its package's whole packument with it.
	maxManifestDepth = 64
	// maxManifestNumber bounds the length of a number as written.
	maxManifestNumber = 1000
	// maxManifestExponent bounds a number's exponent. jsonb stores a numeric and
	// writes out every digit on read, so 1e1000 costs a few bytes to publish and
	// a thousand in every packument read after that.
	maxManifestExponent = 64

	manifestEntry = "package/package.json"

	blockSize = 512

	typeRegular byte = '0'
	typeDir     byte = '5'
	typePAX     byte = 'x'
)

// manifestShortName matches the 8.3 names NTFS can give package.json. The numeric
// tail grows as it shortens the stem (PACKA~10, PACK~100), and past a few collisions
// the stem becomes two letters and a hash (PA1B2C~1), which a tarball can force by
// holding enough similar names. Every form starts pa, has a stem and tail of at most
// eight bytes, and ends .JSO.
var manifestShortName = regexp.MustCompile(`(?i)^pa[0-9a-z]{0,4}~[0-9]{1,6}\.jso$`)

// windowsDeviceName matches a name Windows reserves for a device, with or without an
// ending.
var windowsDeviceName = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\..*)?$`)

var (
	// errTarballRefused marks a tarball outside the grammar scanManifest accepts.
	errTarballRefused = errors.New("tarball refused")
	// errUnpackedTooLarge is a refusal, so a handler that only knows
	// errTarballRefused still blames the tarball and not the server.
	errUnpackedTooLarge = fmt.Errorf("%w: tarball unpacks to too much data", errTarballRefused)
)

// tarballInfo is what Sindri computes about a tarball's bytes. These values, and
// never the client's, are what a reader sees (ADR 24).
type tarballInfo struct {
	Size      int64
	SHA256    model.Digest
	Integrity string
	Shasum    string
}

// hashTarball computes every hash npm needs in one pass.
func hashTarball(r io.Reader) (tarballInfo, error) {
	sum256 := sha256.New()
	sum512 := sha512.New()
	sum1 := sha1.New() //nolint:gosec // G401: npm's dist.shasum field, never used for identity

	size, err := io.Copy(io.MultiWriter(sum256, sum512, sum1), r)
	if err != nil {
		return tarballInfo{}, fmt.Errorf("hashing tarball: %w", err)
	}
	return tarballInfo{
		Size:      size,
		SHA256:    model.NewDigest(model.AlgorithmSHA256, sum256.Sum(nil)),
		Integrity: "sha512-" + base64.StdEncoding.EncodeToString(sum512.Sum(nil)),
		Shasum:    hex.EncodeToString(sum1.Sum(nil)),
	}, nil
}

// inspectManifest returns the tarball's package.json with the fields only
// Sindri may set removed. It is what the packument later serves, so the document
// a reader sees is the one that gets installed. The tarball must fit the grammar
// scanManifest accepts: the forms npm pack and tar-stream write.
func inspectManifest(r io.Reader) (json.RawMessage, error) {
	return scanManifest(r, maxUnpackedBytes)
}

// scanManifest checks the whole stream against tarball grammar, under a bound
// on its decompressed size.
//
// It is its own parser rather than archive/tar because an installer parses this
// tarball too, and every point where two parsers disagree can hide a second
// package.json from one of them. Go and node-tar disagree about many header
// shapes (ADR 24), so this accepts only what npm pack and tar-stream write and
// refuses the rest:
//
//   - one gzip member, and nothing after it
//   - ustar headers with an unsigned checksum and plain octal numbers
//   - regular files and directories, each optionally preceded by one pax header
//     holding a few known keys, and no links
//   - names with one spelling: no dot, dot-dot, or empty segment, no backslash, and
//     no segment with a colon or ending in a dot or a space
//   - two zero blocks at the end, then only whole zero blocks
func scanManifest(r io.Reader, maxUnpacked int64) (json.RawMessage, error) {
	// A bufio.Reader is an io.ByteReader, so gzip reads no further than its
	// member and what follows can be checked.
	compressed := bufio.NewReader(r)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, streamError(err)
	}
	defer func() { _ = gz.Close() }()
	gz.Multistream(false)

	// One byte past the bound, to tell a stream at the bound from one over it.
	unpacked := &io.LimitedReader{R: gz, N: maxUnpacked + 1}
	manifest, err := readEntries(unpacked)
	if unpacked.N <= 0 {
		return nil, errUnpackedTooLarge
	}
	if err != nil {
		return nil, err
	}

	switch _, err := compressed.ReadByte(); {
	case err == nil:
		return nil, refuse("tarball has bytes after its gzip stream")
	case !errors.Is(err, io.EOF):
		return nil, streamError(err)
	}
	if manifest == nil {
		return nil, refuse("tarball has no package/package.json")
	}
	return sanitizeManifest(manifest)
}

// refuse is the error for a tarball outside the grammar. Reasons are fixed text:
// nothing from the tarball goes into them.
func refuse(reason string) error {
	return fmt.Errorf("%w: %s", errTarballRefused, reason)
}

// streamError tells a damaged gzip stream, which is the tarball's fault, from a
// reader that failed, which is not. gzip's and flate's errors hold no tarball
// content beyond an offset.
func streamError(err error) error {
	var corrupt flate.CorruptInputError
	if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.As(err, &corrupt) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: gzip stream is damaged: %w", errTarballRefused, err)
	}
	return fmt.Errorf("reading tarball: %w", err)
}

// readEntries walks the decompressed stream to its end and returns the manifest's
// bytes, or nil if no entry was the manifest.
func readEntries(in io.Reader) ([]byte, error) {
	var (
		manifest []byte
		block    = make([]byte, blockSize)
		pax      *paxHeader
	)
	for {
		if err := readFull(in, block); err != nil {
			return nil, err
		}
		if isZero(block) {
			if pax != nil {
				return nil, refuse("pax header with no entry after it")
			}
			if err := readEndOfArchive(in, block); err != nil {
				return nil, err
			}
			return manifest, nil
		}

		hdr, err := parseHeader(block)
		if err != nil {
			return nil, err
		}
		if hdr.typeflag == typePAX {
			if pax != nil {
				return nil, refuse("two pax headers in a row")
			}
			if hdr.name == "" {
				return nil, refuse("pax header has no name")
			}
			if pax, err = readPAXHeader(in, hdr.size); err != nil {
				return nil, err
			}
			continue
		}

		name := hdr.name
		if pax != nil {
			if pax.hasPath {
				if err := checkReplacedName(hdr.name); err != nil {
					return nil, err
				}
				name = pax.path
			}
			if pax.hasSize && pax.size != strconv.FormatInt(hdr.size, 10) {
				return nil, refuse("pax size differs from the header's size")
			}
		}
		pax = nil

		isDir := hdr.typeflag == typeDir
		if err := checkEntryName(name, isDir); err != nil {
			return nil, err
		}
		if isDir && hdr.size != 0 {
			return nil, refuse("directory entry has a size")
		}
		switch {
		case name == manifestEntry:
			if manifest != nil {
				return nil, refuse("tarball has more than one package/package.json")
			}
			if isDir {
				return nil, refuse("tarball's package/package.json is not a regular file")
			}
			if hdr.size > maxManifestBytes {
				return nil, refuse("tarball's package/package.json is too large")
			}
			manifest = make([]byte, hdr.size)
			if err := readFull(in, manifest); err != nil {
				return nil, err
			}
			if err := skip(in, paddedSize(hdr.size)-hdr.size); err != nil {
				return nil, err
			}
		case installsAsManifest(name):
			return nil, refuse("tarball has an entry that would install over package.json")
		default:
			if err := skip(in, paddedSize(hdr.size)); err != nil {
				return nil, err
			}
		}
	}
}

// readEndOfArchive is called after one zero block. It leaves in at its end, so
// that gzip has verified its checksum.
func readEndOfArchive(in io.Reader, block []byte) error {
	if err := readFull(in, block); err != nil {
		return err
	}
	if !isZero(block) {
		return refuse("tarball has one zero block where its end-of-archive marker needs two")
	}
	// Whole blocks only: yarn 1 cannot extract a tarball that ends in a partial
	// block, while npm and pnpm install it (SIN-59).
	for {
		n, err := io.ReadFull(in, block)
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case errors.Is(err, io.ErrUnexpectedEOF):
			if !isZero(block[:n]) {
				return refuse("tarball has data after the end of its archive")
			}
			return refuse("tarball has a partial block after its end-of-archive marker")
		case err != nil:
			return streamError(err)
		case !isZero(block):
			return refuse("tarball has data after the end of its archive")
		}
	}
}

// readFull fills b. Running out of stream anywhere inside the archive means the
// end marker was never reached.
func readFull(in io.Reader, b []byte) error {
	_, err := io.ReadFull(in, b)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return refuse("tarball ends without an end-of-archive marker")
	}
	if err != nil {
		return streamError(err)
	}
	return nil
}

func skip(in io.Reader, n int64) error {
	_, err := io.CopyN(io.Discard, in, n)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return refuse("tarball ends without an end-of-archive marker")
	}
	if err != nil {
		return streamError(err)
	}
	return nil
}

func paddedSize(size int64) int64 {
	return (size + blockSize - 1) / blockSize * blockSize
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// tarHeader is what a header block says, once it has passed parseHeader.
type tarHeader struct {
	typeflag byte
	name     string // prefix and name joined; a pax path may replace it
	size     int64
}

// parseHeader checks one 512-byte ustar header. Fields nothing here reads are
// checked too, because a parser that ignores a field and one that honours it are
// how a tarball gets two meanings. uname and gname are the exception: they have
// no effect on what gets installed.
func parseHeader(b []byte) (tarHeader, error) {
	if string(b[257:263]) != "ustar\x00" || string(b[263:265]) != "00" {
		return tarHeader{}, refuse("header magic is not ustar")
	}
	if !checksumMatches(b) {
		return tarHeader{}, refuse("header checksum does not match")
	}

	var typeflag byte
	switch b[156] {
	case 0, typeRegular:
		typeflag = typeRegular
	case typeDir, typePAX:
		typeflag = b[156]
	default:
		return tarHeader{}, refuse("entry type is not allowed")
	}

	size, ok := parseOctal(b[124:136])
	if !ok {
		return tarHeader{}, refuse("numeric field is malformed")
	}
	for _, field := range [][]byte{b[100:108], b[136:148], b[329:337], b[337:345]} { // mode, mtime, devmajor, devminor
		if _, ok := parseOctal(field); !ok {
			return tarHeader{}, refuse("numeric field is malformed")
		}
	}
	for _, field := range [][]byte{b[108:116], b[116:124]} { // uid, gid: npm pack leaves these all NUL
		if _, ok := parseOctal(field); !ok && !isZero(field) {
			return tarHeader{}, refuse("numeric field is malformed")
		}
	}

	if !isZero(b[157:257]) {
		return tarHeader{}, refuse("entry has a linkname")
	}
	if !isZero(b[500:512]) {
		return tarHeader{}, refuse("header padding is not empty")
	}

	name, ok := terminatedString(b[0:100])
	if !ok {
		return tarHeader{}, refuse("name field has text after its terminator")
	}
	prefix, ok := terminatedString(b[345:500])
	if !ok {
		return tarHeader{}, refuse("name field has text after its terminator")
	}
	if prefix != "" {
		name = prefix + "/" + name
	}
	return tarHeader{typeflag: typeflag, name: name, size: size}, nil
}

// checksumMatches sums the block as unsigned bytes, with the checksum field read
// as spaces. Other parsers also accept a signed sum; that is one of the ways to
// make a block a header to one parser and file content to another.
//
// Byte 155 may not be a digit. node-tar reads this field as 12 bytes, so eight
// digits with no terminator would run on into the type flag, and the header would
// be valid to one parser and not to the other.
func checksumMatches(b []byte) bool {
	if b[155] >= '0' && b[155] <= '9' {
		return false
	}
	want, ok := parseOctal(b[148:156])
	if !ok {
		return false
	}
	var sum int64
	for i, c := range b {
		if i >= 148 && i < 156 {
			c = ' '
		}
		sum += int64(c)
	}
	return sum == want
}

// parseOctal reads octal digits with optional trailing spaces or NULs. A field is
// at most 12 bytes, so the value cannot overflow.
func parseOctal(field []byte) (int64, bool) {
	var value int64
	i := 0
	for ; i < len(field) && field[i] >= '0' && field[i] <= '7'; i++ {
		value = value*8 + int64(field[i]-'0')
	}
	if i == 0 {
		return 0, false
	}
	for _, c := range field[i:] {
		if c != ' ' && c != 0 {
			return 0, false
		}
	}
	return value, true
}

// terminatedString reads a NUL-terminated field that must be empty after the NUL.
func terminatedString(field []byte) (string, bool) {
	end := bytes.IndexByte(field, 0)
	if end < 0 {
		return string(field), true
	}
	return string(field[:end]), isZero(field[end:])
}

// paxHeader is what a pax extended header says about the next entry.
type paxHeader struct {
	path    string
	hasPath bool
	size    string
	hasSize bool
}

func readPAXHeader(in io.Reader, size int64) (*paxHeader, error) {
	if size > maxPAXBytes {
		return nil, refuse("pax header is too large")
	}
	body := make([]byte, paddedSize(size))
	if err := readFull(in, body); err != nil {
		return nil, err
	}
	return parsePAXRecords(body[:size])
}

// parsePAXRecords reads "<length> <key>=<value>\n" records. Only keys that cannot
// change where an entry's bytes are or end up are allowed, along with path, and
// size, which npm pack writes beside every long path and which the caller
// requires to repeat the header's own size.
func parsePAXRecords(body []byte) (*paxHeader, error) {
	if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		return nil, refuse("pax record is not text")
	}
	pax := &paxHeader{}
	seen := make(map[string]bool)
	for len(body) > 0 {
		lengthText, _, ok := bytes.Cut(body, []byte(" "))
		if !ok {
			return nil, refuse("pax record length is wrong")
		}
		length, err := strconv.Atoi(string(lengthText))
		if err != nil || strconv.Itoa(length) != string(lengthText) ||
			length <= len(lengthText)+1 || length > len(body) {
			return nil, refuse("pax record length is wrong")
		}
		if body[length-1] != '\n' {
			return nil, refuse("pax record does not end in a newline")
		}
		record := body[len(lengthText)+1 : length-1]
		body = body[length:]

		if bytes.IndexByte(record, '\n') >= 0 {
			return nil, refuse("pax record has an inner newline")
		}
		key, value, ok := bytes.Cut(record, []byte("="))
		if !ok {
			return nil, refuse("pax record has no key")
		}
		switch string(key) {
		case "path":
			pax.path, pax.hasPath = string(value), true
		case "size":
			pax.size, pax.hasSize = string(value), true
		case "mtime", "atime", "ctime", "comment":
		default:
			return nil, refuse("pax key is not allowed")
		}
		if seen[string(key)] {
			return nil, refuse("pax key appears twice")
		}
		seen[string(key)] = true
	}
	return pax, nil
}

// checkReplacedName checks the name a pax path overrides. A parser that drops the
// entry for having no name would read its body as headers, and one that ignores
// the pax header would install it under this name, so neither can be left to
// chance. The full name rules do not apply: npm pack cuts a long name wherever
// 100 bytes falls, which can leave a trailing slash, a split character, or a
// dot-dot fragment, and tar-stream writes PaxHeader here. So the name is normalized
// the way a parser ignoring the pax header might read it, on any platform, and only
// the manifest check runs on the result.
func checkReplacedName(name string) error {
	if name == "" {
		return refuse("pax path replaces an empty name")
	}
	// A colon also starts a stream name on Windows: package.json::$DATA is
	// package.json itself.
	normalized := normalizeReplacedName(name)
	dir, base := path.Split(normalized)
	file, _, _ := strings.Cut(base, ":")
	if installsAsManifest(normalized) || installsAsManifest(normalizeReplacedName(dir+file)) {
		return refuse("pax path replaces a name that could be the manifest")
	}
	return nil
}

// normalizeReplacedName takes a name down to what could be left of it on disk. An
// installer strips roots from the whole name and again once the first component is
// gone, so both positions are stripped. Each step can expose work for another, as
// in c:./d:/package.json, so it repeats until nothing changes. Every step shortens
// the name, which a header holds to 256 bytes.
func normalizeReplacedName(name string) string {
	current := strings.ReplaceAll(name, `\`, "/")
	for {
		next := stripRoots(current)
		// The slash puts back what Cut took, so a UNC root after the first
		// component is still seen as one.
		if first, rest, ok := strings.Cut(next, "/"); ok {
			next = first + "/" + stripRoots("/"+rest)
		}
		dir, base := path.Split(strings.TrimPrefix(path.Clean("/"+next), "/"))
		next = dir + strings.TrimRight(base, ". ")
		if next == current {
			return next
		}
		current = next
	}
}

// stripRoots removes every root at the front of a slash-separated path: drives
// (c: and c:/), UNC and device roots (//server/share/, //?/c:/, //?/UNC/server/share/),
// and leading slashes.
func stripRoots(p string) string {
	for {
		switch {
		case len(p) >= 2 && p[1] == ':' && isASCIILetter(p[0]):
			p = p[2:]
		case strings.HasPrefix(p, "//"):
			p = stripUNCRoot(p)
		case strings.HasPrefix(p, "/"):
			p = p[1:]
		default:
			return p
		}
	}
}

// stripUNCRoot removes the two segments of a UNC root, or the four of //?/UNC/s/s
// when something follows them, since readers differ on whether UNC there is a
// share. With nothing after the root, a reader must be treating it as plain
// slashes, so only one is removed.
func stripUNCRoot(p string) string {
	segments := strings.Split(strings.TrimLeft(p, "/"), "/")
	rootLen := 2
	if len(segments) > 4 && (segments[0] == "?" || segments[0] == ".") && strings.EqualFold(segments[1], "UNC") {
		rootLen = 4
	}
	if len(segments) <= rootLen {
		return p[1:]
	}
	return strings.Join(segments[rootLen:], "/")
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// checkEntryName allows each path exactly one spelling. A directory may end in a
// slash, which is how tools write them; a regular file may not, because old tar
// readers take that to mean a directory with no body. A colon or a trailing dot or
// space has a second meaning on Windows, where an installer may strip c: as a root
// and the filesystem drops the ending.
func checkEntryName(name string, isDir bool) error {
	if strings.HasSuffix(name, "/") {
		if !isDir {
			return refuse("regular entry has a trailing slash")
		}
		name = strings.TrimSuffix(name, "/")
	}
	if !utf8.ValidString(name) || strings.ContainsAny(name, "\\\x00") {
		return refuse("entry name is malformed")
	}
	for segment := range strings.SplitSeq(name, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return refuse("entry name is malformed")
		}
		if strings.Contains(segment, ":") || strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return refuse("entry name has a segment Windows reads differently")
		}
	}
	return nil
}

// installsAsManifest reports whether an entry could land on package/package.json,
// under that spelling or another. Installers strip the first path
// component whatever it is, and the last entry wins, so a tarball holding
// package/package.json and other/package.json would show readers one manifest
// and install another: the manifest confusion ADR 24 exists to prevent. Case is
// folded because the filesystem installing the package may fold it, and the NTFS
// short name counts for the same reason: where 8.3 names are on, writing
// PACKAG~1.JSO writes package.json. The name is also read the way pnpm rewrites it
// on Windows, where package.json? and con/package.json both become package.json.
func installsAsManifest(name string) bool {
	clean := strings.TrimSuffix(name, "/")
	if _, rest, ok := strings.Cut(clean, "/"); ok {
		clean = rest
	}
	return isManifestName(clean) || isManifestName(withoutUnsafeSegments(clean))
}

// isManifestName reports whether a path inside the package is package.json, under
// any case or its 8.3 name.
func isManifestName(name string) bool {
	return strings.EqualFold(name, "package.json") || manifestShortName.MatchString(name)
}

// withoutUnsafeSegments rewrites a path as pnpm does on Windows once any file of a
// package cannot be created: it then imports every file again, with each segment
// passed through the npm package sanitize-filename. That takes out reserved and
// control characters, and turns a device name into nothing, which joins the segment
// after it to the directory before.
func withoutUnsafeSegments(name string) string {
	var kept []string
	for segment := range strings.SplitSeq(name, "/") {
		segment = strings.Map(func(r rune) rune {
			if strings.ContainsRune(`?<>\:*|"`, r) || unicode.IsControl(r) {
				return -1
			}
			return r
		}, segment)
		if windowsDeviceName.MatchString(segment) {
			continue
		}
		if segment = strings.TrimRight(segment, ". "); segment != "" {
			kept = append(kept, segment)
		}
	}
	return strings.Join(kept, "/")
}

// sanitizeManifest drops the fields that describe the registry's copy rather
// than the package. Keys are matched without regard to case because
// encoding/json, which reads these documents later, matches struct fields that way.
func sanitizeManifest(raw []byte) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	// The JSON error is dropped because a json.SyntaxError quotes a byte of the
	// document.
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, refuse("package/package.json is not a JSON object")
	}
	if !manifestStorable(raw) {
		return nil, refuse("package/package.json holds a value that cannot be stored")
	}
	for key := range fields {
		if strings.HasPrefix(key, "_") ||
			strings.EqualFold(key, "dist") || strings.EqualFold(key, "readme") || strings.EqualFold(key, "deprecated") {
			delete(fields, key)
		}
	}
	sanitized, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encoding package/package.json: %w", err)
	}
	return sanitized, nil
}

// manifestStorable reports whether files.metadata, a jsonb column, can hold a
// document that is already known to be valid JSON. Refusing here means a hostile
// manifest gets a 400 rather than a 500 from Postgres. encoding/json accepts all
// of these, and it would quietly replace the bad text with U+FFFD rather than
// report it, so this reads the raw bytes.
func manifestStorable(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	depth := 0
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			end, ok := storableString(raw, i+1)
			if !ok {
				return false
			}
			i = end
		case c == '{', c == '[':
			depth++
			if depth > maxManifestDepth {
				return false
			}
		case c == '}', c == ']':
			depth--
		case c == '-', c >= '0' && c <= '9':
			start := i
			for i+1 < len(raw) && strings.IndexByte("+-.eE0123456789", raw[i+1]) >= 0 {
				i++
			}
			if !storableNumber(string(raw[start : i+1])) {
				return false
			}
		}
	}
	return true
}

// storableString scans the string whose first byte is at start, and returns the
// index of its closing quote. jsonb refuses an escaped NUL and an unpaired
// surrogate.
func storableString(raw []byte, start int) (end int, ok bool) {
	for i := start; ; i++ {
		switch raw[i] {
		case '"':
			return i, true
		case '\\':
			i++
			if raw[i] != 'u' {
				continue
			}
			unit, ok := escapedUnit(raw, i+1)
			i += 4
			switch {
			case !ok, unit == 0, isLowSurrogate(unit):
				return 0, false
			case unit >= 0xD800 && unit < 0xDC00:
				if !bytes.HasPrefix(raw[i+1:], []byte(`\u`)) {
					return 0, false
				}
				low, ok := escapedUnit(raw, i+3)
				if !ok || !isLowSurrogate(low) {
					return 0, false
				}
				i += 6
			}
		}
	}
}

func isLowSurrogate(unit uint16) bool {
	return unit >= 0xDC00 && unit <= 0xDFFF
}

// escapedUnit reads the four hex digits at start.
func escapedUnit(raw []byte, start int) (uint16, bool) {
	unit, err := strconv.ParseUint(string(raw[start:start+4]), 16, 16)
	return uint16(unit), err == nil
}

// storableNumber bounds a number's length and exponent, since jsonb stores it as
// a numeric, which overflows far short of what JSON can spell and expands to its
// full digits well before that.
func storableNumber(number string) bool {
	if len(number) > maxManifestNumber {
		return false
	}
	i := strings.IndexAny(number, "eE")
	if i < 0 {
		return true
	}
	exponent, err := strconv.Atoi(number[i+1:])
	return err == nil && exponent >= -maxManifestExponent && exponent <= maxManifestExponent
}
