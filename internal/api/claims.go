package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// claimReleaseResponse is the audit record of a released claim (SIN-56).
type claimReleaseResponse struct {
	Name       string    `json:"name"`
	Released   []string  `json:"released"`
	ReleasedBy string    `json:"released_by"`
	Reason     string    `json:"reason"`
	ReleasedAt time.Time `json:"released_at"`
}

// releaseClaim frees a package name, or an npm @scope, that a hosted repository
// still claims after its last file went. Admin only. The name is the last path
// segment, escaped like any package name (@acme%2Fui), and is decoded once.
func (a *api) releaseClaim(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r, "release name claims") {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "request body must be JSON with an optional reason")
		return
	}
	rel, err := a.reg.ReleaseClaim(r.Context(), chi.URLParam(r, "repo"), packageName(r), actor(r), body.Reason)
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	a.writeJSON(w, r, http.StatusOK, claimReleaseResponse{
		Name: rel.Name, Released: rel.Released, ReleasedBy: rel.ReleasedBy,
		Reason: rel.Reason, ReleasedAt: rel.ReleasedAt,
	})
}
