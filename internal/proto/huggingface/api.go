package huggingface

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/model"
)

const (
	defaultRevision = "main"
	// maxPathsInfoBody and maxPathsInfoPaths bound a paths-info request (ADR 37
	// decision 9): ten thousand paths of at most 1 KiB each, with room for JSON.
	maxPathsInfoBody  = 16 << 20
	maxPathsInfoPaths = 10_000
)

// prepare is the start of every route that names a repository id: the caller may
// read the repository, and the id is one the Hub could have.
func (h *handler) prepare(w http.ResponseWriter, r *http.Request, rt route) bool {
	if _, ok := h.authorize(w, r, rt, auth.RoleRead, false); !ok {
		return false
	}
	if !validID(rt) {
		writeAPIError(w, repoNotFound())
		return false
	}
	return true
}

type sibling struct {
	Filename string `json:"rfilename"`
}

// repoDoc is the repository document, rendered from rows or from an upstream
// document's allowlisted fields. It never carries xetHash or any other field a
// client could act on that Sindri does not serve (ADR 37 decision 4).
type repoDoc struct {
	ID       string    `json:"id"`
	ModelID  string    `json:"modelId,omitempty"`
	SHA      string    `json:"sha"`
	Private  bool      `json:"private"`
	Gated    bool      `json:"gated"`
	Disabled bool      `json:"disabled"`
	Tags     []string  `json:"tags"`
	Siblings []sibling `json:"siblings"`
}

func (h *handler) handleRevision(w http.ResponseWriter, r *http.Request, rt route) {
	if !h.prepare(w, r, rt) {
		return
	}
	rev := rt.rev
	if rt.kind == routeRepoInfo {
		rev = defaultRevision
	}
	res, err := h.res.HFRevision(r.Context(), rt.repo, rt.hfKind, rt.id, rev)
	if err != nil {
		writeAPIError(w, classify(err, rev))
		return
	}
	doc := repoDoc{ID: rt.id, SHA: res.Doc.SHA, Tags: []string{}, Siblings: make([]sibling, 0, len(res.Doc.Siblings))}
	if rt.hfKind == model.HFModels {
		doc.ModelID = rt.id
	}
	for _, name := range res.Doc.Siblings {
		doc.Siblings = append(doc.Siblings, sibling{Filename: name})
	}
	w.Header().Set("X-Repo-Commit", res.Doc.SHA)
	writeJSON(w, http.StatusOK, doc)
}

type lfsDoc struct {
	OID         string `json:"oid"`
	Size        int64  `json:"size"`
	PointerSize int64  `json:"pointerSize"`
}

type entryDoc struct {
	Type string  `json:"type"`
	OID  string  `json:"oid"`
	Size int64   `json:"size"`
	Path string  `json:"path"`
	LFS  *lfsDoc `json:"lfs,omitempty"`
}

func entryDocs(entries []model.HFEntry) []entryDoc {
	out := make([]entryDoc, len(entries))
	for i, e := range entries {
		out[i] = entryDoc{Type: e.Type, OID: e.OID, Size: e.Size, Path: e.Path}
		if e.LFS != nil {
			out[i].LFS = &lfsDoc{OID: e.LFS.OID.Hex(), Size: e.LFS.Size, PointerSize: e.LFS.PointerSize}
		}
	}
	return out
}

func (h *handler) handleTree(w http.ResponseWriter, r *http.Request, rt route) {
	if !h.prepare(w, r, rt) {
		return
	}
	res, err := h.res.HFRevision(r.Context(), rt.repo, rt.hfKind, rt.id, rt.rev)
	if err != nil {
		writeAPIError(w, classify(err, rt.rev))
		return
	}
	files, err := h.res.HFFiles(r.Context(), res, rt.hfKind, rt.id)
	if err != nil {
		writeAPIError(w, classify(err, rt.rev))
		return
	}
	recursive := r.URL.Query().Get("recursive") == "true"
	entries := model.ListHFTree(files, rt.path, recursive)
	if len(entries) == 0 && rt.path != "" {
		w.Header().Set("X-Repo-Commit", res.Doc.SHA)
		writeAPIError(w, hubError{http.StatusNotFound, codeEntryNotFound, "Entry not found"})
		return
	}
	w.Header().Set("X-Repo-Commit", res.Doc.SHA)
	writeJSON(w, http.StatusOK, entryDocs(entries))
}

func (h *handler) handlePathsInfo(w http.ResponseWriter, r *http.Request, rt route) {
	if !h.prepare(w, r, rt) {
		return
	}
	var body struct {
		Paths []string `json:"paths"`
	}
	var tooLarge *http.MaxBytesError
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPathsInfoBody)).Decode(&body)
	switch {
	case errors.As(err, &tooLarge):
		writeAPIError(w, hubError{http.StatusRequestEntityTooLarge, "", "request body is too large"})
		return
	case err != nil && !errors.Is(err, io.EOF):
		writeAPIError(w, hubError{http.StatusBadRequest, "", "the body must be a JSON object with a list of paths"})
		return
	case len(body.Paths) > maxPathsInfoPaths:
		writeAPIError(w, hubError{http.StatusBadRequest, "", "too many paths in one request"})
		return
	}
	res, err := h.res.HFRevision(r.Context(), rt.repo, rt.hfKind, rt.id, rt.rev)
	if err != nil {
		writeAPIError(w, classify(err, rt.rev))
		return
	}
	files, err := h.res.HFFiles(r.Context(), res, rt.hfKind, rt.id)
	if err != nil {
		writeAPIError(w, classify(err, rt.rev))
		return
	}
	// One listing of the whole tree holds every file and every directory.
	byPath := map[string]model.HFEntry{}
	for _, e := range model.ListHFTree(files, "", true) {
		byPath[e.Path] = e
	}
	out := make([]model.HFEntry, 0, len(body.Paths))
	seen := map[string]bool{}
	for _, p := range body.Paths {
		p = strings.Trim(p, "/")
		if seen[p] {
			continue
		}
		seen[p] = true
		if e, ok := byPath[p]; ok {
			out = append(out, e)
		}
	}
	w.Header().Set("X-Repo-Commit", res.Doc.SHA)
	writeJSON(w, http.StatusOK, entryDocs(out))
}

type refDoc struct {
	Name         string `json:"name"`
	Ref          string `json:"ref"`
	TargetCommit string `json:"targetCommit"`
}

func (h *handler) handleRefs(w http.ResponseWriter, r *http.Request, rt route) {
	if !h.prepare(w, r, rt) {
		return
	}
	refs, err := h.res.HFRefs(r.Context(), rt.repo, rt.hfKind, rt.id)
	if err != nil {
		writeAPIError(w, classify(err, defaultRevision))
		return
	}
	doc := struct {
		Branches     []refDoc `json:"branches"`
		Converts     []refDoc `json:"converts"`
		Tags         []refDoc `json:"tags"`
		PullRequests []refDoc `json:"pullRequests"`
	}{[]refDoc{}, []refDoc{}, []refDoc{}, []refDoc{}}
	for _, ref := range refs {
		switch ref.Kind {
		case "branch":
			doc.Branches = append(doc.Branches, refDoc{ref.Name, "refs/heads/" + ref.Name, ref.Commit})
		case "tag":
			doc.Tags = append(doc.Tags, refDoc{ref.Name, "refs/tags/" + ref.Name, ref.Commit})
		}
	}
	writeJSON(w, http.StatusOK, doc)
}

// handleWhoami answers GET /api/whoami-v2, which `hf auth login` and whoami call
// to check a token. It authorizes against the repository the endpoint names,
// like npm's whoami, so a caller who may not read it is told it is not there.
func (h *handler) handleWhoami(w http.ResponseWriter, r *http.Request, rt route) {
	if _, ok := h.authorize(w, r, rt, auth.RoleRead, false); !ok {
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	writeJSON(w, http.StatusOK, struct {
		Type     string   `json:"type"`
		Name     string   `json:"name"`
		Fullname string   `json:"fullname"`
		Orgs     []string `json:"orgs"`
	}{"user", p.Subject, p.Subject, []string{}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status line is out; an encode failure is a closed connection.
	_ = json.NewEncoder(w).Encode(v)
}
