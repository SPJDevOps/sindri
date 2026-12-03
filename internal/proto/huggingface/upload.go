package huggingface

import (
	"net/http"

	"github.com/spj/sindri/internal/auth"
)

// handleUpload answers every write route. Uploads, repository creation, ref
// changes and the Xet token come in a later release.
//
// TODO(SIN-130): serve preupload, the LFS batch route, the signed upload URLs,
// commit, create, branch and tag, and the Xet routes (ADR 37 decisions 4, 7, 9).
// Until then each of them authorizes like a write, so the answer does not depend
// on whether the caller could have written, and then refuses: 405, in the Hub's
// shape.
func (h *handler) handleUpload(w http.ResponseWriter, r *http.Request, rt route) {
	// repos/create names no repository in its path; the repository is the
	// endpoint's, so it authorizes against that.
	if _, ok := h.authorize(w, r, rt, auth.RoleWrite, false); !ok {
		return
	}
	writeAPIError(w, hubError{http.StatusMethodNotAllowed, "", "uploads are not available on this server yet"})
}
