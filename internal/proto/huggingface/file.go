package huggingface

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/spj/sindri/internal/auth"
)

type rangeStatus int

const (
	// rangeNone: no usable Range, or one the server answers whole (a multi-range
	// request, ADR 37 decision 13, or one that does not parse, which RFC 9110
	// says to ignore).
	rangeNone rangeStatus = iota
	rangeOK
	rangeUnsatisfiable
)

// parseRange reads a Range header against the file's size.
func parseRange(h string, size int64) (off, length int64, st rangeStatus) {
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, rangeNone
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, rangeNone
	}
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	switch {
	case first == "":
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, rangeNone
		}
		if n == 0 || size == 0 {
			return 0, 0, rangeUnsatisfiable
		}
		n = min(n, size)
		return size - n, n, rangeOK
	case last == "":
		a, err := strconv.ParseInt(first, 10, 64)
		if err != nil || a < 0 {
			return 0, 0, rangeNone
		}
		if a >= size {
			return 0, 0, rangeUnsatisfiable
		}
		return a, size - a, rangeOK
	}
	a, err1 := strconv.ParseInt(first, 10, 64)
	b, err2 := strconv.ParseInt(last, 10, 64)
	if err1 != nil || err2 != nil || a < 0 || b < a {
		return 0, 0, rangeNone
	}
	if a >= size {
		return 0, 0, rangeUnsatisfiable
	}
	b = min(b, size-1)
	return a, b - a + 1, rangeOK
}

// handleFile serves resolve: GET, HEAD and Range. It never redirects: a
// root-relative redirect breaks under the path prefix, and a redirect to a signed
// object-store URL would send bytes past the authorization and placement checks
// (ADR 37 decision 5).
func (h *handler) handleFile(w http.ResponseWriter, r *http.Request, rt route) {
	if _, ok := h.authorize(w, r, rt, auth.RoleRead, true); !ok {
		return
	}
	if !validID(rt) {
		writeResolveError(w, repoNotFound(), "")
		return
	}
	info, err := h.res.HFStat(r.Context(), rt.repo, rt.hfKind, rt.id, rt.rev, rt.path)
	if err != nil {
		writeResolveError(w, classify(err, rt.rev), info.Commit)
		return
	}
	size := info.Entry.Size
	etag := info.Entry.OID
	if info.Entry.LFS != nil {
		etag = info.Entry.LFS.OID.Hex()
	}
	hd := w.Header()
	hd.Set("X-Repo-Commit", info.Commit)
	hd.Set("ETag", `"`+etag+`"`)
	hd.Set("X-Linked-ETag", `"`+etag+`"`)
	hd.Set("X-Linked-Size", strconv.FormatInt(size, 10))
	hd.Set("Accept-Ranges", "bytes")
	hd.Set("Content-Type", "application/octet-stream")

	if r.Method == http.MethodHead {
		hd.Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	off, length, st := parseRange(r.Header.Get("Range"), size)
	if st == rangeUnsatisfiable {
		hd.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
		hd.Set("Content-Length", "0")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	rc, cached, err := h.res.HFOpen(r.Context(), info, st != rangeOK, off, length)
	if err != nil {
		writeResolveError(w, classify(err, rt.rev), info.Commit)
		return
	}
	defer func() { _ = rc.Close() }()

	status := http.StatusOK
	switch {
	case st == rangeOK:
		status = http.StatusPartialContent
		hd.Set("Content-Range", "bytes "+strconv.FormatInt(off, 10)+"-"+strconv.FormatInt(off+length-1, 10)+"/"+strconv.FormatInt(size, 10))
		hd.Set("Content-Length", strconv.FormatInt(length, 10))
	case cached:
		hd.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	// A whole file still streaming from upstream goes out with no length, so the
	// abort below is the only thing that ends a body that failed its hash: a client
	// holding a framed response could not tell a cut stream from a finished one
	// (ADR 14, ADR 24).
	w.WriteHeader(status)
	if _, err := io.Copy(w, rc); err != nil {
		// Headers are sent, so cutting the connection is the only way to say the
		// file is bad. The recoverer passes this value through (ADR 14).
		panic(http.ErrAbortHandler)
	}
}
