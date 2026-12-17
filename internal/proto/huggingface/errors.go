package huggingface

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/resolve"
)

// Hub error codes, which the client reads from X-Error-Code before it reads the
// status or the body (ADR 37 decision 14).
const (
	codeRepoNotFound     = "RepoNotFound"
	codeRevisionNotFound = "RevisionNotFound"
	codeEntryNotFound    = "EntryNotFound"
)

// hubError is what the client is told: a status, an error code, a message.
type hubError struct {
	status  int
	code    string
	message string
}

// maxEchoedRevision bounds how much of a client-supplied name an error repeats.
const maxEchoedRevision = 100

func echo(s string) string {
	if len(s) > maxEchoedRevision {
		return s[:maxEchoedRevision]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// writeAPIError answers an /api route in the Hub's shape: {"error": ...} with the
// two headers. The headers carry the message too, since that is where the client
// looks for it.
func writeAPIError(w http.ResponseWriter, e hubError) {
	setErrorHeaders(w, e)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": e.message})
}

// writeResolveError answers a resolve route: text/plain, with the same headers.
// commit, when the revision resolved, goes in X-Repo-Commit, which the client
// uses to remember that the file is absent.
func writeResolveError(w http.ResponseWriter, e hubError, commit string) {
	setErrorHeaders(w, e)
	if commit != "" {
		w.Header().Set("X-Repo-Commit", commit)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(e.status)
	_, _ = w.Write([]byte(e.message))
}

func setErrorHeaders(w http.ResponseWriter, e hubError) {
	if e.code != "" {
		w.Header().Set("X-Error-Code", e.code)
	}
	w.Header().Set("X-Error-Message", e.message)
}

var errNoRoute = hubError{http.StatusNotFound, codeEntryNotFound, "Not Found"}

func repoNotFound() hubError {
	return hubError{http.StatusNotFound, codeRepoNotFound, "Repository not found"}
}

// classify turns a registry or resolve error into the Hub's answer. Only messages
// written for the client are returned: an unexpected error is a fixed 500 line, so
// no internal text leaks. rev names the revision a not-found error was about.
func classify(err error, rev string) hubError {
	switch {
	case errors.Is(err, resolve.ErrUpstreamUnavailable):
		return hubError{http.StatusBadGateway, "", "upstream registry unavailable"}
	case errors.Is(err, resolve.ErrBusy):
		return hubError{http.StatusServiceUnavailable, "", "registry is busy, try again"}
	case errors.Is(err, resolve.ErrRevisionNotFound):
		return hubError{http.StatusNotFound, codeRevisionNotFound, "Invalid rev id: " + echo(rev)}
	case errors.Is(err, resolve.ErrEntryNotFound):
		return hubError{http.StatusNotFound, codeEntryNotFound, "Entry not found"}
	case errors.Is(err, resolve.ErrHistoryNotServed):
		return hubError{http.StatusNotFound, codeEntryNotFound, "Commit history is served for hosted repositories only"}
	case errors.Is(err, registry.ErrNotFound),
		errors.Is(err, registry.ErrWrongProtocol),
		errors.Is(err, registry.ErrNotPlaced):
		return repoNotFound()
	}
	return hubError{http.StatusInternalServerError, "", "internal error"}
}
