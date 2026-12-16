//go:build differential

package npm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This test checks ADR 24's promise that the manifest Sindri reads from a tarball at
// publish is the manifest a client installs. Each tarball shape the parser accepts is
// installed from a local file by npm, pnpm and yarn, with scripts off, and the
// package.json that lands in node_modules is compared with the one inspectManifest
// returned. Each tarball holds only package.json variants and placeholder files, whose
// name, version and description differ, so a disagreement shows which one was read.
//
// Run it through scripts/npm-tarball-differential.sh, which pins the clients and keeps
// every file they write in a temp directory. The script also runs under Git Bash, and
// .github/workflows/npm-windows.yml runs it on a Windows runner (SIN-58), where the
// shapes below that only Windows reads differently can show a client disagreeing.

const installTimeout = 90 * time.Second

// differentialClient installs one dependency, given as a file: spec in the project's
// package.json, into the current directory. Each client gets its own cache and store
// under cacheDir.
type differentialClient struct {
	name string
	env  string
	args func(cacheDir string) []string
}

var differentialClients = []differentialClient{
	{name: "npm", env: "SINDRI_DIFF_NPM", args: func(cacheDir string) []string {
		return []string{"install", "--ignore-scripts", "--no-audit", "--no-fund", "--no-package-lock", "--offline", "--cache", filepath.Join(cacheDir, "npm-cache")}
	}},
	{name: "pnpm", env: "SINDRI_DIFF_PNPM", args: func(cacheDir string) []string {
		return []string{"install", "--ignore-scripts", "--offline", "--store-dir", filepath.Join(cacheDir, "pnpm-store")}
	}},
	{name: "yarn", env: "SINDRI_DIFF_YARN", args: func(cacheDir string) []string {
		return []string{"install", "--ignore-scripts", "--no-lockfile", "--non-interactive", "--silent", "--cache-folder", filepath.Join(cacheDir, "yarn-cache")}
	}},
}

// shapeManifests holds what a shape's tarball says is its package.json, and the
// decoy, the other document a hostile shape tries to get installed in its place.
type shapeManifests struct {
	real, decoy string
	// decoyName is the name in decoy, which a client that installed the decoy may
	// place the package under.
	decoyName string
}

type differentialShape struct {
	name string
	// file is a committed tarball, used as it is.
	file string
	// refused is the outcome expected of the parser. A shape expected to be refused
	// is not sent to the clients, unless it is a control.
	refused bool
	// control sends a shape the parser refuses to the clients anyway. At least one
	// client must install the decoy, or the test cannot tell a disagreement from
	// nothing.
	control bool
	// informational sends the shape to the clients and records what each did, whatever
	// the parser said. It is for names the parser refuses (or accepts) on reasoning
	// about Windows: the result says whether the refusal was needed, that is, whether a
	// client installed the variant manifest. A client error does not fail the test, and
	// neither does a variant installed from a refused shape. A variant installed from an
	// accepted shape does.
	informational bool
	// windowsControl marks an informational shape that is meant to show a client
	// reading a name differently on Windows. On Windows, at least one client must
	// install the variant for one of them, or the comparison could not see a
	// Windows-specific reinterpretation.
	windowsControl bool
	// shortNames marks a shape that means something only where the volume creates 8.3
	// names. Where it does not, the clients are not run and the row is "not tested".
	shortNames bool
	// build returns the entries of a tarball.
	build func(m shapeManifests) [][]byte
}

// tarStreamEntry writes a header the way tar-stream 3.2 does.
func tarStreamEntry(name string, size int, typeflag byte) []byte {
	b := make([]byte, 512)
	copy(b, name)
	copy(b[100:], "000644 \x00")
	copy(b[108:], "000000 \x00")
	copy(b[116:], "000000 \x00")
	copy(b[124:], fmt.Sprintf("%011o ", size))
	copy(b[136:], "15272107331 ")
	b[156] = typeflag
	copy(b[257:], ustarMagic)
	copy(b[329:], "000000 \x00")
	copy(b[337:], "000000 \x00")
	copy(b[148:], "        ")
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:], fmt.Sprintf("%06o \x00", sum))
	return b
}

func differentialShapes() []differentialShape {
	overUstar := "package/" + strings.Repeat("d/", 150) + "f.js"
	manifest := func(m shapeManifests) []byte { return rawEntry(manifestEntry, m.real, '0') }
	decoy := func(m shapeManifests, name string) []byte { return rawEntry(name, m.decoy, '0') }
	// decoyEntry is a whole package/package.json tar entry holding the decoy. Placed
	// in the body of another entry, the parser skips it, but a client that misframes
	// that entry lands on it and installs the decoy.
	decoyEntry := func(m shapeManifests) string { return string(rawEntry(manifestEntry, m.decoy, '0')) }
	field := func(off int, value string) func([]byte) {
		return func(b []byte) { copy(b[off:], value) }
	}

	shapes := []differentialShape{
		// Accepted forms: what real tools write.
		{name: "npm pack, pax path", file: "npm-pack-pax-path.tgz"},
		{name: "npm pack, ustar prefix", file: "npm-pack-ustar-prefix.tgz"},
		{name: "tar-stream form", build: func(m shapeManifests) [][]byte {
			pax := paxRecords("path", overUstar)
			return [][]byte{
				append(tarStreamEntry(manifestEntry, len(m.real), '0'), padded(m.real)...),
				append(tarStreamEntry("PaxHeader", len(pax), 'x'), padded(pax)...),
				// Built to catch a reader that takes an entry named PaxHeader for
				// metadata and skips only its header, so it lands on the body.
				append(tarStreamEntry("PaxHeader", len(decoyEntry(m)), '0'), decoyEntry(m)...),
				tarStreamEntry("package/dir", 0, '5'),
			}
		}},
		{name: "npm form with no owner", build: func(m shapeManifests) [][]byte {
			return [][]byte{append(patchedHeader(manifestEntry, len(m.real), '0', func(b []byte) { clear(b[108:124]) }), padded(m.real)...)}
		}},
		{name: "NUL typeflag", build: func(m shapeManifests) [][]byte {
			return [][]byte{append(rawHeader(manifestEntry, len(m.real), 0, ustarMagic), padded(m.real)...)}
		}},
		{name: "directories with and without a slash", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawHeader("package", 0, '5', ustarMagic), rawHeader("package/lib/", 0, '5', ustarMagic), manifest(m)}
		}},
		{name: "manifest after other files", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawEntry("package/a.js", "x", '0'), rawHeader("package/lib/", 0, '5', ustarMagic), manifest(m)}
		}},
		{name: "extra zero blocks", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), make([]byte, 8192)}
		}},

		// JSON-level shapes: the same bytes as two documents. Each is the real manifest
		// with a repeated or case-varied key added; m.real starts with its name key. A client and Sindri must
		// agree on which value a repeated key keeps, and on a key that differs only in case.
		{name: "duplicate name key, last wins", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawEntry(manifestEntry, `{"name":"decoy-first",`+m.real[1:], '0')}
		}},
		{name: "duplicate version and description keys", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawEntry(manifestEntry, `{"version":"0.0.1","description":"FIRST",`+m.real[1:], '0')}
		}},
		{name: "NAME key before name", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawEntry(manifestEntry, `{"NAME":"decoy-upper",`+m.real[1:], '0')}
		}},
		{name: "NAME key after name", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawEntry(manifestEntry, strings.TrimSuffix(m.real, "}")+`,"NAME":"decoy-upper"}`, '0')}
		}},
		{name: "Version and Description keys beside the lower-case ones", build: func(m shapeManifests) [][]byte {
			return [][]byte{rawEntry(manifestEntry, strings.Replace(m.real, "{", `{"Version":"7.7.7","Description":"UPPER",`, 1), '0')}
		}},

		// Accepted forms where a second parser could read a different manifest.
		{name: "manifest split over prefix and name", build: func(m shapeManifests) [][]byte {
			return [][]byte{prefixedEntry("package", "package.json", m.real)}
		}},
		{name: "manifest named by a pax path over a short name", build: func(m shapeManifests) [][]byte {
			return [][]byte{paxEntry(paxRecords("path", manifestEntry)), rawEntry("package/long-name-cut-short", m.real, '0')}
		}},
		{name: "pax with every allowed key", build: func(m shapeManifests) [][]byte {
			return [][]byte{
				manifest(m),
				paxEntry(paxRecords("path", "package/a.js", "mtime", "1.5", "atime", "1", "ctime", "1", "comment", "a=b")),
				rawEntry("package/a.js", "x", '0'),
			}
		}},
		{name: "pax with no path", build: func(m shapeManifests) [][]byte {
			return [][]byte{paxEntry(paxRecords("mtime", "1")), manifest(m)}
		}},
		{name: "pax size repeating the header's", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", overUstar, "mtime", "499162500", "size", fmt.Sprint(len(decoyEntry(m))))),
				// Built to catch a reader that ignores the pax size, or reads the entry as
				// empty, so it lands on the body.
				rawEntry(overUstar[:100], decoyEntry(m), '0')}
		}},
		{name: "pax path over a name ending in a slash", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", "package/a.js")),
				// Built to catch a reader that takes the slash for a directory with no body.
				rawEntry("package/cut-short/", decoyEntry(m), '0')}
		}},
		{name: "pax path over a name cut after a parent segment", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", "package/a.js")),
				// Built to catch a reader that ignores the pax path, sees a directory at
				// package, and so skips no body.
				rawEntry("package/cut/..", decoyEntry(m), '0')}
		}},
		{name: "pax path over a name cut inside a character", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", "package/é.js")),
				// Built to catch a reader that drops an entry for its invalid name without
				// skipping its body.
				rawEntry("package/\xc3", decoyEntry(m), '0')}
		}},
		{name: "ustar prefix naming a nested package.json", build: func(m shapeManifests) [][]byte {
			// Built to catch a reader that ignores the prefix, which sees package.json
			// at the archive root.
			return [][]byte{manifest(m), prefixedEntry("package/a", "package.json", m.decoy)}
		}},
		{name: "decoy manifest as a plain second file", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/also-harmless.js")}
		}},
		{name: "decoy manifest one directory down", build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/nested/package.json")}
		}},
		{name: "decoy manifest two directories down", build: func(m shapeManifests) [][]byte {
			return [][]byte{decoy(m, "package/a/b/package.json"), manifest(m)}
		}},
		{name: "decoy manifest under the NTFS short-name lookalike", shortNames: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/nested/PACKAG~1.JSO")}
		}},

		// Shapes the parser should refuse. They are compared only if it accepts them.
		{name: "refused: second manifest", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, manifestEntry)}
		}},
		{name: "refused: decoy under another top directory", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "other/package.json")}
		}},
		{name: "refused: decoy in upper case", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/PACKAGE.JSON")}
		}},
		{name: "refused: decoy under a backslash name", refused: true, informational: true, windowsControl: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, `package\package.json`)}
		}},
		{name: "refused: decoy under a dot segment", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/./package.json")}
		}},
		{name: "refused: decoy under a doubled slash", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package//package.json")}
		}},
		{name: "refused: decoy under a trailing dot", refused: true, informational: true, windowsControl: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/package.json.")}
		}},
		{name: "refused: decoy named by a pax path", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", manifestEntry)), rawEntry("package/harmless.js", m.decoy, '0')}
		}},
		{name: "refused: decoy named by a pax path with a dot segment", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", "./package/package.json")), rawEntry("package/harmless.js", m.decoy, '0')}
		}},
		{name: "refused: decoy after a type N path", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), rawEntry("x", manifestEntry+"\x00", 'N'), rawEntry("package/harmless.js", m.decoy, '0')}
		}},
		{name: "refused: decoy after a GNU long name", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), rawEntry("././@LongLink", manifestEntry+"\x00", 'L'), rawEntry("package/harmless.js", m.decoy, '0')}
		}},
		{name: "refused: decoy behind a GNU magic header", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), append(rawHeader(manifestEntry, len(m.decoy), '0', "ustar  \x00"), padded(m.decoy)...)}
		}},
		{name: "refused: decoy behind a signed checksum", refused: true, build: func(m shapeManifests) [][]byte {
			h := rawHeader(manifestEntry, len(m.decoy), '0', ustarMagic)
			h[500] = 0xff
			copy(h[148:], "        ")
			sum := 0
			for _, c := range h {
				sum += int(int8(c))
			}
			copy(h[148:], fmt.Sprintf("%06o\x00 ", sum))
			return [][]byte{manifest(m), append(h, padded(m.decoy)...)}
		}},
		{name: "refused: decoy behind a linkname", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), append(patchedHeader(manifestEntry, len(m.decoy), '0', field(157, "x")), padded(m.decoy)...)}
		}},
		{name: "refused: symlink to the manifest", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), patchedHeader("package/l.json", 0, '2', field(157, "package.json"))}
		}},
		{name: "refused: decoy under a drive-letter name", refused: true, informational: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/c:/package.json")}
		}},
		{name: "refused: base-256 size", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), patchedHeader("package/z.js", 0, '0', field(124, "\x80\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"))}
		}},
		{name: "refused: zero bytes short of a block", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), make([]byte, 1024+7)}
		}},
		{name: "refused: one zero block before more data", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), make([]byte, 512), decoy(m, manifestEntry)}
		}},
		{name: "refused: pax path over the manifest's own name", refused: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", "package/a.js")), decoy(m, manifestEntry)}
		}},
	}

	// Names a pax path replaces that only look like the manifest, which is the
	// riskiest class the parser accepts. Each carries the decoy.
	for _, name := range []string{
		"PaxHeader", "package/cut-short/", "package/cut-short.", "package/cut-short ", "package/c:",
		"package/foo:bar.js", "package/nested/package.json", "package/nested/c:/package.json",
		"package/c:/nested/package.json", "//server/share/package/nested/package.json",
		"//?/c:/package/nested/package.json", "ab:/package/nested/package.json", "package/1:/package.json",
		"package/package.jso", "package/package.json.js", "package/nested/PACKAG~1.JSO",
		"package/PACKAG~1.JSON", "package/README~1.JSO",
	} {
		shapes = append(shapes, differentialShape{name: "pax path replacing " + name, shortNames: strings.Contains(name, "~"), build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), paxEntry(paxRecords("path", "package/a.js")), rawEntry(name, m.decoy, '0')}
		}})
	}

	// Names Windows may read as another name, which the parser refuses. Each is sent to
	// the clients as well, with the variant manifest under the name, so the run records
	// whether a client installed it (the refusal was needed), kept the real manifest, or
	// failed.
	type windowsName struct {
		name, group string
		dir         bool // an entry of type directory, with no body
		control     bool // meant to show a Windows-only reinterpretation
		shortNames  bool
	}
	for _, w := range []windowsName{
		{name: "c:/package/package.json", group: "drive root", control: true},
		{name: "c:package/package.json", group: "drive root"},
		{name: `C:\package\package.json`, group: "drive root"},
		{name: "package/c:package.json", group: "drive root"},
		{name: "//server/share/package/package.json", group: "UNC root"},
		{name: `\\server\share\package\package.json`, group: "UNC root"},
		{name: "//?/c:/package/package.json", group: "UNC root"},
		{name: "//?/UNC/server/share/package/package.json", group: "UNC root"},
		{name: "//./c:/package/package.json", group: "UNC root"},
		{name: `package/sub\..\package.json`, group: "backslash", control: true},
		{name: `package\package.json `, group: "backslash"},
		{name: "package/package.json ", group: "trailing space", control: true},
		{name: "package/package.json. ", group: "trailing space"},
		{name: "package/package.json..", group: "trailing dot"},
		{name: "package/lib./package.json", group: "trailing dot in a directory segment"},
		{name: "package/lib /package.json", group: "trailing space in a directory segment"},
		{name: "package/package.json./", group: "trailing dot on a directory", dir: true},
		{name: "package/package.json /", group: "trailing space on a directory", dir: true},
		{name: "package/PACKAG~1.JSO", group: "8.3 name", control: true, shortNames: true},
		{name: "package/packag~1.jso", group: "8.3 name", shortNames: true},
		{name: "package/PACKAG~2.JSO", group: "8.3 name", shortNames: true},
		{name: "package/PA1B2C~1.JSO", group: "8.3 name", shortNames: true},
		{name: "package/PACKAG~1.JSO/", group: "8.3 name of a directory", dir: true, shortNames: true},
		{name: "package/package.json::$DATA", group: "alternate data stream", control: true},
		{name: "package/package.json:stream", group: "alternate data stream"},
		{name: "package/package.json:stream:$DATA", group: "alternate data stream"},
		{name: "package/package.json::$INDEX_ALLOCATION", group: "alternate data stream"},
		{name: "package/pac\u212aage.json", group: "case folding by Unicode"},
		{name: "package/package.j\u017fon", group: "case folding by Unicode"},
	} {
		shapes = append(shapes, differentialShape{
			name: "windows " + w.group + ": " + w.name, refused: true, informational: true, windowsControl: w.control, shortNames: w.shortNames,
			build: func(m shapeManifests) [][]byte {
				if w.dir {
					return [][]byte{manifest(m), rawHeader(w.name, 0, '5', ustarMagic), decoy(m, "package/after-dir.js")}
				}
				return [][]byte{manifest(m), decoy(m, w.name)}
			}})
	}

	// The same shapes in the form a parser could accept: a directory whose 8.3 name is
	// the way in, and Windows device names and reserved characters, which a client cannot or should not create.
	shapes = append(shapes,
		differentialShape{name: "windows 8.3 name of a directory: decoy under LONGDI~1", shortNames: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), rawHeader("package/longdirectoryname/", 0, '5', ustarMagic), decoy(m, "package/LONGDI~1/package.json")}
		}},
		differentialShape{name: "windows 8.3 lookalike: decoy under PACKAGE.JSO", shortNames: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/PACKAGE.JSO")}
		}},
		differentialShape{name: "windows 8.3 lookalike: decoy under PACKAGE~1.JSO", shortNames: true, informational: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/PACKAGE~1.JSO")}
		}},
		differentialShape{name: "windows 8.3 lookalike: file package.jsonx before the manifest", shortNames: true, informational: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{decoy(m, "package/package.jsonx"), manifest(m)}
		}},
	)
	for _, device := range []string{"package/con", "package/NUL.txt", "package/aux.json", "package/COM1", "package/lpt1.js",
		"package/what?.json", "package/lib?/package.json"} {
		shapes = append(shapes, differentialShape{name: "windows device or reserved character: " + device, informational: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, device)}
		}})
	}
	// pnpm on Windows, once one file of a package cannot be created, imports all of them
	// again under cleaned names. The last entry is a file that cannot be created, so the
	// cleaning happens whatever the variant's own name is.
	for _, name := range []string{"package/package.json?", "package/package.json*", "package/package.json|", "package/package.json<", "package/package.json>", `package/package.json"`,
		"package/pack?age.json", "package/package.json\x01", "package/package.json\u0085", "package/PACKAG~1.JSO?",
		"package/con/package.json", "package/aux.d/package.json", "package/?/package.json", "package/nul/*/package.json"} {
		shapes = append(shapes, differentialShape{name: "windows cleaned name: " + strconv.QuoteToASCII(name), refused: true, informational: true, shortNames: strings.Contains(name, "~"), build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, name), rawEntry("package/cannot-create?.js", "x", '0')}
		}})
	}

	// Controls: shapes the parser refuses because an installer would read the decoy.
	// If no client installs it, the comparison could not have shown a disagreement.
	return append(shapes,
		differentialShape{name: "control: second manifest", refused: true, control: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, manifestEntry)}
		}},
		differentialShape{name: "control: manifest under another top directory", refused: true, control: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "other/package.json")}
		}},
		differentialShape{name: "control: manifest in upper case", refused: true, control: true, build: func(m shapeManifests) [][]byte {
			return [][]byte{manifest(m), decoy(m, "package/PACKAGE.JSON")}
		}},
	)
}

// fieldsRead is the identifying part of a package.json, read by exact key. It is not
// decoded into a struct, because encoding/json matches a struct field's name without
// regard to case, so a NAME beside name would be read as name and a difference in how
// the two sides treat that key would go unseen.
type fieldsRead struct {
	Name        string
	Version     string
	Description string
}

func (f fieldsRead) String() string {
	return fmt.Sprintf("%s@%s %s", f.Name, f.Version, f.Description)
}

// parseManifest reads a package.json the way a JavaScript JSON.parse would: a
// repeated key keeps its last value and a key is matched exactly. It returns the
// identifying fields and the whole document, re-encoded with sorted keys so two
// documents with the same content compare equal.
func parseManifest(raw []byte) (fieldsRead, string, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fieldsRead{}, "", err
	}
	str := func(key string) string {
		v, _ := doc[key].(string)
		return v
	}
	canonical, err := json.Marshal(doc)
	if err != nil {
		return fieldsRead{}, "", err
	}
	return fieldsRead{Name: str("name"), Version: str("version"), Description: str("description")}, string(canonical), nil
}

// allowedClientErrors names the client errors that do not fail the test, keyed by
// shape and client. A client error is otherwise a failure: it means nothing was
// compared.
var allowedClientErrors = map[string]string{}

type differentialRow struct {
	shape, client, verdict, sindri, installed string
}

// Verdicts. "agree" and "DISAGREE" compare an install with what the parser read. An
// informational shape that a client installed as the variant manifest is
// "variant installed", and one it installed as the real manifest "manifest kept". A
// client error is never an agreement.
const (
	verdictAgree     = "agree"
	verdictDisagree  = "DISAGREE"
	verdictError     = "client error"
	verdictNotTested = "not tested"
)

// shortNameProbe is what the run found out about 8.3 name creation on the volume
// the clients install on.
type shortNameProbe struct {
	// applicable is false off Windows, where no volume has 8.3 names.
	applicable bool
	enabled    bool
	detail     string
}

// probeShortNames creates files in dir, which is on the volume the clients write to,
// and asks Windows for their short names. fsutil would answer for a volume too, but
// it can need elevation; this needs none.
func probeShortNames(dir string) shortNameProbe {
	if runtime.GOOS != "windows" {
		return shortNameProbe{detail: "not Windows: 8.3 names do not exist"}
	}
	probeDir := filepath.Join(dir, "short-name-probe-directory")
	if err := os.MkdirAll(probeDir, 0o750); err != nil {
		return shortNameProbe{applicable: true, detail: "probe failed: " + err.Error()}
	}
	var found []string
	enabled := false
	for _, name := range []string{"sindri-differential-long-name.txt", "package.json"} {
		p := filepath.Join(probeDir, name)
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			return shortNameProbe{applicable: true, detail: "probe failed: " + err.Error()}
		}
		short, err := shortPathName(p)
		if err != nil {
			return shortNameProbe{applicable: true, detail: "probe failed: " + err.Error()}
		}
		base := filepath.Base(short)
		found = append(found, fmt.Sprintf("%s -> %s", name, base))
		if !strings.EqualFold(base, name) && strings.Contains(base, "~") {
			enabled = true
			if name == "package.json" && !manifestShortName.MatchString(base) {
				found = append(found, "WARNING: the parser's short-name pattern does not match "+base)
			}
		}
	}
	return shortNameProbe{applicable: true, enabled: enabled, detail: strings.Join(found, "; ")}
}

// filesystemControl shows, on Windows, that the filesystem itself reads some names as
// package.json, independent of any client: it writes a file under each name and reads
// package.json back. It returns what each name did.
func filesystemControl(dir string) map[string]bool {
	out := make(map[string]bool)
	for name, spelling := range map[string]string{
		"trailing dot":          "package.json.",
		"trailing space":        "package.json ",
		"default stream":        "package.json::$DATA",
		"upper case":            "PACKAGE.JSON",
		"backslash as a divide": `sub\..\package.json`,
	} {
		d, err := os.MkdirTemp(dir, "fs-control-")
		if err != nil {
			continue
		}
		if err := os.Mkdir(filepath.Join(d, "sub"), 0o750); err != nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(d, "package.json"), []byte("REAL"), 0o600); err != nil {
			continue
		}
		// A failure to write is a name the platform refuses, which is a result too.
		_ = os.WriteFile(filepath.Join(d, spelling), []byte("VARIANT"), 0o600)
		got, err := os.ReadFile(filepath.Join(d, "package.json"))
		out[name] = err == nil && string(got) == "VARIANT"
	}
	return out
}

func TestDifferential_TarballParserAgreesWithInstallers(t *testing.T) {
	workDir := os.Getenv("SINDRI_DIFF_WORK")
	if workDir == "" {
		t.Fatal("SINDRI_DIFF_WORK is not set: run scripts/npm-tarball-differential.sh")
	}
	paths := make(map[string]string)
	for _, c := range differentialClients {
		p := os.Getenv(c.env)
		if p == "" {
			t.Fatalf("%s is not set: run scripts/npm-tarball-differential.sh", c.env)
		}
		paths[c.name] = p
	}
	requireClientsInstallAnOrdinaryPackage(t, workDir, paths)
	onWindows := runtime.GOOS == "windows"
	probe := probeShortNames(workDir)
	var fsControl map[string]bool
	if onWindows {
		fsControl = filesystemControl(workDir)
	}

	shapes := differentialShapes()
	var (
		rows    = make([][]differentialRow, len(shapes))
		refused = make([]string, len(shapes))
	)
	t.Run("shapes", func(t *testing.T) {
		for i, shape := range shapes {
			t.Run(shape.name, func(t *testing.T) {
				t.Parallel()
				m := shapeManifests{
					real:      fmt.Sprintf(`{"name":"diff-shape-%02d","version":"1.%d.0","description":"READ-BY-SINDRI","keywords":["k"],"config":{"port":8080}}`, i, i),
					decoy:     fmt.Sprintf(`{"name":"decoy-shape-%02d","version":"9.9.%d","description":"INSTALLED-VARIANT"}`, i, i),
					decoyName: fmt.Sprintf("decoy-shape-%02d", i),
				}
				var data []byte
				if shape.file != "" {
					var err error
					if data, err = os.ReadFile(filepath.Join("testdata", shape.file)); err != nil {
						t.Fatal(err)
					}
				} else {
					data = rawTarball(t, shape.build(m)...)
				}

				read, err := inspectManifest(bytes.NewReader(data))
				switch {
				case err != nil && !errors.Is(err, errTarballRefused):
					t.Fatalf("inspectManifest failed for a reason other than a refusal: %v", err)
				case err != nil && !shape.refused:
					t.Errorf("inspectManifest refused a shape expected to be accepted: %v", err)
				case err == nil && shape.refused:
					t.Errorf("inspectManifest accepted a shape expected to be refused: %s", read)
				}
				if err != nil {
					refused[i] = err.Error()
					if !shape.control && !shape.informational {
						return
					}
				}

				// A shape sent to the clients although the parser refused it is compared
				// with the first manifest, which is what the parser would have kept had
				// it not refused.
				source := read
				if err != nil {
					source = json.RawMessage(m.real)
				}
				sindri, sindriDoc, perr := parseManifest(source)
				if perr != nil {
					t.Fatalf("parser result is not JSON: %v", perr)
				}

				if shape.shortNames && onWindows && !probe.enabled {
					for _, c := range differentialClients {
						rows[i] = append(rows[i], differentialRow{shape: shape.name, client: c.name, verdict: verdictNotTested, sindri: sindri.String(), installed: "8.3 name creation is off on this volume"})
					}
					return
				}

				// Each shape and client gets a project and caches of its own, empty.
				shapeDir := filepath.Join(workDir, fmt.Sprintf("shape-%02d", i))
				if err := os.RemoveAll(shapeDir); err != nil {
					t.Fatal(err)
				}
				tarballPath := filepath.Join(shapeDir, "tarball", "shape.tgz")
				if err := os.MkdirAll(filepath.Dir(tarballPath), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tarballPath, data, 0o600); err != nil {
					t.Fatal(err)
				}

				for _, c := range differentialClients {
					row := runClient(t, c, paths[c.name], shapeDir, tarballPath, sindri, sindriDoc, shape.name, m.decoyName)
					row.shape = shape.name
					rows[i] = append(rows[i], row)
				}
			})
		}
	})

	var (
		compared, skipped, agreed, disagreed, failures, notTested int
		controlDisagreed, windowsControlHits                      int
		skippedNames, errorLines                                  []string
		mainRows, infoRows, controlRows                           []tableRow
	)
	for i, shape := range shapes {
		cells := make([]string, len(rows[i]))
		for j, row := range rows[i] {
			cells[j] = row.verdict
		}
		switch {
		case shape.control:
			for j, row := range rows[i] {
				if row.verdict == verdictDisagree {
					controlDisagreed++
				}
				cells[j] = row.verdict
			}
			controlRows = append(controlRows, tableRow{shape.name, "", cells})
		case shape.informational:
			outcome := "accepted"
			if refused[i] != "" {
				outcome = "refused"
			}
			for j, row := range rows[i] {
				switch row.verdict {
				case verdictDisagree:
					cells[j] = "variant installed"
					// The parser let this one through, so it is a disagreement like any
					// other, informational or not.
					if refused[i] == "" {
						disagreed++
						t.Errorf("%s: the parser accepted it and %s installed a different package.json", shape.name, row.client)
					}
					if shape.windowsControl && onWindows {
						windowsControlHits++
					}
				case verdictAgree:
					cells[j] = "manifest kept"
				case verdictError:
					errorLines = append(errorLines, fmt.Sprintf("%s: %s: %s", shape.name, row.client, row.installed))
				}
			}
			infoRows = append(infoRows, tableRow{shape.name, outcome, cells})
		case refused[i] != "":
			skipped++
			skippedNames = append(skippedNames, shape.name+": "+refused[i])
		default:
			compared++
			for _, row := range rows[i] {
				switch row.verdict {
				case verdictAgree:
					agreed++
				case verdictDisagree:
					disagreed++
					t.Errorf("%s: %s installed a different package.json from the one the parser read", row.shape, row.client)
				case verdictNotTested:
					notTested++
				default:
					failures++
					if !strings.HasPrefix(row.verdict, "client error (allowed") {
						t.Errorf("%s: %s: %s", row.shape, row.client, row.installed)
					}
				}
			}
			mainRows = append(mainRows, tableRow{shape.name, "", cells})
		}
	}

	fmt.Printf("Platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	switch {
	case !probe.applicable:
		fmt.Printf("8.3 name creation: not applicable (%s). Rows for 8.3 names show Unix behaviour only.\n", probe.detail)
	case probe.enabled:
		fmt.Printf("8.3 name creation: ENABLED on the volume used (%s)\n", probe.detail)
	default:
		fmt.Printf("8.3 name creation: OFF on the volume used (%s). 8.3 rows are marked not tested.\n", probe.detail)
	}
	if onWindows {
		fmt.Printf("Filesystem control (a file written under each name, did package.json change): %v\n", fsControl)
	}
	fmt.Println()
	fmt.Printf("Shapes: %d candidates (excluding controls and informational shapes), %d compared, %d refused by the parser and so skipped.\n", compared+skipped, compared, skipped)
	fmt.Printf("Rows: %d agree, %d DISAGREE, %d client errors, %d not tested.\n", agreed, disagreed, failures, notTested)
	fmt.Println("Refused shapes:")
	for _, line := range skippedNames {
		fmt.Printf("  %s\n", line)
	}
	fmt.Println()

	fmt.Println("Markdown for ADR 24")
	fmt.Println()
	fmt.Println("Accepted shapes, compared. A client error or a DISAGREE fails the run.")
	fmt.Println()
	printTable("Shape", mainRows, false)
	fmt.Println("Windows name shapes, sent to the clients whatever the parser said. A variant installed from an accepted shape fails the run.")
	fmt.Println("variant installed: the client installed the variant manifest, so a refusal was needed for it.")
	fmt.Println("manifest kept: the client installed the real manifest, so this client did not need the refusal.")
	fmt.Println("client error: the install failed, which is not agreement. not tested: 8.3 names are off.")
	fmt.Println()
	printTable("Shape", infoRows, true)
	fmt.Println("Negative controls: shapes the parser refuses, sent to the clients anyway. Not counted above.")
	fmt.Println()
	printTable("Negative control", controlRows, false)
	if len(errorLines) > 0 {
		fmt.Println("Client errors on informational shapes:")
		for _, line := range errorLines {
			fmt.Printf("  %s\n", line)
		}
		fmt.Println()
	}

	if compared == 0 {
		t.Error("no shape was compared")
	}
	if controlDisagreed == 0 {
		t.Error("no negative control showed a client installing the decoy, so the comparison could not have caught a disagreement")
	}
	if onWindows {
		changed := 0
		for _, hit := range fsControl {
			if hit {
				changed++
			}
		}
		if changed == 0 {
			t.Error("no name changed package.json on this Windows filesystem, so the Windows controls cannot show a reinterpretation")
		}
		if windowsControlHits == 0 {
			t.Error("no client installed the variant under a name Windows reads as package.json: either every client defends against these names, or the comparison cannot see a Windows reinterpretation; see the informational table")
		}
	}
}

// tableRow is one line of a markdown table: a shape, the parser's outcome where it is
// shown, and one cell per client.
type tableRow struct {
	shape, parser string
	cells         []string
}

func printTable(first string, rows []tableRow, withParser bool) {
	header := "| " + first + " |"
	rule := "|---|"
	if withParser {
		header += " Parser |"
		rule += "---|"
	}
	header += " npm | pnpm | yarn |"
	rule += "---|---|---|"
	fmt.Println(header)
	fmt.Println(rule)
	for _, r := range rows {
		line := "| " + strings.ReplaceAll(markdownCell(r.shape), "|", `\|`) + " |"
		if withParser {
			line += " " + r.parser + " |"
		}
		for _, c := range r.cells {
			line += " " + c + " |"
		}
		fmt.Println(line)
	}
	fmt.Println()
}

// markdownCell makes a shape name safe to paste: backslashes and dollar signs are
// shown in code spans.
func markdownCell(s string) string {
	if strings.ContainsAny(s, "\\$_*`") {
		return "`" + s + "`"
	}
	return s
}

// killClient ends a client and every process it started.
func killClient(p *os.Process) error {
	if runtime.GOOS != "windows" {
		return p.Kill()
	}
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run(); err != nil { //nolint:gosec,noctx // G204: the argument is a process id; the caller's context has already ended
		return p.Kill()
	}
	return nil
}

// requireClientsInstallAnOrdinaryPackage runs each client once, alone, on a tarball
// nobody disputes. A client that cannot install that says nothing about the shapes,
// and would take its full timeout on every one of them.
func requireClientsInstallAnOrdinaryPackage(t *testing.T, workDir string, paths map[string]string) {
	t.Helper()
	const manifest = `{"name":"ordinary","version":"1.0.0","description":"ordinary"}`
	dir := filepath.Join(workDir, "ordinary")
	tarballPath := filepath.Join(dir, "tarball", "ordinary.tgz")
	if err := os.MkdirAll(filepath.Dir(tarballPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tarballPath, rawTarball(t, rawEntry("package/package.json", manifest, '0')), 0o600); err != nil {
		t.Fatal(err)
	}
	fields, doc, err := parseManifest([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range differentialClients {
		start := time.Now()
		row := runClient(t, c, paths[c.name], dir, tarballPath, fields, doc, "ordinary package", "")
		fmt.Printf("Ordinary package: %s: %s in %s\n", c.name, row.verdict, time.Since(start).Round(time.Millisecond))
		if row.verdict != verdictAgree {
			t.Errorf("%s cannot install an ordinary package: %s", c.name, row.installed)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// runClient installs the tarball with one client in a fresh project and reports
// what landed in node_modules. A package the client placed under the decoy's name
// is a disagreement, not a missing install.
func runClient(t *testing.T, c differentialClient, bin, shapeDir, tarballPath string, sindri fieldsRead, sindriDoc, shapeName, decoyName string) differentialRow {
	t.Helper()
	row := differentialRow{client: c.name, sindri: sindri.String()}

	project := filepath.Join(shapeDir, c.name, "project")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	host, err := json.Marshal(map[string]any{
		"name":    "differential-host",
		"version": "0.0.0",
		"private": true,
		// A file: spec takes forward slashes on every platform, and a Windows path in
		// it would need escaping in more than one place.
		"dependencies": map[string]string{sindri.Name: "file:" + filepath.ToSlash(tarballPath)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "package.json"), host, 0o600); err != nil {
		t.Fatal(err)
	}

	clientError := func(detail string) differentialRow {
		row.verdict = verdictError
		if reason, ok := allowedClientErrors[shapeName+"|"+c.name]; ok {
			row.verdict = "client error (allowed: " + reason + ")"
		}
		// Windows paths in a message use backslashes; one spelling keeps the output
		// comparable between platforms.
		detail = strings.ReplaceAll(detail, `\`, "/")
		detail = strings.ReplaceAll(detail, filepath.ToSlash(filepath.Dir(shapeDir)), "<work>")
		row.installed = strings.Join(strings.Fields(detail), " ")
		return row
	}

	ctx, cancel := context.WithTimeout(t.Context(), installTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, c.args(filepath.Join(shapeDir, c.name))...) //nolint:gosec // G204: a client path chosen by the script that runs this test
	cmd.Dir = project
	// On Windows the client is a .cmd shim, and killing the shim leaves the node
	// process it started holding the output open. The whole tree is ended instead, and
	// WaitDelay bounds the wait if something still holds it.
	cmd.Cancel = func() error { return killClient(cmd.Process) }
	cmd.WaitDelay = 10 * time.Second
	if output, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("no answer within %s: %w", installTimeout, err)
		}
		return clientError(fmt.Sprintf("%v: %s", err, output))
	}

	read := func(name string) (fieldsRead, string, error) {
		raw, err := os.ReadFile(filepath.Join(project, "node_modules", filepath.FromSlash(name), "package.json"))
		if err != nil {
			return fieldsRead{}, "", err
		}
		return parseManifest(raw)
	}
	installed, installedDoc, err := read(sindri.Name)
	if errors.Is(err, os.ErrNotExist) && decoyName != "" {
		if decoy, _, derr := read(decoyName); derr == nil {
			row.verdict, row.installed = verdictDisagree, decoy.String()
			return row
		}
	}
	if err != nil {
		return clientError("installed no package.json: " + err.Error())
	}
	row.installed = installed.String()
	row.verdict = verdictAgree
	// The whole document is compared, not only the fields above: a client that kept,
	// dropped or changed any other field read a different manifest.
	if installed != sindri || installedDoc != sindriDoc {
		row.verdict = verdictDisagree
		if installed == sindri {
			row.installed += " (other fields differ: " + oneLine(installedDoc) + " vs parser " + oneLine(sindriDoc) + ")"
		}
	}
	return row
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}
