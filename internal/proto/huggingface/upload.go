package huggingface

// Hosted upload over LFS (ADR 37 decisions 7 and 9). One huggingface_hub
// create_commit is: create the repository id, preupload (does each file go inline
// or through LFS), the LFS batch call for each large file, the byte PUTs to the
// signed URLs it returned, verify, and the commit. Every route but the byte PUTs
// authorizes through auth.Authorize; the byte PUTs carry a signed URL and only
// stage.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// The bounds of ADR 37 decision 9, enforced at commit time and not trusted from
// preupload.
const (
	// lfsThreshold is the size from which a file goes through LFS. Preupload
	// answers lfs from here up and regular below, and a commit refuses an inline
	// file from here up whatever preupload said.
	lfsThreshold = 10 << 20
	// maxCommitBody and maxOperations bound one commit.
	maxCommitBody = 128 << 20
	maxOperations = 100_000
	maxSummaryLen = 4096
	maxJSONBody   = 1 << 20
	maxPreuploads = 10_000
	maxBatchSize  = 1000
	// maxObjectBytes is the largest object a batch call accepts. The Hub itself
	// stops at 50 GB a file; a tebibyte is generous, and with the part size growing
	// to fit it is about a hundred mebibytes a part.
	maxObjectBytes = 1 << 40
	// maxBatchParts bounds the part URLs one batch answer mints. Each is minted and
	// held in memory before the answer is written, so without it a thousand huge
	// objects would ask for ten million of them.
	maxBatchParts = 10_000
	// completionTimeout bounds a completion, which runs after the client may have
	// given up on it.
	completionTimeout = 6 * time.Hour
	// defaultChunkSize is the part size a multipart upload is cut into, for an
	// object big enough to need several. It grows for an object that would
	// otherwise need more than maxParts of them.
	defaultChunkSize = 64 << 20
	lfsContentType   = "application/vnd.git-lfs+json"
)

// hosted authorizes a write to the repository the endpoint names, which must be
// a hosted one: a proxy and a virtual repository take no upload (ADR 37
// decision 1). A caller who may not read it is told it does not exist. It also
// checks the repository id when the route has one.
func (h *handler) hosted(w http.ResponseWriter, r *http.Request, rt route, withID bool) (model.Repository, bool) {
	repo, ok := h.authorize(w, r, rt, auth.RoleWrite, false)
	if !ok {
		return model.Repository{}, false
	}
	if repo.Type != model.RepoTypeHosted {
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "only a hosted repository takes uploads"})
		return model.Repository{}, false
	}
	if withID && !validID(rt) {
		writeAPIError(w, repoNotFound())
		return model.Repository{}, false
	}
	return repo, true
}

// hostedExisting is hosted for a route naming a repository id that must have
// been created: the Hub refuses to commit to a repository that does not exist.
func (h *handler) hostedExisting(w http.ResponseWriter, r *http.Request, rt route) (model.Repository, bool) {
	repo, ok := h.hosted(w, r, rt, true)
	if !ok {
		return model.Repository{}, false
	}
	exists, err := h.reg.HFRepoExists(r.Context(), rt.repo, rt.hfKind, rt.id)
	if err != nil {
		h.fail(w, r, err, rt.rev)
		return model.Repository{}, false
	}
	if !exists {
		writeAPIError(w, repoNotFound())
		return model.Repository{}, false
	}
	return repo, true
}

// fail answers an error from the registry in the Hub's shape, and logs the ones
// it does not recognise with the request's own id and no body.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error, rev string) {
	e := uploadError(err, rev)
	if e.status >= http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "hugging face upload", slog.String("request_id", h.requestID(r.Context())),
			slog.String("path", r.URL.Path), slog.String("error", err.Error()))
	}
	writeAPIError(w, e)
}

// uploadError maps what the registry and the CAS refuse to the Hub's answers.
func uploadError(err error, rev string) hubError {
	switch {
	case errors.Is(err, registry.ErrHFParentMismatch):
		return hubError{http.StatusPreconditionFailed, "", "the parent commit is not the head of the branch"}
	case errors.Is(err, registry.ErrHFRevisionNotFound):
		return hubError{http.StatusNotFound, codeRevisionNotFound, "Invalid rev id: " + echo(rev)}
	case errors.Is(err, registry.ErrHFRefKind), errors.Is(err, registry.ErrHFCommitCollision), errors.Is(err, registry.ErrAlreadyExists):
		return hubError{http.StatusConflict, "", "the name is already in use"}
	case errors.Is(err, registry.ErrBlobUnknown), errors.Is(err, registry.ErrHFNotStaged):
		return hubError{http.StatusBadRequest, "", "an uploaded file is no longer held: upload it again"}
	case errors.Is(err, registry.ErrHFPartsMismatch):
		return hubError{http.StatusBadRequest, "", "the parts do not match the parts that were uploaded"}
	case errors.Is(err, cas.ErrDigestMismatch), errors.Is(err, cas.ErrSizeMismatch):
		return hubError{http.StatusBadRequest, "", "the bytes are not the object's sha256 and size"}
	case errors.Is(err, registry.ErrReadOnly):
		return hubError{http.StatusMethodNotAllowed, "", "only a hosted repository takes uploads"}
	case errors.Is(err, registry.ErrInvalidInput):
		return hubError{http.StatusBadRequest, "", shorten(err.Error(), 300)}
	}
	return classify(err, rev)
}

func shorten(s string, n int) string {
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

// decodeBody reads a JSON body up to limit bytes into v, and answers the error
// itself when it cannot. Nothing the body held is echoed.
func decodeBody(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
	var tooLarge *http.MaxBytesError
	switch {
	case err == nil:
		return true
	case errors.As(err, &tooLarge):
		writeAPIError(w, hubError{http.StatusRequestEntityTooLarge, "", "request body is too large"})
	default:
		writeAPIError(w, hubError{http.StatusBadRequest, "", "the body is not the JSON this route takes"})
	}
	return false
}

// endpoint is the URL a client set as HF_ENDPOINT for this repository. Nothing is
// derived from the request's Host (ADR 37 decision 12).
func (h *handler) endpoint(repo string) (string, bool) {
	if h.publicURL == "" {
		return "", false
	}
	return h.publicURL + "/huggingface/" + url.PathEscape(repo), true
}

// kindPrefix is how the Hub spells a repository type in the URLs a client builds
// itself, where a model has none.
func kindPrefix(k model.HFKind) string {
	if k == model.HFDatasets {
		return "datasets/"
	}
	return ""
}

// webPrefix spells the type in a URL Sindri answers with. A model's carries
// "models/" too, which every client parses: huggingface_hub 0.36.0 cannot read a
// repository URL on an endpoint with a path, such as /huggingface/<repo>, unless a
// type word follows the endpoint, and 2.x accepts it.
func webPrefix(k model.HFKind) string { return string(k) + "/" }

func (h *handler) noPublicURL(w http.ResponseWriter, r *http.Request) {
	h.log.ErrorContext(r.Context(), "hugging face upload needs publicUrl, which is not set", slog.String("request_id", h.requestID(r.Context())))
	writeAPIError(w, hubError{http.StatusInternalServerError, "", "the server is not configured to take uploads: publicUrl is not set"})
}

// ---- repos/create ----

func (h *handler) handleCreate(w http.ResponseWriter, r *http.Request, rt route) {
	if _, ok := h.hosted(w, r, rt, false); !ok {
		return
	}
	endpoint, ok := h.endpoint(rt.repo)
	if !ok {
		h.noPublicURL(w, r)
		return
	}
	var body struct {
		Name         string `json:"name"`
		Organization string `json:"organization"`
		Type         string `json:"type"`
	}
	if !decodeBody(w, r, maxJSONBody, &body) {
		return
	}
	kind := model.HFModels
	switch body.Type {
	case "", "model":
	case "dataset":
		kind = model.HFDatasets
	default:
		writeAPIError(w, hubError{http.StatusBadRequest, "", "only models and datasets can be created"})
		return
	}
	name, org := body.Name, body.Organization
	if org == "" {
		var ok bool
		if org, name, ok = strings.Cut(body.Name, "/"); !ok {
			writeAPIError(w, hubError{http.StatusBadRequest, "", "a repository id needs a namespace: use organization/name"})
			return
		}
	}
	id := org + "/" + name
	if err := model.ValidHFRepoID(id, true); err != nil {
		writeAPIError(w, hubError{http.StatusBadRequest, "", shorten(err.Error(), 300)})
		return
	}
	// Idempotent: creating an id that exists answers like creating it.
	if _, err := h.reg.CreateHFRepoID(r.Context(), rt.repo, kind, id); err != nil {
		h.fail(w, r, err, "")
		return
	}
	repoURL := endpoint + "/" + webPrefix(kind) + id
	writeJSON(w, http.StatusOK, map[string]string{"url": repoURL, "name": id, "id": id})
}

// ---- preupload ----

func (h *handler) handlePreupload(w http.ResponseWriter, r *http.Request, rt route) {
	if _, ok := h.hostedExisting(w, r, rt); !ok {
		return
	}
	if r.URL.Query().Get("create_pr") != "" {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "pull requests are not supported"})
		return
	}
	var body struct {
		Files []struct {
			Path string `json:"path"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if !decodeBody(w, r, maxPathsInfoBody, &body) {
		return
	}
	if len(body.Files) > maxPreuploads {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "too many files in one request"})
		return
	}
	existing, err := h.branchFiles(r, rt)
	if err != nil {
		h.fail(w, r, err, rt.rev)
		return
	}
	type fileAnswer struct {
		Path         string `json:"path"`
		UploadMode   string `json:"uploadMode"`
		ShouldIgnore bool   `json:"shouldIgnore"`
		OID          string `json:"oid,omitempty"`
	}
	out := make([]fileAnswer, 0, len(body.Files))
	for _, f := range body.Files {
		if err := model.ValidHFFilePath(f.Path); err != nil || f.Size < 0 {
			writeAPIError(w, hubError{http.StatusBadRequest, "", "a path is not valid: " + echo(f.Path)})
			return
		}
		// The mode follows the size alone: .gitattributes and the sample are
		// ignored, and a commit enforces it again (ADR 37 decision 9).
		a := fileAnswer{Path: f.Path, UploadMode: "regular"}
		if f.Size >= lfsThreshold {
			a.UploadMode = "lfs"
		}
		// An oid only for the same path in the branch's current commit, so the
		// client skips a file that did not change. It says nothing about any other
		// repository (I2). The client compares it with the sha256 of an LFS file
		// and the git blob id of a regular one.
		if cur, ok := existing[f.Path]; ok {
			a.OID = cur.OID
			if cur.LFS {
				a.OID = cur.Digest.Hex()
			}
		}
		out = append(out, a)
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// branchFiles lists the files of the branch's current commit, by path. A
// repository with no commit yet has none, and so does a branch that does not
// exist while the repository has none at all.
func (h *handler) branchFiles(r *http.Request, rt route) (map[string]registry.HFFile, error) {
	ctx := r.Context()
	rev, err := h.reg.ResolveHFRevision(ctx, rt.repo, rt.hfKind, rt.id, rt.rev)
	if errors.Is(err, registry.ErrHFRevisionNotFound) {
		refs, rerr := h.reg.HFRefs(ctx, rt.repo, rt.hfKind, rt.id)
		if rerr != nil {
			return nil, rerr
		}
		if len(refs) == 0 {
			return map[string]registry.HFFile{}, nil
		}
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	files, err := h.reg.HFCommitFiles(ctx, rt.repo, rt.hfKind, rt.id, rev.Commit)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]registry.HFFile, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	return byPath, nil
}

// ---- who can read what (I2) ----

// readable is the repositories the caller may read, by name. It is read per
// request and never cached: group membership comes from the caller's token
// each time (CLAUDE.md, rule 7).
func (h *handler) readable(r *http.Request) ([]string, error) {
	all, err := h.reg.AllRepositories(r.Context())
	if err != nil {
		return nil, err
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	names := make([]string, 0, len(all))
	for _, repo := range all {
		if auth.Authorize(p, repo, auth.RoleRead) == nil {
			names = append(names, repo.Name)
		}
	}
	return names, nil
}

// placedReadable reports whether the blob is placed in a repository among
// readable. It is the only thing that lets Sindri say a blob is already present,
// or accept an lfsFile it did not see uploaded, because anything else would let
// a caller read another tenant's bytes through their own repository by naming
// the sha256 (ADR 37 decision 9).
func (h *handler) placedReadable(r *http.Request, readable []string, d model.Digest) (bool, error) {
	placed, _, err := h.reg.PlacedIn(r.Context(), d, readable, 1)
	return len(placed) > 0, err
}

// ---- LFS batch ----

type lfsAction struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header,omitempty"`
}

type lfsObject struct {
	OID           string               `json:"oid"`
	Size          int64                `json:"size"`
	Authenticated bool                 `json:"authenticated,omitempty"`
	Actions       map[string]lfsAction `json:"actions,omitempty"`
	Error         *lfsError            `json:"error,omitempty"`
}

type lfsError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeLFS(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", lfsContentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// chunkSizeFor is the part size of a multipart upload of size bytes.
func (h *handler) chunkSizeFor(size int64) int64 {
	chunk := h.chunk
	if need := (size + maxParts - 1) / maxParts; need > chunk {
		const mib = 1 << 20
		chunk = (need + mib - 1) / mib * mib
	}
	return chunk
}

func partCount(size, chunk int64) int {
	return int((size + chunk - 1) / chunk)
}

func (h *handler) handleLFSBatch(w http.ResponseWriter, r *http.Request, rt route) {
	if _, ok := h.hostedExisting(w, r, rt); !ok {
		return
	}
	endpoint, ok := h.endpoint(rt.repo)
	if !ok {
		h.noPublicURL(w, r)
		return
	}
	var body struct {
		Operation string   `json:"operation"`
		Transfers []string `json:"transfers"`
		Objects   []struct {
			OID  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"objects"`
	}
	if !decodeBody(w, r, maxJSONBody, &body) {
		return
	}
	if body.Operation != "upload" {
		writeLFS(w, http.StatusBadRequest, map[string]string{"message": "only upload is supported"})
		return
	}
	if len(body.Objects) > maxBatchSize {
		writeLFS(w, http.StatusBadRequest, map[string]string{"message": "too many objects in one request"})
		return
	}
	multipart := slices.Contains(body.Transfers, "multipart")
	// Refuse before anything is minted: the part URLs of the whole answer are
	// counted from the declared sizes, an upper bound that costs nothing.
	var parts int
	for _, o := range body.Objects {
		if multipart && o.Size > h.chunk && o.Size <= maxObjectBytes {
			parts += partCount(o.Size, h.chunkSizeFor(o.Size))
		}
	}
	if parts > maxBatchParts {
		writeLFS(w, http.StatusRequestEntityTooLarge, map[string]string{"message": "the objects need too many parts for one request: send fewer of them at a time"})
		return
	}
	readable, err := h.readable(r)
	if err != nil {
		h.fail(w, r, err, "")
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())

	transfer := "basic"
	objects := make([]lfsObject, 0, len(body.Objects))
	for _, o := range body.Objects {
		obj := lfsObject{OID: o.OID, Size: o.Size}
		d, err := model.ParseDigest("sha256:" + o.OID)
		if err != nil || !validOIDHex(o.OID) || o.Size < 0 || o.Size > maxObjectBytes {
			obj.Error = &lfsError{Code: http.StatusUnprocessableEntity, Message: "not a sha256 and size this server takes"}
			objects = append(objects, obj)
			continue
		}
		// Already present, with no actions, only when the blob is placed in a
		// repository this caller can read. Otherwise the caller uploads, even if
		// another tenant holds the same bytes (I2).
		if present, err := h.placedReadable(r, readable, d); err != nil {
			h.fail(w, r, err, "")
			return
		} else if present {
			obj.Authenticated = true
			objects = append(objects, obj)
			continue
		}
		actions, multi, err := h.uploadActions(r, endpoint, rt, p.Subject, o.OID, o.Size, multipart)
		if err != nil {
			h.fail(w, r, err, "")
			return
		}
		if multi {
			transfer = "multipart"
		}
		obj.Authenticated = true
		obj.Actions = actions
		objects = append(objects, obj)
	}
	writeLFS(w, http.StatusOK, map[string]any{"transfer": transfer, "objects": objects, "hash_algo": "sha256"})
}

// uploadActions mints the upload and verify actions for one object: one signed
// PUT for a small object or a client that does not offer multipart, and for a
// large one a signed URL per part plus a signed completion URL.
func (h *handler) uploadActions(r *http.Request, endpoint string, rt route, actor, oid string, size int64, multipart bool) (map[string]lfsAction, bool, error) {
	ctx := r.Context()
	base := signedFields{repo: rt.repo, oid: oid, actor: actor, size: size}
	mint := func(method, action string, part int, path string) (string, error) {
		f := base
		f.method, f.action, f.part = method, action, part
		q, err := h.keys.mint(ctx, f)
		if err != nil {
			return "", err
		}
		return uploadURL(endpoint, path, q), nil
	}
	verify := lfsAction{Href: endpoint + "/" + kindPrefix(rt.hfKind) + rt.id + ".git/info/lfs/verify"}
	objectPath := "/lfs/objects/" + oid

	if !multipart || size <= h.chunk {
		href, err := mint(http.MethodPut, actionSingle, 0, objectPath)
		if err != nil {
			return nil, false, err
		}
		return map[string]lfsAction{"upload": {Href: href}, "verify": verify}, false, nil
	}
	chunk := h.chunkSizeFor(size)
	header := map[string]string{"chunk_size": strconv.FormatInt(chunk, 10)}
	for n := 1; n <= partCount(size, chunk); n++ {
		href, err := mint(http.MethodPut, actionPart, n, objectPath+"/parts/"+strconv.Itoa(n))
		if err != nil {
			return nil, false, err
		}
		header[fmt.Sprintf("%05d", n)] = href
	}
	href, err := mint(http.MethodPost, actionComplete, 0, objectPath+"/complete")
	if err != nil {
		return nil, false, err
	}
	return map[string]lfsAction{"upload": {Href: href, Header: header}, "verify": verify}, true, nil
}

// handleLFSVerify is the call the client makes after the bytes: with the
// bearer token, like the commit. The object must be one this caller staged for
// this repository, or one placed where they can read it.
func (h *handler) handleLFSVerify(w http.ResponseWriter, r *http.Request, rt route) {
	repo, ok := h.hostedExisting(w, r, rt)
	if !ok {
		return
	}
	var body struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	}
	if !decodeBody(w, r, maxJSONBody, &body) {
		return
	}
	d, err := model.ParseDigest("sha256:" + body.OID)
	if err != nil || !validOIDHex(body.OID) {
		writeLFS(w, http.StatusUnprocessableEntity, map[string]string{"message": "not a sha256"})
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	if _, _, err := h.usable(r, repo.Name, p.Subject, d, body.Size); err != nil {
		if errors.Is(err, errNotUploaded) {
			writeLFS(w, http.StatusNotFound, map[string]string{"message": "the object was not uploaded"})
			return
		}
		h.fail(w, r, err, "")
		return
	}
	writeLFS(w, http.StatusOK, map[string]any{})
}

var errNotUploaded = errors.New("object is not uploaded for this caller and repository")

// usable decides whether a commit may name a blob, and its size. wantSize below
// zero means the client did not say. The blob must be staged by this actor for
// this repository and unexpired, or placed in a repository the caller can read
// (ADR 37 decision 9, invariant I2). A size that disagrees is the same answer as
// no upload: the client uploads again.
func (h *handler) usable(r *http.Request, repo, actor string, d model.Digest, wantSize int64) (int64, bool, error) {
	staged, err := h.reg.HFBlobsStaged(r.Context(), repo, actor, []model.Digest{d})
	if err != nil {
		return 0, false, err
	}
	return h.usableWith(r, &lazyReadable{h: h, r: r}, staged, d, wantSize)
}

// lazyReadable computes the repositories a caller can read once, the first time
// it is needed, for a commit that names many files.
type lazyReadable struct {
	h     *handler
	r     *http.Request
	names []string
	done  bool
}

func (l *lazyReadable) get() ([]string, error) {
	if !l.done {
		names, err := l.h.readable(l.r)
		if err != nil {
			return nil, err
		}
		l.names, l.done = names, true
	}
	return l.names, nil
}

func (h *handler) usableWith(r *http.Request, readable *lazyReadable, staged map[model.Digest]int64, d model.Digest, wantSize int64) (int64, bool, error) {
	ctx := r.Context()
	if size, ok := staged[d]; ok && (wantSize < 0 || wantSize == size) {
		return size, true, nil
	}
	names, err := readable.get()
	if err != nil {
		return 0, false, err
	}
	placed, err := h.placedReadable(r, names, d)
	if err != nil {
		return 0, false, err
	}
	if !placed {
		return 0, false, errNotUploaded
	}
	size, ok, err := h.reg.BlobSize(ctx, d)
	if err != nil {
		return 0, false, err
	}
	if !ok || (wantSize >= 0 && wantSize != size) {
		return 0, false, errNotUploaded
	}
	return size, false, nil
}

// ---- the signed byte routes ----

// serveSigned answers the three routes that carry a signed URL and no bearer
// credential. They check the signature first and nothing else: every failure is
// the same 403, whatever was wrong, and nothing about the repository is learned
// without a valid one. What they do is stage bytes the signature was minted for.
func (h *handler) serveSigned(w http.ResponseWriter, r *http.Request, rt route) {
	action, method := actionSingle, http.MethodPut
	switch rt.kind {
	case routeLFSPart:
		action = actionPart
	case routeLFSComplete:
		action, method = actionComplete, http.MethodPost
	case routeLFSPut:
	default:
		writeAPIError(w, errNoRoute)
		return
	}
	if r.Method != method {
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	g, err := h.keys.verify(r.Context(), r.Method, action, rt.repo, rt.oid, rt.part, r.URL.Query())
	if err != nil {
		if errors.Is(err, errBadSignature) {
			writeAPIError(w, hubError{http.StatusForbidden, "", errBadSignature.Error()})
			return
		}
		h.fail(w, r, err, "")
		return
	}
	oid, err := model.ParseDigest("sha256:" + rt.oid)
	if err != nil || g.size > maxObjectBytes {
		writeAPIError(w, hubError{http.StatusForbidden, "", errBadSignature.Error()})
		return
	}
	switch rt.kind {
	case routeLFSPut:
		h.handleLFSPut(w, r, rt, g, oid)
	case routeLFSPart:
		h.handleLFSPart(w, r, rt, g, oid)
	default:
		h.handleLFSComplete(w, r, rt, g, oid)
	}
}

// bodyLength refuses a request whose declared length is not the length the
// signature was minted for. A chunked body has no declared length and is held to
// it as it is read.
func bodyLength(w http.ResponseWriter, r *http.Request, want int64) bool {
	if r.ContentLength >= 0 && r.ContentLength != want {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "the body is not " + strconv.FormatInt(want, 10) + " bytes"})
		return false
	}
	return true
}

func (h *handler) handleLFSPut(w http.ResponseWriter, r *http.Request, rt route, g grant, oid model.Digest) {
	if !bodyLength(w, r, g.size) {
		return
	}
	err := h.reg.StageHFBlob(r.Context(), registry.StageHFBlobParams{
		Repo: rt.repo, Actor: g.actor, Oid: oid, Size: g.size, Body: r.Body,
		Expires: h.now().Add(registry.HFStagedBlobTTL),
	})
	if err != nil {
		h.failUpload(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *handler) handleLFSPart(w http.ResponseWriter, r *http.Request, rt route, g grant, oid model.Digest) {
	chunk := h.chunkSizeFor(g.size)
	parts := partCount(g.size, chunk)
	if rt.part > parts {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "there is no such part"})
		return
	}
	want := chunk
	if rt.part == parts {
		want = g.size - int64(parts-1)*chunk
	}
	if !bodyLength(w, r, want) {
		return
	}
	etag, err := h.reg.StageHFPart(r.Context(), registry.StageHFPartParams{
		Repo: rt.repo, Actor: g.actor, Oid: oid, Number: rt.part, Size: want, Body: r.Body,
		// The URLs stop working at g.expires, so the part is of no use after it.
		Expires: g.expires.Add(time.Hour),
	})
	if err != nil {
		h.failUpload(w, r, err)
		return
	}
	w.Header().Set("ETag", `"`+etag.Hex()+`"`)
	w.WriteHeader(http.StatusOK)
}

func (h *handler) handleLFSComplete(w http.ResponseWriter, r *http.Request, rt route, g grant, oid model.Digest) {
	var body struct {
		OID   string `json:"oid"`
		Parts []struct {
			PartNumber int    `json:"partNumber"`
			ETag       string `json:"etag"`
		} `json:"parts"`
	}
	if !decodeBody(w, r, 4<<20, &body) {
		return
	}
	if body.OID != rt.oid {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "the oid is not the object's"})
		return
	}
	refs := make([]registry.HFPartRef, len(body.Parts))
	for i, p := range body.Parts {
		refs[i] = registry.HFPartRef{Number: p.PartNumber, ETag: p.ETag}
	}
	chunk := h.chunkSizeFor(g.size)
	// The completion reads every part again, which for a large object outlasts a
	// proxy's timeout. It runs detached from the request, so a client that gave up
	// does not cancel it; the client's retry waits on the same lock and then finds
	// the object staged (CompleteHFUpload).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), completionTimeout)
	defer cancel()
	start := h.now()
	err := h.reg.CompleteHFUpload(ctx, registry.CompleteHFUploadParams{
		Repo: rt.repo, Actor: g.actor, Oid: oid, Size: g.size, Parts: refs, WantParts: partCount(g.size, chunk),
		Expires: h.now().Add(registry.HFStagedBlobTTL),
	})
	if err == nil {
		h.log.InfoContext(ctx, "hugging face upload completed", slog.String("request_id", h.requestID(r.Context())),
			slog.String("oid", rt.oid), slog.Int64("size", g.size), slog.Int("parts", len(refs)),
			slog.Duration("elapsed", h.now().Sub(start)))
	}
	if err != nil {
		h.failUpload(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// failUpload answers a failed byte route. A repository that is gone or is not a
// hosted Hugging Face one is 404 here, after a valid signature; the rest are the
// same answers as everywhere.
func (h *handler) failUpload(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, registry.ErrNotFound) || errors.Is(err, registry.ErrWrongProtocol) {
		writeAPIError(w, repoNotFound())
		return
	}
	h.fail(w, r, err, "")
}

// ---- commit ----

type commitLine struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

func (h *handler) handleCommit(w http.ResponseWriter, r *http.Request, rt route) {
	repo, ok := h.hostedExisting(w, r, rt)
	if !ok {
		return
	}
	endpoint, ok := h.endpoint(rt.repo)
	if !ok {
		h.noPublicURL(w, r)
		return
	}
	if r.URL.Query().Get("create_pr") != "" {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "pull requests are not supported"})
		return
	}
	ops, herr := parseCommit(http.MaxBytesReader(w, r.Body, maxCommitBody))
	if herr != nil {
		writeAPIError(w, *herr)
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())

	params := registry.CommitHFParams{
		Repo: rt.repo, Kind: rt.hfKind, ID: rt.id, Branch: rt.rev,
		ParentCommit: ops.parent, Message: ops.summary, Actor: p.Subject,
		DeleteFiles: ops.deleteFiles, DeleteFolders: ops.deleteFolders,
	}
	for _, f := range ops.files {
		params.Put = append(params.Put, registry.HFPut{Path: f.path, Body: bytes.NewReader(f.content), Size: int64(len(f.content))})
	}
	var consumed []model.Digest
	// The staged rows of every lfsFile in one query, and the readable repositories
	// computed once however many files there are.
	oids := make([]model.Digest, len(ops.lfs))
	for i, l := range ops.lfs {
		oids[i] = l.oid
	}
	stagedRows, err := h.reg.HFBlobsStaged(r.Context(), repo.Name, p.Subject, oids)
	if err != nil {
		h.fail(w, r, err, rt.rev)
		return
	}
	readable := &lazyReadable{h: h, r: r}
	for _, l := range ops.lfs {
		// The rule of ADR 37 decision 9: staged by this caller for this
		// repository, or placed where they can read it. Anything else is a 400, so
		// a caller cannot commit a sha256 they merely know.
		size, staged, err := h.usableWith(r, readable, stagedRows, l.oid, l.size)
		if err != nil {
			if errors.Is(err, errNotUploaded) {
				writeAPIError(w, hubError{http.StatusBadRequest, "", "the file " + echo(l.path) + " was not uploaded for this repository: upload it again"})
				return
			}
			h.fail(w, r, err, rt.rev)
			return
		}
		if staged {
			consumed = append(consumed, l.oid)
		}
		params.Put = append(params.Put, registry.HFPut{Path: l.path, Existing: l.oid, Size: size, LFS: true})
	}
	res, err := h.reg.CommitHF(r.Context(), params)
	if err != nil {
		h.fail(w, r, err, rt.rev)
		return
	}
	// The staging rows are spent: the files rows root the blobs now. A failure
	// here only leaves rows to expire. Consuming also keeps the knowledge a
	// later upload is rebuilt from, so it runs detached: a client that
	// disconnects after the commit must not lose it.
	consumeCtx, cancelConsume := context.WithTimeout(context.WithoutCancel(r.Context()), consumeTimeout)
	defer cancelConsume()
	if err := h.reg.ConsumeHFStaged(consumeCtx, rt.repo, p.Subject, consumed); err != nil {
		h.log.WarnContext(r.Context(), "consuming staged uploads", slog.String("request_id", h.requestID(r.Context())), slog.String("error", err.Error()))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"commitOid":  res.Commit,
		"commitUrl":  endpoint + "/" + webPrefix(rt.hfKind) + rt.id + "/commit/" + res.Commit,
		"hookOutput": "",
	})
}

type inlineFile struct {
	path    string
	content []byte
}

type lfsFileOp struct {
	path string
	oid  model.Digest
	size int64 // -1 when the client did not say, as a copy does not
}

type commitOps struct {
	summary, parent string
	files           []inlineFile
	lfs             []lfsFileOp
	deleteFiles     []string
	deleteFolders   []string
}

func bad(msg string) *hubError { return &hubError{http.StatusBadRequest, "", msg} }

// parseCommit reads the ndjson body of a commit: a header, then one operation per
// line. It enforces the bounds of ADR 37 decision 9 (the body's size is the
// reader's), refuses an unknown key, and validates every path, so nothing
// reaches the registry unchecked (rule 5).
func parseCommit(body io.Reader) (commitOps, *hubError) {
	var ops commitOps
	dec := json.NewDecoder(body)
	n := 0
	for {
		var line commitLine
		err := dec.Decode(&line)
		if errors.Is(err, io.EOF) {
			break
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return ops, &hubError{http.StatusRequestEntityTooLarge, "", "the commit is too large"}
		}
		if err != nil {
			return ops, bad("the commit body is not newline-delimited JSON")
		}
		n++
		if n == 1 {
			if line.Key != "header" {
				return ops, bad("the first line of a commit is its header")
			}
			var hd struct {
				Summary      string `json:"summary"`
				Description  string `json:"description"`
				ParentCommit string `json:"parentCommit"`
			}
			if err := json.Unmarshal(line.Value, &hd); err != nil {
				return ops, bad("the commit header is not valid")
			}
			// One message, as git keeps it: the title, an empty line, the rest.
			msg := hd.Summary
			if hd.Description != "" {
				msg += "\n\n" + hd.Description
			}
			ops.summary, ops.parent = cleanSummary(msg), hd.ParentCommit
			continue
		}
		if n-1 > maxOperations {
			return ops, &hubError{http.StatusRequestEntityTooLarge, "", "too many operations in one commit"}
		}
		if herr := ops.add(line); herr != nil {
			return ops, herr
		}
	}
	if n == 0 {
		return ops, bad("the commit has no header")
	}
	return ops, nil
}

// cleanSummary makes a commit message storable: valid UTF-8, no NUL, bounded.
func cleanSummary(s string) string {
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "")
	if len(s) > maxSummaryLen {
		s = strings.ToValidUTF8(s[:maxSummaryLen], "")
	}
	if !utf8.ValidString(s) {
		return ""
	}
	return s
}

func (ops *commitOps) add(line commitLine) *hubError {
	var v struct {
		Path     string `json:"path"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Algo     string `json:"algo"`
		OID      string `json:"oid"`
		Size     *int64 `json:"size"`
	}
	if err := json.Unmarshal(line.Value, &v); err != nil {
		return bad("an operation is not valid")
	}
	dir := strings.TrimSuffix(v.Path, "/")
	if line.Key == "deletedFolder" {
		v.Path = dir
	}
	if err := model.ValidHFFilePath(v.Path); err != nil {
		return bad("a path is not valid: " + echo(v.Path))
	}
	switch line.Key {
	case "file":
		content, herr := decodeInline(v.Path, v.Content, v.Encoding)
		if herr != nil {
			return herr
		}
		ops.files = append(ops.files, inlineFile{path: v.Path, content: content})
	case "lfsFile":
		if v.Algo != "" && v.Algo != "sha256" {
			return bad("only sha256 objects are supported")
		}
		d, err := model.ParseDigest("sha256:" + v.OID)
		if err != nil || !validOIDHex(v.OID) {
			return bad("the oid of " + echo(v.Path) + " is not a sha256")
		}
		size := int64(-1)
		if v.Size != nil {
			if *v.Size < 0 {
				return bad("a size is not valid")
			}
			size = *v.Size
		}
		ops.lfs = append(ops.lfs, lfsFileOp{path: v.Path, oid: d, size: size})
	case "deletedFile":
		ops.deleteFiles = append(ops.deleteFiles, v.Path)
	case "deletedFolder":
		ops.deleteFolders = append(ops.deleteFolders, v.Path)
	default:
		return bad("unknown operation: " + echo(line.Key))
	}
	return nil
}

// decodeInline reads an inline file. One at the LFS threshold or above is
// refused whatever preupload said, so a client that ignored the upload mode
// cannot put a large file in the commit body (ADR 37 decision 9).
func decodeInline(path, content, encoding string) ([]byte, *hubError) {
	switch encoding {
	case "", "base64":
		if base64.StdEncoding.DecodedLen(len(content)) >= lfsThreshold+3 {
			return nil, bad("the file " + echo(path) + " is too large to send inline: upload it through LFS")
		}
		b, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, bad("the content of " + echo(path) + " is not base64")
		}
		if len(b) >= lfsThreshold {
			return nil, bad("the file " + echo(path) + " is too large to send inline: upload it through LFS")
		}
		return b, nil
	case "utf-8":
		if len(content) >= lfsThreshold {
			return nil, bad("the file " + echo(path) + " is too large to send inline: upload it through LFS")
		}
		return []byte(content), nil
	}
	return nil, bad("unknown encoding: " + echo(encoding))
}

// ---- branches and tags ----

func (h *handler) handleRefWrite(w http.ResponseWriter, r *http.Request, rt route) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		// The method is checked after authorization, so an unauthenticated caller
		// learns nothing here.
		if _, ok := h.hosted(w, r, rt, true); !ok {
			return
		}
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	if _, ok := h.hostedExisting(w, r, rt); !ok {
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	ctx := r.Context()
	var err error
	switch {
	case rt.word == "branch" && r.Method == http.MethodPost:
		var body struct {
			StartingPoint string `json:"startingPoint"`
		}
		if r.ContentLength != 0 && !decodeBody(w, r, maxJSONBody, &body) {
			return
		}
		err = h.reg.AddHFRef(ctx, rt.repo, rt.hfKind, rt.id, rt.rev, "branch", body.StartingPoint, p.Subject, "branch created")
	case rt.word == "branch":
		err = h.reg.DeleteHFRef(ctx, rt.repo, rt.hfKind, rt.id, rt.rev, "branch", p.Subject)
	case r.Method == http.MethodPost:
		// POST tag/{rev}: the revision to tag is in the path and the tag's name in
		// the body.
		var body struct {
			Tag     string `json:"tag"`
			Message string `json:"message"`
		}
		if !decodeBody(w, r, maxJSONBody, &body) {
			return
		}
		msg := cleanSummary(body.Message)
		if msg == "" {
			msg = "tag created"
		}
		err = h.reg.AddHFRef(ctx, rt.repo, rt.hfKind, rt.id, body.Tag, "tag", rt.rev, p.Subject, msg)
	default:
		// DELETE tag/{tag}: the segment names the tag.
		err = h.reg.DeleteHFRef(ctx, rt.repo, rt.hfKind, rt.id, rt.rev, "tag", p.Subject)
	}
	if err != nil {
		h.fail(w, r, err, rt.rev)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// xetTokenExpirationHeader is xet-core's XET_TOKEN_EXPIRATION_HEADER
// (git_xet/src/constants.rs). huggingface_hub reads the same name; a client that
// does not find it reports that the server did not set the Xet headers. It is
// not "X-Xet-Expiration".
const xetTokenExpirationHeader = "X-Xet-Token-Expiration" //nolint:gosec // G101: a header name, not a credential

// handleXetToken answers xet-write-token with a Sindri-signed Xet token for an
// authorized writer of a hosted repository. xet-read-token is never served: a
// download goes through the existing read routes. Every call authorizes again,
// so a refresh is another call.
func (h *handler) handleXetToken(w http.ResponseWriter, r *http.Request, rt route) {
	notServed := hubError{http.StatusMethodNotAllowed, "", "xet-read-token is not served: Sindri serves downloads through its own read routes"}
	if rt.word != "xet-write-token" {
		if _, ok := h.authorize(w, r, rt, auth.RoleWrite, false); !ok {
			return
		}
		writeAPIError(w, notServed)
		return
	}
	if _, ok := h.hostedExisting(w, r, rt); !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "only GET reads a Xet token"})
		return
	}
	endpoint, ok := h.endpoint(rt.repo)
	if !ok {
		h.noPublicURL(w, r)
		return
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	token, expires, err := h.keys.mintXetToken(r.Context(), rt.repo, p.Subject)
	if err != nil {
		h.fail(w, r, err, rt.rev)
		return
	}
	casURL := endpoint + "/cas"
	exp := strconv.FormatInt(expires.Unix(), 10)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Xet-Access-Token", token)
	w.Header().Set(xetTokenExpirationHeader, exp)
	w.Header().Set("X-Xet-Cas-Url", casURL)
	writeJSON(w, http.StatusOK, map[string]any{"accessToken": token, "exp": expires.Unix(), "casUrl": casURL})
}
