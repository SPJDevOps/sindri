package model

import (
	"crypto/sha1" //nolint:gosec // G505: git's blob and tree ids are sha1; they are Hub metadata clients expect, never Sindri's identity
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// This file holds the Hugging Face vocabulary every layer shares (ADR 37): how a
// repository id becomes a package name, what a path or a ref may be, and the
// canonical manifest that makes a commit one subject.

// HFKind is the Hub's repository type as it appears in a package name and in an
// API path: models and datasets are separate namespaces in one repository.
type HFKind string

const (
	// HFModels is a model repository.
	HFModels HFKind = "models"
	// HFDatasets is a dataset repository.
	HFDatasets HFKind = "datasets"
)

const (
	hfMaxPathBytes  = 1024
	hfMaxIDPartLen  = 96
	hfManifestVer   = 1
	hfCommitIDLen   = 40
	hfSHA256HexLen  = 64
	hfLFSPointerFmt = "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n"
)

// ErrInvalidHF means a Hugging Face id, path, or ref breaks the rules.
var ErrInvalidHF = errors.New("invalid Hugging Face name")

// hfReservedSegments are the words the Hub's paths split on, so an id may not
// have a segment spelled like one: the path words of ADR 37 decision 1, and the
// words that follow an id in an /api path. With those reserved, where an id ends
// is never a guess: /api/models/acme/revision/refs is the revision "refs" of
// acme, not the refs of acme/revision, which cannot exist.
var hfReservedSegments = []string{
	"resolve", "api", "datasets", "tree", "blob", "raw", "commit", "lfs", "cas",
	"revision", "refs", "paths-info", "preupload", "branch", "tag", "xet-write-token", "xet-read-token",
}

// Package returns the name a repository id is stored under, as written.
func (k HFKind) Package(id string) string { return string(k) + "/" + id }

// Valid reports whether k is a kind the adapter serves.
func (k HFKind) Valid() bool { return k == HFModels || k == HFDatasets }

// ParseHFPackage splits a package name "models/acme/x" into its kind and id.
func ParseHFPackage(name string) (HFKind, string, bool) {
	kind, id, ok := strings.Cut(name, "/")
	if !ok || id == "" || !HFKind(kind).Valid() {
		return "", "", false
	}
	return HFKind(kind), id, true
}

// HFOrg is the organisation a repository id belongs to: its namespace, or for a
// root-level id the id itself. It is the unit a hosted repository claims
// (ADR 37 decision 6). The result is lowered in ASCII only.
func HFOrg(id string) string {
	org, _, _ := strings.Cut(id, "/")
	return LowerASCII(org)
}

// LowerASCII lowers only ASCII. strings.ToLower folds the Kelvin sign to k,
// which would compare a non-ASCII name against an ASCII row.
func LowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// LowerHFName lowers only ASCII, which is the whole of the name folding a
// Hugging Face package gets: it does not fold "-", "_" and "." together.
func LowerHFName(s string) string { return LowerASCII(strings.TrimSpace(s)) }

// ValidHFRepoID checks a repository id by the rules of huggingface_hub's own
// validator and the extra words the Hub's paths split on. namespaceRequired
// is true for a hosted repository, whose id always has one.
func ValidHFRepoID(id string, namespaceRequired bool) error {
	parts := strings.Split(id, "/")
	if len(parts) > 2 || (namespaceRequired && len(parts) != 2) {
		return fmt.Errorf("%w: repository id %q must be <namespace>/<name>", ErrInvalidHF, id)
	}
	for _, part := range parts {
		if part == "" || len(part) > hfMaxIDPartLen {
			return fmt.Errorf("%w: repository id %q has an empty or overlong part", ErrInvalidHF, id)
		}
		if strings.Contains(part, "--") || strings.Contains(part, "..") ||
			strings.HasPrefix(part, "-") || strings.HasSuffix(part, "-") ||
			strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") {
			return fmt.Errorf("%w: repository id %q has a part with a doubled - or ., or one that starts or ends with either of them", ErrInvalidHF, id)
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '.' && c != '-' {
				return fmt.Errorf("%w: repository id %q has a character outside [A-Za-z0-9_.-]", ErrInvalidHF, id)
			}
		}
		if strings.HasSuffix(strings.ToLower(part), ".git") || slices.Contains(hfReservedSegments, strings.ToLower(part)) {
			return fmt.Errorf("%w: repository id %q has a part the Hub's paths cannot carry", ErrInvalidHF, id)
		}
	}
	return nil
}

// ValidHFFilePath checks a path in a repository's tree, hosted or upstream: valid
// UTF-8, no NUL or control character, no empty, "." or ".." segment, no leading
// or trailing "/", no backslash, no ".git" segment, at most 1024 bytes.
func ValidHFFilePath(p string) error {
	if p == "" || len(p) > hfMaxPathBytes || !utf8.ValidString(p) {
		return fmt.Errorf("%w: path is empty, too long, or not UTF-8", ErrInvalidHF)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, `\`) {
		return fmt.Errorf("%w: path %q has a leading or trailing slash or a backslash", ErrInvalidHF, p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: path has a control character", ErrInvalidHF)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return fmt.Errorf("%w: path %q has an empty, dot, or .git segment", ErrInvalidHF, p)
		}
	}
	return nil
}

// IsCommitID reports whether s is exactly 40 lowercase hex characters, which is
// what huggingface_hub takes for an immutable revision.
func IsCommitID(s string) bool { return isLowerHex(s, hfCommitIDLen) }

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// HFRef is a canonical ref name and its kind. Kind is empty when the name did
// not say (a plain name can be either).
type HFRef struct {
	Name string
	Kind string // "branch", "tag", or ""
}

// ParseHFRef canonicalises a ref name: refs/heads/X and refs/tags/X become X with
// a kind, a plain X names that ref. It applies git check-ref-format and refuses a
// name that fully matches 40 or 64 hex, which a client would take for a commit.
func ParseHFRef(name string) (HFRef, error) {
	ref := HFRef{Name: name}
	switch {
	case strings.HasPrefix(name, "refs/heads/"):
		ref = HFRef{Name: strings.TrimPrefix(name, "refs/heads/"), Kind: "branch"}
	case strings.HasPrefix(name, "refs/tags/"):
		ref = HFRef{Name: strings.TrimPrefix(name, "refs/tags/"), Kind: "tag"}
	}
	if err := checkRefFormat(ref.Name); err != nil {
		return HFRef{}, err
	}
	if isLowerHex(strings.ToLower(ref.Name), hfCommitIDLen) || isLowerHex(strings.ToLower(ref.Name), hfSHA256HexLen) {
		return HFRef{}, fmt.Errorf("%w: ref %q looks like a commit id", ErrInvalidHF, ref.Name)
	}
	return ref, nil
}

func checkRefFormat(name string) error {
	bad := func(why string) error { return fmt.Errorf("%w: ref %q %s", ErrInvalidHF, name, why) }
	if name == "" || name == "@" || len(name) > 255 {
		return bad("is empty, @, or too long")
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") ||
		strings.HasSuffix(name, ".") || strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return bad("breaks git check-ref-format")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return bad("has a character git refuses")
		}
	}
	if !utf8.ValidString(name) {
		return bad("is not UTF-8")
	}
	for _, comp := range strings.Split(name, "/") {
		if strings.HasPrefix(comp, ".") || strings.HasSuffix(comp, ".lock") {
			return bad("has a component starting with . or ending in .lock")
		}
	}
	return nil
}

// HFLFS is the pointer information of a large file in a tree entry.
type HFLFS struct {
	OID         Digest // sha256 of the content
	Size        int64
	PointerSize int64
}

// HFEntry is one entry of a tree document: what the adapter renders and a proxy
// keeps of an upstream entry.
type HFEntry struct {
	Type string // "file" or "directory"
	Path string
	Size int64
	OID  string // git blob sha1 (the pointer's, for an LFS file)
	LFS  *HFLFS
}

// HFRevision is the allowlisted part of a repository document at a revision.
type HFRevision struct {
	ID       string
	SHA      string // the 40-hex commit
	Private  bool
	Gated    bool
	Disabled bool
	Siblings []string
}

// Refused says whether a proxy must not serve the repository this document
// describes. A repository the Hub has disabled is always refused: allowGated is
// the operator's answer to licence gates and private access, not to a repository
// the Hub itself has taken down. The adapter and the UI ask this one question.
func (r HFRevision) Refused(allowGated bool) bool {
	return r.Disabled || ((r.Private || r.Gated) && !allowGated)
}

// HFManifestFile is one file of a commit's tree as the manifest records it.
type HFManifestFile struct {
	Path   string
	SHA256 Digest
	Size   int64
}

// CanonicalHFManifest returns the RFC 8785 (JCS) form of a tree:
// {"files":[{"path":..,"sha256":..,"size":..},...],"version":1}, files sorted by
// path in byte order. Keys inside each object are already in sorted order, and
// integers are written as integers. The input slice is not modified.
func CanonicalHFManifest(files []HFManifestFile) []byte {
	sorted := slices.Clone(files)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	b := []byte(`{"files":[`)
	for i, f := range sorted {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, `{"path":`...)
		b = appendJCSString(b, f.Path)
		b = append(b, `,"sha256":`...)
		b = appendJCSString(b, f.SHA256.Hex())
		b = append(b, `,"size":`...)
		b = strconv.AppendInt(b, f.Size, 10)
		b = append(b, '}')
	}
	b = append(b, `],"version":`...)
	b = strconv.AppendInt(b, hfManifestVer, 10)
	return append(b, '}')
}

// appendJCSString writes s as RFC 8785 requires: the two-character escapes for
// quote, backslash and the five control characters that have one, \u00xx in
// lowercase for the other controls, and everything else as is, UTF-8 and all.
func appendJCSString(b []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"
	b = append(b, '"')
	for _, r := range s {
		switch {
		case r == '"':
			b = append(b, `\"`...)
		case r == '\\':
			b = append(b, `\\`...)
		case r == '\b':
			b = append(b, `\b`...)
		case r == '\t':
			b = append(b, `\t`...)
		case r == '\n':
			b = append(b, `\n`...)
		case r == '\f':
			b = append(b, `\f`...)
		case r == '\r':
			b = append(b, `\r`...)
		case r < 0x20:
			b = append(b, '\\', 'u', '0', '0', hexDigits[r>>4], hexDigits[r&0xf])
		default:
			b = utf8.AppendRune(b, r)
		}
	}
	return append(b, '"')
}

// HFCommitID is the id clients see for a commit: the first 40 hex characters of
// its manifest's sha256 (ADR 37 decision 3).
func HFCommitID(manifest Digest) string { return manifest.Hex()[:hfCommitIDLen] }

// NewGitBlobHash returns a sha1 already fed git's blob header for a blob of
// size bytes. Write the content to it, then GitOID gives the id the Hub reports.
// Registry, proxy and tests all use this one hasher.
func NewGitBlobHash(size int64) hash.Hash {
	h := sha1.New() //nolint:gosec // G401: as at the import
	_, _ = fmt.Fprintf(h, "blob %d\x00", size)
	return h
}

// GitOID is the hex id of the blob a NewGitBlobHash has been written.
func GitOID(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// GitBlobOID is the sha1 git gives a blob of content, as the Hub reports it.
func GitBlobOID(content []byte) string {
	h := NewGitBlobHash(int64(len(content)))
	_, _ = h.Write(content)
	return GitOID(h)
}

// HFLFSPointer is the git-lfs pointer file for an object. Its git blob id is the
// oid a tree reports for the LFS file.
func HFLFSPointer(sha256Hex string, size int64) []byte {
	return fmt.Appendf(nil, hfLFSPointerFmt, sha256Hex, size)
}

// HFDirOID is a stable 40-hex id for a directory entry, derived from what is in
// it. It is not git's tree id: nothing here builds git trees, and clients treat
// the value as opaque.
func HFDirOID(dir string, children []HFEntry) string {
	h := sha256.New()
	_, _ = h.Write([]byte("dir\x00" + dir + "\x00"))
	for _, c := range children {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00", c.Path, c.OID, c.Size)
	}
	return hex.EncodeToString(h.Sum(nil))[:hfCommitIDLen]
}

// ListHFTree turns a flat list of file entries into what a tree listing at
// dir answers: with recursive, every file under dir plus the directories on the
// way, otherwise the files and directories directly inside it. dir has no
// trailing slash; "" is the root. Entries come back sorted by path.
func ListHFTree(files []HFEntry, dir string, recursive bool) []HFEntry {
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	var out []HFEntry
	dirs := map[string][]HFEntry{}
	for _, f := range files {
		if !strings.HasPrefix(f.Path, prefix) {
			continue
		}
		rest := f.Path[len(prefix):]
		if recursive {
			out = append(out, f)
			segs := strings.Split(rest, "/")
			for i := 1; i < len(segs); i++ {
				d := prefix + strings.Join(segs[:i], "/")
				dirs[d] = append(dirs[d], f)
			}
			continue
		}
		first, _, nested := strings.Cut(rest, "/")
		if !nested {
			out = append(out, f)
			continue
		}
		d := prefix + first
		dirs[d] = append(dirs[d], f)
	}
	for d, children := range dirs {
		out = append(out, HFEntry{Type: "directory", Path: d, OID: HFDirOID(d, children)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
