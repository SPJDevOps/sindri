package huggingface

// The Xet CAS routes under /huggingface/{repo}/cas: the xorb, chunk and grant
// routes of v1, and the shard routes of v1 and v2 (xet_shard.go). With the LFS byte routes
// they are the Hugging Face upload-byte exception to rule 7 (ADR 37): they skip
// the OIDC and machine-token verifier and answer to the Sindri-signed Xet token
// that xet-write-token minted after auth.Authorize (ADR 37 decision 7). They
// stage hash-checked bytes and place nothing; only an authorized commit places.
// A route-walk test keeps the list of routes that skip bearer auth to the LFS
// byte routes and these.

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/proto/huggingface/xet"
	"github.com/spj/sindri/internal/registry"
)

// bearerToken is the value of an Authorization: Bearer header, or "".
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	v := r.Header.Get("Authorization")
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return ""
	}
	return v[len(prefix):]
}

// denyXetToken answers a missing or bad Xet token. hf_xet refreshes its token on
// a 401, so every fault is the same short answer with no detail.
func denyXetToken(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeAPIError(w, hubError{http.StatusUnauthorized, "", "invalid or expired Xet token"})
}

// serveCAS checks the token before it reads the body or touches the registry, so
// a request without a valid token learns nothing about whether the repository
// exists.
func (h *handler) serveCAS(w http.ResponseWriter, r *http.Request, rt route) {
	g, err := h.keys.verifyXetToken(r.Context(), rt.repo, bearerToken(r))
	if err != nil {
		if errors.Is(err, errBadSignature) {
			denyXetToken(w)
			return
		}
		h.fail(w, r, err, "")
		return
	}
	switch rt.kind {
	case routeCASXorb:
		h.handleCASXorb(w, r, rt, g)
	case routeCASShard:
		h.handleCASShard(w, r, rt, g)
	default:
		// No dedup oracle and no grants (ADR 37): a chunk is never reported as
		// held, and a grant is never issued.
		writeAPIError(w, hubError{http.StatusNotFound, "", "Not Found"})
	}
}

func (h *handler) handleCASXorb(w http.ResponseWriter, r *http.Request, rt route, g grant) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "method not allowed"})
		return
	}
	limits := xet.DefaultLimits()
	if r.ContentLength <= 0 || r.ContentLength > limits.MaxSerialized {
		writeAPIError(w, hubError{http.StatusBadRequest, "", "a xorb needs a Content-Length between 1 and the xorb size limit"})
		return
	}
	release, ok := h.takeSlots(w, r, h.xorbSem, actorKey{rt.repo, g.actor, false}, maxXorbsPerActor, 0)
	if !ok {
		return
	}
	defer release()
	body := newStallReader(r.Body, h.deadlineSetter(w), h.bodyStall, h.minBodyRate)
	defer body.finish()
	inserted, err := h.reg.StageHFXorb(r.Context(), registry.StageHFXorbParams{
		Repo: rt.repo, Actor: g.actor, XorbHash: rt.hash, Size: r.ContentLength, Body: body,
		Expires: h.now().Add(registry.HFStagedBlobTTL),
		Verify: func(rd io.Reader) (registry.HFXorbIndex, error) {
			x, err := xet.ParseXorb(bufio.NewReader(rd), limits)
			if err != nil {
				return registry.HFXorbIndex{}, err
			}
			return registry.HFXorbIndex{
				Hash: x.Hash.String(), UncompressedSize: x.UncompressedSize,
				ChunkCount: len(x.Chunks), Index: xet.EncodeIndex(x.Chunks),
			}, nil
		},
	})
	if err != nil {
		// A client that ends its body short and closes its side also cancels
		// the request's context, which can fail the store's upload before the
		// verifier reports the short body; that reads as a staging failure, a
		// 5xx. The body ending short is the client's fault either way.
		if body.endedShort() && !errors.Is(err, errBodyStalled) {
			writeAPIError(w, hubError{http.StatusBadRequest, "", "the body ended before its Content-Length"})
			return
		}
		h.failCAS(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"was_inserted": inserted})
}

// failCAS maps what staging a xorb refuses to the answers a Xet client reads.
func (h *handler) failCAS(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, errBodyStalled):
		writeAPIError(w, hubError{http.StatusRequestTimeout, "", "the request body arrived too slowly"})
	case errors.Is(err, registry.ErrStagingStorage):
		// The store failed, whatever it wrapped (a transport error can wrap
		// io.ErrUnexpectedEOF): a 5xx, not a bad request, so the client retries.
		h.fail(w, r, err, "")
	case errors.Is(err, xet.ErrLimit):
		writeAPIError(w, hubError{http.StatusRequestEntityTooLarge, "", "the xorb exceeds a protocol limit"})
	case errors.Is(err, xet.ErrMalformedXorb), errors.Is(err, registry.ErrXorbHashMismatch),
		errors.Is(err, cas.ErrSizeMismatch), errors.Is(err, io.ErrUnexpectedEOF):
		writeAPIError(w, hubError{http.StatusBadRequest, "", "the body is not the xorb its hash names"})
	case errors.Is(err, registry.ErrNotFound), errors.Is(err, registry.ErrWrongProtocol), errors.Is(err, registry.ErrReadOnly):
		writeAPIError(w, repoNotFound())
	default:
		h.fail(w, r, err, "")
	}
}
