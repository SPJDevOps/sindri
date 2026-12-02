package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/spj/sindri/internal/auth"
	"github.com/spj/sindri/internal/model"
)

// maxYankReason bounds the free-text reason, which every simple-index page of
// the project repeats for each file of the version.
const maxYankReason = 1024

// yankVersion marks every file of a hosted PyPI version yanked (PEP 592,
// SIN-121). twine has no yank command, so the management API is where a
// publisher does it. The body is optional: {"reason": "..."}.
func (a *api) yankVersion(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireRepo(w, r, chi.URLParam(r, "repo"), auth.RoleWrite); !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	// encoding/json turns invalid UTF-8 into U+FFFD, so it is checked on the raw bytes.
	if err != nil || !utf8.Valid(raw) {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "request body must be valid UTF-8 JSON with an optional reason")
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "request body must be JSON with an optional reason")
			return
		}
	}
	if len(body.Reason) > maxYankReason {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "reason is too long")
		return
	}
	if model.HasControl(body.Reason) {
		// pip prints the reason to the installing user's terminal.
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "reason must not contain control characters")
		return
	}
	err = a.reg.YankVersion(r.Context(), chi.URLParam(r, "repo"), packageName(r), chi.URLParam(r, "version"), body.Reason, actor(r))
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// unyankVersion clears what yankVersion set.
func (a *api) unyankVersion(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireRepo(w, r, chi.URLParam(r, "repo"), auth.RoleWrite); !ok {
		return
	}
	err := a.reg.UnyankVersion(r.Context(), chi.URLParam(r, "repo"), packageName(r), chi.URLParam(r, "version"))
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
