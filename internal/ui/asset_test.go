package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/spj/sindri/web"
)

func assetRouter() http.Handler {
	h := &handler{static: http.FileServerFS(web.Static())}
	r := chi.NewRouter()
	r.Get("/static/{version}/*", h.asset)
	return r
}

func TestAsset_OtherVersionServesCurrentBytesUncached(t *testing.T) {
	cases := map[string]struct {
		path      string
		status    int
		wantCache string
	}{
		"the current version is immutable":        {"/static/" + web.Version + "/sindri.css", 200, "private, max-age=31536000, immutable"},
		"another version gets the file, no-store": {"/static/0000000000/sindri.css", 200, "no-store"},
		"an unknown file is a 404 either way":     {"/static/0000000000/nope.css", 404, ""},
		"an unknown file under the current":       {"/static/" + web.Version + "/nope.css", 404, ""},
		"a directory is not listed":               {"/static/" + web.Version + "/fonts", 404, ""},
		"a directory under another version":       {"/static/0000000000/fonts/", 404, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			assetRouter().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil))
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
			if tc.status != 200 {
				return
			}
			if got := w.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Errorf("Cache-Control %q, want %q", got, tc.wantCache)
			}
			if !strings.Contains(w.Body.String(), "--") { // css custom properties
				t.Error("the body is not the stylesheet")
			}
		})
	}
}

func TestAsset_OtherVersionBytesEqualCurrentBytes(t *testing.T) {
	get := func(path string) string {
		w := httptest.NewRecorder()
		assetRouter().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		return w.Body.String()
	}
	if get("/static/"+web.Version+"/sindri.css") != get("/static/0000000000/sindri.css") {
		t.Error("another version did not get the current bytes")
	}
}
