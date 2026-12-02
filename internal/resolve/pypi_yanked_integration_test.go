//go:build integration

package resolve_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A proxied file yanked upstream stays yanked through Sindri, in both
// serializations, before and after its bytes are cached, and stays
// downloadable: PEP 592 yanks a file out of resolution, not out of existence
// (SIN-121).
func TestProxyPyPI_YankedStateSurvivesTheProxy(t *testing.T) {
	files := map[string][]byte{
		"demo_package-1.0.0-py3-none-any.whl": []byte("wheel-1.0.0"),
		"demo_package-1.1.0-py3-none-any.whl": []byte("wheel-1.1.0"),
		"demo_package-1.2.0-py3-none-any.whl": []byte("wheel-1.2.0"),
	}
	yanked := map[string]any{
		"demo_package-1.0.0-py3-none-any.whl": "leaks a token",
		"demo_package-1.1.0-py3-none-any.whl": true,
		"demo_package-1.2.0-py3-none-any.whl": false,
	}

	env := newEnv(t, func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if body, ok := files[name]; ok {
			_, _ = w.Write(body)
			return
		}
		if !strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/"), "/demo-package") {
			http.NotFound(w, r)
			return
		}
		var list []map[string]any
		for filename, body := range files {
			list = append(list, map[string]any{
				"filename": filename,
				"url":      "/files/" + filename,
				"hashes":   map[string]string{"sha256": shaHex(body)},
				"size":     len(body),
				"yanked":   yanked[filename],
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "demo-package", "files": list})
	})
	env.createJSON(t, "/api/v1/repositories", map[string]any{
		"name": "proxy/pypi-yank", "type": "proxy", "protocol": "pypi",
		"upstream_url": env.upstream.URL + "/simple", "ttl_seconds": 3600, "negative_ttl_seconds": 300,
	})

	index := func(t *testing.T) (jsonYanked map[string]any, html string) {
		t.Helper()
		js := env.do(t, http.MethodGet, "/pypi/proxy/pypi-yank/simple/demo-package/", nil, "application/vnd.pypi.simple.v1+json")
		if js.Code != http.StatusOK {
			t.Fatalf("JSON index: %d %s", js.Code, js.Body.String())
		}
		var doc struct {
			Files []struct {
				Filename string `json:"filename"`
				Yanked   any    `json:"yanked"`
			} `json:"files"`
		}
		if err := json.Unmarshal(js.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decoding index: %v\n%s", err, js.Body.String())
		}
		jsonYanked = map[string]any{}
		for _, f := range doc.Files {
			jsonYanked[f.Filename] = f.Yanked
		}
		h := env.do(t, http.MethodGet, "/pypi/proxy/pypi-yank/simple/demo-package/", nil, "text/html")
		if h.Code != http.StatusOK {
			t.Fatalf("HTML index: %d %s", h.Code, h.Body.String())
		}
		return jsonYanked, h.Body.String()
	}
	check := func(t *testing.T, stage string) {
		t.Helper()
		got, html := index(t)
		for filename, want := range yanked {
			if got[filename] != want {
				t.Errorf("%s: JSON yanked of %s = %#v, want %#v", stage, filename, got[filename], want)
			}
		}
		for _, want := range []string{
			`demo_package-1.0.0-py3-none-any.whl</a>`,
			`data-yanked="leaks a token"`,
			`data-yanked=""`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("%s: HTML index lacks %s:\n%s", stage, want, html)
			}
		}
		if n := strings.Count(html, "data-yanked"); n != 2 {
			t.Errorf("%s: HTML index has %d data-yanked attributes, want 2 (1.2.0 is not yanked):\n%s", stage, n, html)
		}
	}

	check(t, "before any file is cached")

	for filename, body := range files {
		dl := env.do(t, http.MethodGet, "/pypi/proxy/pypi-yank/packages/demo-package/"+filename, nil, "")
		if dl.Code != http.StatusOK || !bytes.Equal(dl.Body.Bytes(), body) {
			t.Fatalf("download of %s = %d, want its bytes", filename, dl.Code)
		}
	}

	check(t, "after every file is cached")
}
