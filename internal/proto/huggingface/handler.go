package huggingface

// The Hugging Face adapter. Every route authorizes through auth.Authorize, and a
// caller who may not read a repository is told it does not exist (ADR 37 decision
// 7). Three routes answer without a bearer credential: the single PUT, a part PUT
// and the completion of an upload, because huggingface_hub sends none on them.
// They and the Xet CAS routes are the Hugging Face upload-byte exception to
// rule 7: the LFS routes are guarded by a signed URL (sign.go), the CAS routes by
// a Sindri-signed Xet token in the bearer header instead of an OIDC credential
// (xet_upload.go). A route-walk test keeps the list to those.

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/proto/huggingface/xet"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/resolve"
)

// Options wires the Hugging Face adapter.
type Options struct {
	Resolver *resolve.Resolver
	// Auth authenticates every request.
	Auth auth.Authenticator
	// PublicURL is the origin clients reach this server at. The LFS batch answer
	// and the commit answer carry absolute URLs built from it; nothing is derived
	// from the request's Host (ADR 37 decision 12). Without it uploads answer 500.
	PublicURL string
	// Now is the clock signed URLs are minted and checked against. Nil is
	// time.Now.
	Now func() time.Time
	// ChunkSize is the part size of a multipart upload. Zero is 64 MiB; a test
	// sets it small to make an object several parts.
	ChunkSize int64
	// Logger receives the errors of the upload routes. Nil discards them.
	Logger *slog.Logger
	// RequestID names a request in those logs, as the other adapters' do. Nil logs
	// none.
	RequestID func(context.Context) string

	// The fields below are seams for tests in this package; zero is the default.
	// bodyStall and minBodyRate replace the CAS body's stall rule, chunkBudget
	// the shard's chunk-step budget, and xorbSlots and shardSlots the global
	// concurrency bounds.
	bodyStall   time.Duration
	minBodyRate int64
	chunkBudget int64
	xorbSlots   int
	shardSlots  int
	// actorWait replaces actorSlotWait, and maxXorbs and maxIndexChunks the
	// shard's work caps.
	actorWait      time.Duration
	maxXorbs       int
	maxIndexChunks int64
	maxKnownTerms  int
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
	h := &handler{
		res: opts.Resolver, reg: opts.Resolver.Registry(),
		publicURL: strings.TrimRight(opts.PublicURL, "/"), now: opts.Now, chunk: opts.ChunkSize, log: opts.Logger, requestID: opts.RequestID,
	}
	if h.now == nil {
		h.now = time.Now
	}
	if h.chunk <= 0 {
		h.chunk = defaultChunkSize
	}
	if h.requestID == nil {
		h.requestID = func(context.Context) string { return "" }
	}
	if h.log == nil {
		h.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	h.keys = newKeyring(h.reg, h.now)
	h.xorbSem = make(chan struct{}, cmp.Or(opts.xorbSlots, maxConcurrentXorbs))
	h.shardSem = make(chan struct{}, cmp.Or(opts.shardSlots, maxConcurrentShards))
	h.heartbeat = shardHeartbeat
	h.bodyStall = cmp.Or(opts.bodyStall, bodyStallTimeout)
	h.minBodyRate = cmp.Or(opts.minBodyRate, minBodyRate)
	h.chunkBudget = cmp.Or(opts.chunkBudget, int64(xet.MaxShardChunks))
	h.actorWait = cmp.Or(opts.actorWait, actorSlotWait)
	h.maxXorbs = cmp.Or(opts.maxXorbs, maxShardXorbs)
	h.maxIndexChunks = cmp.Or(opts.maxIndexChunks, int64(maxShardIndexChunks))
	h.maxKnownTerms = cmp.Or(opts.maxKnownTerms, maxShardKnownTerms)
	h.authenticate = auth.Middleware(opts.Auth, denyUnauthenticated)
	return http.HandlerFunc(h.serve)
}

type handler struct {
	res          *resolve.Resolver
	reg          *registry.Registry
	authenticate func(http.Handler) http.Handler

	publicURL string
	now       func() time.Time
	chunk     int64
	log       *slog.Logger
	keys      *keyring
	// xorbSem and shardSem bound the Xet uploads in flight (xet_shard.go).
	xorbSem, shardSem chan struct{}
	// heartbeat is how often a v2 shard stream repeats its last event.
	heartbeat time.Duration
	// actors caps the CAS uploads of one actor in one repository.
	actors actorSlots
	// bodyStall, minBodyRate and chunkBudget are the Options seams, defaulted.
	bodyStall   time.Duration
	minBodyRate int64
	chunkBudget int64
	// actorWait, maxXorbs and maxIndexChunks are the Options seams, defaulted.
	actorWait      time.Duration
	maxXorbs       int
	maxIndexChunks int64
	maxKnownTerms  int
	// noDeadline logs once that read deadlines are unsupported.
	noDeadline sync.Once
	requestID  func(context.Context) string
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
	if ok && rt.kind.signed() {
		// No bearer credential: the signature in the query is the credential, and
		// serveSigned checks it before it does anything else.
		h.serveSigned(w, r, rt)
		return
	}
	if ok && rt.kind.xetToken() {
		// A Sindri-signed Xet token is the credential, checked by serveCAS before
		// anything else.
		h.serveCAS(w, r, rt)
		return
	}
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
	case routeCommits:
		h.readOnly(w, r, rt, read, h.handleCommits)
	case routeWhoami:
		h.readOnly(w, r, rt, read, h.handleWhoami)
	case routePathsInfo:
		if r.Method != http.MethodPost {
			writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
			return
		}
		h.handlePathsInfo(w, r, rt)
	case routeCreate:
		h.postOnly(w, r, rt, h.handleCreate)
	case routePreupload:
		h.postOnly(w, r, rt, h.handlePreupload)
	case routeCommit:
		h.postOnly(w, r, rt, h.handleCommit)
	case routeLFSBatch:
		h.postOnly(w, r, rt, h.handleLFSBatch)
	case routeLFSVerify:
		h.postOnly(w, r, rt, h.handleLFSVerify)
	case routeRefWrite:
		h.handleRefWrite(w, r, rt)
	case routeXetToken:
		h.handleXetToken(w, r, rt)
	case routeValidateYAML:
		h.postOnly(w, r, rt, h.handleValidateYAML)
	default:
		writeAPIError(w, errNoRoute)
	}
}

// postOnly serves a route that takes POST. Authorization comes first inside the
// handler, so the method is checked there only for a caller allowed to know.
func (h *handler) postOnly(w http.ResponseWriter, r *http.Request, rt route, next func(http.ResponseWriter, *http.Request, route)) {
	if r.Method != http.MethodPost {
		if _, ok := h.authorize(w, r, rt, auth.RoleWrite, false); !ok {
			return
		}
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	next(w, r, rt)
}

func (h *handler) readOnly(w http.ResponseWriter, r *http.Request, rt route, read bool, next func(http.ResponseWriter, *http.Request, route)) {
	if !read {
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	next(w, r, rt)
}
