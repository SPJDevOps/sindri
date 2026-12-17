// Package huggingface is the Hugging Face Hub adapter mounted at /huggingface.
//
// A client sets HF_ENDPOINT=<publicUrl>/huggingface/<repo> and the library
// appends the Hub's own paths. Those paths are parsed here from the escaped
// form, by hand: a repository id holds a slash, a revision is one escaped
// segment (refs%2Fheads%2Fdev) that a decoded path would split, and a file path
// holds slashes too (ADR 37 decision 1).
package huggingface

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/proto/huggingface/xet"
)

// routeKind names the endpoints under /huggingface/{repository}/.
type routeKind int

const (
	routeFile routeKind = iota
	routeRepoInfo
	routeRevision
	routeTree
	routePathsInfo
	routeRefs
	routeCommits
	routeWhoami
	// The routes below take uploads. Each authorizes through auth.Authorize
	// except the three that carry a signed URL instead of a credential.
	routeCreate
	routePreupload
	routeCommit
	routeLFSBatch
	routeLFSVerify
	routeRefWrite
	// The Xet token answers that Xet upload is not available yet (ADR 37 decision
	// 4, SIN-136).
	routeXetToken
	// validate-yaml checks the metadata block of a README.md. huggingface_hub calls
	// it before every upload of a model card, which is every real model.
	routeValidateYAML
	// The signed upload byte routes: the single PUT, a part PUT and the
	// completion. They are the only routes that answer without a bearer
	// credential, guarded by an HMAC in the query (ADR 37 decision 7).
	routeLFSPut
	routeLFSPart
	routeLFSComplete
	// The Xet CAS routes under cas: a xorb upload, and the chunk and grant
	// routes, which always answer 404 after a valid token (ADR 37). With the
	// shard route below they carry a
	// Sindri-signed Xet token in the bearer header and no OIDC credential.
	routeCASXorb
	routeCASChunk
	routeCASGrant
	// The shard upload, cas/v1/shards or cas/v2/shards (route.version): Xet-token
	// guarded like the xorb route.
	routeCASShard
	routeKindCount
)

// signed reports whether a route is guarded by a signed URL and not by a bearer
// credential. A new kind is bearer-authenticated unless it is named here, and a
// test walks every kind to keep it so.
func (k routeKind) signed() bool {
	return k == routeLFSPut || k == routeLFSPart || k == routeLFSComplete
}

// xetToken reports whether a route is guarded by a Sindri-signed Xet token and
// not by the bearer verifier: the CAS routes (ADR 37 decision 7).
func (k routeKind) xetToken() bool {
	return k == routeCASXorb || k == routeCASChunk || k == routeCASGrant || k == routeCASShard
}

// route is one parsed request path. Only the fields its kind uses are set.
type route struct {
	kind routeKind
	repo string
	// hfKind and id name the Hub repository, which is a model or a dataset.
	hfKind model.HFKind
	id     string
	// rev is the revision of the routes that carry one, unescaped once.
	rev string
	// path is the file path of a file route, or the directory of a tree route.
	path string
	// oid and part belong to the signed upload routes: the object's sha256 in hex,
	// and the part number of a part route.
	oid  string
	part int
	// word is "branch" or "tag" on a ref route, and "xet-write-token" or
	// "xet-read-token" on the Xet token route.
	word string
	// hash is the Xet hash a CAS route names, in its 64 lowercase hex form.
	hash string
	// version is the CAS API version of a shard route: 1 answers JSON, 2 streams.
	version int
}

// apiKeyword is a word that follows a repository id in an /api path, and how
// many segments follow it.
type apiKeyword struct {
	kind     routeKind
	min, max int // max below zero means no bound
}

var apiKeywords = map[string]apiKeyword{
	"revision":        {routeRevision, 1, 1},
	"tree":            {routeTree, 1, -1},
	"paths-info":      {routePathsInfo, 1, 1},
	"refs":            {routeRefs, 0, 0},
	"commits":         {routeCommits, 1, 1},
	"preupload":       {routePreupload, 1, 1},
	"commit":          {routeCommit, 1, 1},
	"branch":          {routeRefWrite, 1, 1},
	"tag":             {routeRefWrite, 1, 1},
	"xet-write-token": {routeXetToken, 1, 1},
	"xet-read-token":  {routeXetToken, 1, 1},
}

// parseRoute reads a path with /huggingface/ already removed: the repository
// name, then the Hub's path. The result has the right shape but its names are
// not validated against the registry: that is for the handler.
func parseRoute(escapedPath string) (route, bool) {
	segments := strings.Split(escapedPath, "/")
	if len(segments) < 2 || slices.Contains(segments, "") {
		return route{}, false
	}
	repo, rest := segments[0], segments[1:]
	if strings.Contains(repo, "%") {
		return route{}, false
	}
	rt, ok := parseHubPath(rest)
	rt.repo = repo
	return rt, ok
}

func parseHubPath(segs []string) (route, bool) {
	switch segs[0] {
	case "api":
		return parseAPI(segs[1:])
	case "lfs":
		return parseLFS(segs[1:])
	case "cas":
		return parseCAS(segs[1:])
	case "datasets":
		return parseRepoPath(model.HFDatasets, segs[1:])
	}
	return parseRepoPath(model.HFModels, segs)
}

func parseAPI(segs []string) (route, bool) {
	if len(segs) == 0 {
		return route{}, false
	}
	switch {
	case slices.Equal(segs, []string{"whoami-v2"}):
		return route{kind: routeWhoami}, true
	case slices.Equal(segs, []string{"repos", "create"}):
		return route{kind: routeCreate}, true
	case slices.Equal(segs, []string{"validate-yaml"}):
		return route{kind: routeValidateYAML}, true
	case segs[0] == "models" || segs[0] == "datasets":
		return parseAPIRepo(model.HFKind(segs[0]), segs[1:])
	}
	return route{}, false
}

// parseAPIRepo reads what follows /api/{models|datasets}/. The id is one or two
// segments and ends at the first word of apiKeywords whose argument count fits
// the rest; with no such word, the whole remainder is an id and the route is the
// repository's own document.
func parseAPIRepo(kind model.HFKind, segs []string) (route, bool) {
	for idLen := 1; idLen <= 2 && idLen < len(segs); idLen++ {
		kw, ok := apiKeywords[segs[idLen]]
		if !ok {
			continue
		}
		// "commits" is not a reserved id segment, so that an id such as
		// acme/commits stays readable. Only a hosted repository has a history, and
		// its ids have two segments, so the word is a keyword only after two.
		if kw.kind == routeCommits && idLen != 2 {
			continue
		}
		args := segs[idLen+1:]
		if len(args) < kw.min || (kw.max >= 0 && len(args) > kw.max) {
			continue
		}
		id, ok := joinID(segs[:idLen])
		if !ok {
			return route{}, false
		}
		rt := route{kind: kw.kind, hfKind: kind, id: id}
		if kw.kind == routeRefWrite || kw.kind == routeXetToken {
			rt.word = segs[idLen]
		}
		if len(args) > 0 {
			rev, ok := parseRev(args[0])
			if !ok {
				return route{}, false
			}
			rt.rev = rev
		}
		if kw.kind == routeTree && len(args) > 1 {
			p, ok := joinPath(args[1:])
			if !ok {
				return route{}, false
			}
			rt.path = p
		}
		return rt, true
	}
	if len(segs) == 0 || len(segs) > 2 {
		return route{}, false
	}
	id, ok := joinID(segs)
	if !ok {
		return route{}, false
	}
	return route{kind: routeRepoInfo, hfKind: kind, id: id}, true
}

// parseRepoPath reads a path that starts with a repository id and not /api:
// {id}/resolve/{rev}/{path...}, or {id}.git/info/lfs/objects/batch.
func parseRepoPath(kind model.HFKind, segs []string) (route, bool) {
	for idLen := 1; idLen <= 2 && idLen < len(segs); idLen++ {
		next := segs[idLen]
		switch {
		case next == "resolve" && len(segs) >= idLen+3:
			id, ok := joinID(segs[:idLen])
			if !ok {
				return route{}, false
			}
			rev, ok := parseRev(segs[idLen+1])
			if !ok {
				return route{}, false
			}
			p, ok := joinPath(segs[idLen+2:])
			if !ok {
				return route{}, false
			}
			return route{kind: routeFile, hfKind: kind, id: id, rev: rev, path: p}, true
		}
	}
	// The LFS routes: the last id segment is spelled {name}.git.
	for idLen := 1; idLen <= 2 && idLen < len(segs); idLen++ {
		name, isGit := strings.CutSuffix(segs[idLen-1], ".git")
		if !isGit {
			continue
		}
		var lfs routeKind
		switch {
		case slices.Equal(segs[idLen:], []string{"info", "lfs", "objects", "batch"}):
			lfs = routeLFSBatch
		case slices.Equal(segs[idLen:], []string{"info", "lfs", "verify"}):
			lfs = routeLFSVerify
		default:
			continue
		}
		ids := slices.Clone(segs[:idLen])
		ids[idLen-1] = name
		id, ok := joinID(ids)
		if !ok {
			return route{}, false
		}
		return route{kind: lfs, hfKind: kind, id: id}, true
	}
	return route{}, false
}

// parseLFS reads the signed upload paths under /lfs: objects/{oid} for the single
// PUT, objects/{oid}/parts/{n} for a part and objects/{oid}/complete for the
// completion. The oid is 64 lowercase hex characters and a part number is 1 to
// 10000 in plain digits.
func parseLFS(segs []string) (route, bool) {
	if len(segs) < 2 || segs[0] != "objects" || !validOIDHex(segs[1]) {
		return route{}, false
	}
	rt := route{oid: segs[1]}
	switch {
	case len(segs) == 2:
		rt.kind = routeLFSPut
	case len(segs) == 3 && segs[2] == "complete":
		rt.kind = routeLFSComplete
	case len(segs) == 4 && segs[2] == "parts":
		n, err := strconv.Atoi(segs[3])
		if err != nil || n < 1 || n > maxParts || strconv.Itoa(n) != segs[3] {
			return route{}, false
		}
		rt.kind, rt.part = routeLFSPart, n
	default:
		return route{}, false
	}
	return rt, true
}

// parseCAS reads the paths under /cas: v1/xorbs/default/{hash},
// v1/chunks/{default|default-merkledb}/{hash}, v1/xorb-grants/default/{hash}
// and v1/xorb-commits/default/{hash}/grant/{id}, and the shard routes
// v1/shards and v2/shards. Every hash must parse.
func parseCAS(segs []string) (route, bool) {
	if len(segs) == 2 && segs[1] == "shards" {
		switch segs[0] {
		case "v1":
			return route{kind: routeCASShard, version: 1}, true
		case "v2":
			return route{kind: routeCASShard, version: 2}, true
		}
		return route{}, false
	}
	if len(segs) < 4 || segs[0] != "v1" {
		return route{}, false
	}
	if _, err := xet.ParseHash(segs[3]); err != nil {
		return route{}, false
	}
	rt := route{hash: segs[3]}
	switch {
	case len(segs) == 4 && segs[1] == "xorbs" && segs[2] == "default":
		rt.kind = routeCASXorb
	case len(segs) == 4 && segs[1] == "chunks" && (segs[2] == "default" || segs[2] == "default-merkledb"):
		rt.kind = routeCASChunk
	case len(segs) == 4 && segs[1] == "xorb-grants" && segs[2] == "default":
		rt.kind = routeCASGrant
	case len(segs) == 6 && segs[1] == "xorb-commits" && segs[2] == "default" && segs[4] == "grant":
		rt.kind = routeCASGrant
	default:
		return route{}, false
	}
	return rt, true
}

func validOIDHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// parseRev unescapes a revision segment once. A ref outside refs/heads/ and
// refs/tags/ is not served: pull-request refs (refs/pr/N) answer 404 (ADR 37).
func parseRev(seg string) (string, bool) {
	rev, err := url.PathUnescape(seg)
	if err != nil || rev == "" {
		return "", false
	}
	if strings.HasPrefix(rev, "refs/") && !strings.HasPrefix(rev, "refs/heads/") && !strings.HasPrefix(rev, "refs/tags/") {
		return "", false
	}
	return rev, true
}

// joinID joins the segments of a repository id. An escape anywhere in it refuses
// the path: ids are ASCII without one, and r%2Fs must not be the id r/s.
func joinID(segs []string) (string, bool) {
	id := strings.Join(segs, "/")
	if id == "" || strings.Contains(id, "%") {
		return "", false
	}
	return id, true
}

// joinPath joins the escaped segments of a file path, each unescaped on its own.
// A segment that unescapes to something with a slash, a backslash or a NUL is
// not one path segment, and refuses the path.
func joinPath(segs []string) (string, bool) {
	out := make([]string, len(segs))
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || strings.ContainsAny(d, "/\\\x00") {
			return "", false
		}
		out[i] = d
	}
	return strings.Join(out, "/"), true
}
