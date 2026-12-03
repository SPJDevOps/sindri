package huggingface

// The Hugging Face adapter. Every route authorizes through auth.Authorize, and a
// caller who may not read a repository is told it does not exist (ADR 37 decision
// 7). Unlike npm there is no route that answers without a credential in this
// release; the signed upload URLs that will be one come with the upload routes
// (SIN-130).

import (
	"net/http"
	"strings"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/resolve"
)

// Options wires the Hugging Face adapter.
type Options struct {
	Resolver *resolve.Resolver
	// Auth authenticates every request.
	Auth auth.Authenticator
}

// Handler returns the /huggingface handler. Mount it with
// r.Mount("/huggingface", ...).
func Handler(opts Options) http.Handler {
	if opts.Resolver == nil {
		panic("huggingface.Handler: nil resolver")
	}
	if opts.Auth == nil {
		panic("huggingface.Handler: nil authenticator")
	}
	h := &handler{res: opts.Resolver, reg: opts.Resolver.Registry()}
	h.authenticate = auth.Middleware(opts.Auth, denyUnauthenticated)
	return http.HandlerFunc(h.serve)
}

type handler struct {
	res          *resolve.Resolver
	reg          *registry.Registry
	authenticate func(http.Handler) http.Handler
}

// denyUnauthenticated answers a missing or bad credential. The client reads the
// message to tell a bad token from a repository that is not there.
func denyUnauthenticated(w http.ResponseWriter, _ *http.Request, _ error) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="sindri"`)
	writeAPIError(w, hubError{http.StatusUnauthorized, "", "Invalid credentials in Authorization header"})
}

// serve authenticates first, so that an anonymous caller learns nothing about
// which paths exist, and then parses the route.
func (h *handler) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/huggingface/")
	rt, ok := parseRoute(path)
	h.authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ok {
			writeAPIError(w, errNoRoute)
			return
		}
		h.serveRoute(w, r, rt)
	})).ServeHTTP(w, r)
}

// authorize checks the caller against the named repository for the role. A caller
// who may not read it is told it does not exist; one who may read but not write is
// told so. The repository must be a Hugging Face one.
func (h *handler) authorize(w http.ResponseWriter, r *http.Request, rt route, need auth.Role, resolveRoute bool) (model.Repository, bool) {
	fail := func(e hubError) {
		if resolveRoute {
			writeResolveError(w, e, "")
			return
		}
		writeAPIError(w, e)
	}
	repo, err := h.reg.RequireHFRepository(r.Context(), rt.repo)
	if err != nil {
		fail(classify(err, ""))
		return model.Repository{}, false
	}
	p, _ := auth.PrincipalFromContext(r.Context())
	if err := auth.Authorize(p, repo, need); err != nil {
		if need == auth.RoleWrite && auth.Authorize(p, repo, auth.RoleRead) == nil {
			fail(hubError{http.StatusForbidden, "", "the caller may not write to this repository"})
			return model.Repository{}, false
		}
		fail(repoNotFound())
		return model.Repository{}, false
	}
	return repo, true
}

// validID refuses an id the Hub could not have, before it reaches a lookup. A
// hosted repository has only ids with a namespace; a proxy also reads root ids.
func validID(rt route) bool {
	return rt.hfKind.Valid() && model.ValidHFRepoID(rt.id, false) == nil
}

func (h *handler) serveRoute(w http.ResponseWriter, r *http.Request, rt route) {
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch rt.kind {
	case routeFile:
		if !read {
			writeResolveError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"}, "")
			return
		}
		h.handleFile(w, r, rt)
	case routeRepoInfo, routeRevision:
		h.readOnly(w, r, rt, read, h.handleRevision)
	case routeTree:
		h.readOnly(w, r, rt, read, h.handleTree)
	case routeRefs:
		h.readOnly(w, r, rt, read, h.handleRefs)
	case routeWhoami:
		h.readOnly(w, r, rt, read, h.handleWhoami)
	case routePathsInfo:
		if r.Method != http.MethodPost {
			writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
			return
		}
		h.handlePathsInfo(w, r, rt)
	case routeCreate, routePreupload, routeCommit, routeLFSBatch, routeRefWrite, routeXetToken:
		h.handleUpload(w, r, rt)
	default:
		writeAPIError(w, errNoRoute)
	}
}

func (h *handler) readOnly(w http.ResponseWriter, r *http.Request, rt route, read bool, next func(http.ResponseWriter, *http.Request, route)) {
	if !read {
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	next(w, r, rt)
}
