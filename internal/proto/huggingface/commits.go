package huggingface

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spj/sindri/internal/registry"
)

// commitsPageSize is how many commits one answer lists, as on the Hub.
const commitsPageSize = 50

// commitDateFormat is how the Hub writes a date: UTC, milliseconds always.
const commitDateFormat = "2006-01-02T15:04:05.000Z"

type commitAuthor struct {
	User string `json:"user"`
}

type commitDoc struct {
	ID      string         `json:"id"`
	Title   string         `json:"title"`
	Message string         `json:"message"`
	Authors []commitAuthor `json:"authors"`
	Date    string         `json:"date"`
}

// handleCommits answers GET /api/{type}s/{id}/commits/{rev}, which
// list_repo_commits reads: the history of a hosted revision, newest first. The
// author is the recorded subject of the caller who committed, shown to anyone who
// may read the repository. The client follows the Link header to the next page.
func (h *handler) handleCommits(w http.ResponseWriter, r *http.Request, rt route) {
	if !h.prepare(w, r, rt) {
		return
	}
	var cursor int64
	if c := r.URL.Query().Get("cursor"); c != "" {
		n, err := strconv.ParseInt(c, 10, 64)
		if err != nil || n < 1 {
			writeAPIError(w, errBadCursor)
			return
		}
		cursor = n
	}
	page, err := h.res.HFHistory(r.Context(), registry.HFHistoryParams{
		Repo: rt.repo, Kind: rt.hfKind, ID: rt.id, Rev: rt.rev, Cursor: cursor, Limit: commitsPageSize,
	})
	if errors.Is(err, registry.ErrInvalidInput) {
		writeAPIError(w, errBadCursor)
		return
	}
	if err != nil {
		writeAPIError(w, classify(err, rt.rev))
		return
	}
	if page.Next != 0 {
		base, ok := h.endpoint(rt.repo)
		if !ok {
			// A page with no link would pass for the whole history.
			h.log.ErrorContext(r.Context(), "a hugging face commit history of more than one page needs publicUrl, which is not set",
				slog.String("request_id", h.requestID(r.Context())))
			writeAPIError(w, hubError{http.StatusInternalServerError, "", "the server cannot link to the next page: publicUrl is not set"})
			return
		}
		next := base + "/api/" + string(rt.hfKind) + "/" + rt.id + "/commits/" + url.PathEscape(rt.rev) +
			"?cursor=" + strconv.FormatInt(page.Next, 10)
		w.Header().Set("Link", "<"+next+`>; rel="next"`)
	}
	docs := make([]commitDoc, len(page.Entries))
	for i, e := range page.Entries {
		title, rest, _ := strings.Cut(e.Message, "\n")
		docs[i] = commitDoc{
			ID: e.Commit, Title: strings.TrimSpace(title), Message: strings.TrimSpace(rest),
			Authors: []commitAuthor{{User: e.Actor}}, Date: e.At.UTC().Format(commitDateFormat),
		}
	}
	writeJSON(w, http.StatusOK, docs)
}

var errBadCursor = hubError{http.StatusBadRequest, "", "the cursor is not one this server gave"}
