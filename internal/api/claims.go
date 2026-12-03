package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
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

// deleteHFRepoID removes every commit of a hosted Hugging Face repository id, so
// an id created by mistake can be emptied and its organisation's claim released.
// Admin only, because it deletes history that is immutable everywhere else. The
// name is the package name, models/acme/x or datasets/acme/x, escaped like any
// package name. The bytes stay for the garbage collector (ADR 19).
func (a *api) deleteHFRepoID(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r, "delete a Hugging Face repository id") {
		return
	}
	kind, id, ok := model.ParseHFPackage(model.LowerHFName(packageName(r)))
	if !ok {
		a.writeError(w, r, http.StatusBadRequest, "INVALID_ARGUMENT", "the name must be models/<org>/<name> or datasets/<org>/<name>")
		return
	}
	n, err := a.reg.DeleteHFRepoID(r.Context(), chi.URLParam(r, "repo"), kind, id, actor(r))
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	a.writeJSON(w, r, http.StatusOK, struct {
		Name    string `json:"name"`
		Commits int    `json:"commits_removed"`
	}{kind.Package(id), n})
}

// rotateHFSigningKey makes a new key the one that signs Hugging Face upload
// URLs. The previous keys stay valid for longer than any URL they signed can
// live, so an upload in flight is not failed. With ?revoke_previous=true every
// earlier key is deleted at once, for a key that leaked, and the URLs they signed
// stop working. Admin only.
func (a *api) rotateHFSigningKey(w http.ResponseWriter, r *http.Request) {
	if !a.requireAdmin(w, r, "rotate the Hugging Face signing key") {
		return
	}
	var rot registry.HFRotation
	var err error
	if r.URL.Query().Get("revoke_previous") == "true" {
		rot, err = a.reg.RevokeAndRotateHFSigningKey(r.Context())
	} else {
		rot, err = a.reg.RotateHFSigningKey(r.Context(), true, 0)
	}
	if err != nil {
		a.writeRegistryError(w, r, err)
		return
	}
	a.writeJSON(w, r, http.StatusOK, struct {
		KeyID   string `json:"key_id"`
		Keys    int    `json:"keys"`
		Removed int64  `json:"removed"`
	}{rot.KeyID, rot.Keys, rot.Removed})
}
