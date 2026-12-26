package ui

import (
	"net/http"

	"github.com/spj/sindri/internal/auth"
)

// homePage holds what the home template renders. Every count is over the
// repositories the caller may read, and nothing else.
type homePage struct {
	chrome
	// FirstRun is true when nothing is published anywhere the caller may
	// read: the page then shows the three-step start instead.
	FirstRun bool
	// Total counts readable repositories.
	Total int
	// Repos lists the caller's writable repositories first, then the rest,
	// each linking to its page.
	Repos []repoView
	// ReposHref links to the full repository list.
	ReposHref string
}

// home is the landing page: a summary for a returning caller and a
// three-step start for a first one, with the full repository list one
// click away.
func (h *handler) home(w http.ResponseWriter, r *http.Request) {
	all, err := h.opts.Registry.AllRepositories(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	// A writable repository is readable too, so each goes in one list only.
	var writable, rest []repoView
	for _, repo := range all {
		if !readable(r, repo) {
			continue
		}
		if auth.Authorize(principal(r), repo, auth.RoleWrite) == nil {
			writable = append(writable, viewRepo(repo))
		} else {
			rest = append(rest, viewRepo(repo))
		}
	}
	total := len(writable) + len(rest)
	data := homePage{
		chrome:    h.chrome(r, "Home"),
		FirstRun:  total == 0,
		Total:     total,
		ReposHref: reposHref,
	}
	data.Repos = append(data.Repos, writable...)
	data.Repos = append(data.Repos, rest...)
	h.render(w, r, "home", "", http.StatusOK, data)
}
