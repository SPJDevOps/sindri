//go:build integration

package pypi_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pipWheel is a wheel pip will install: unlike buildWheel it carries WHEEL and
// RECORD, which pip requires and the index tests do not.
func pipWheel(t *testing.T, name, version string) []byte {
	t.Helper()
	pkg := strings.ReplaceAll(name, "-", "_")
	distInfo := pkg + "-" + version + ".dist-info/"
	entries := []struct{ path, body string }{
		{pkg + "/__init__.py", "__version__ = \"" + version + "\"\n"},
		{distInfo + "METADATA", "Metadata-Version: 2.1\nName: " + name + "\nVersion: " + version + "\nRequires-Python: >=3.8\n"},
		{distInfo + "WHEEL", "Wheel-Version: 1.0\nGenerator: sindri-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n"},
	}
	record := ""
	for _, e := range entries {
		record += e.path + ",,\n"
	}
	record += distInfo + "RECORD,,\n"
	entries = append(entries, struct{ path, body string }{distInfo + "RECORD", record})

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.path)
		if err != nil {
			t.Fatalf("Create %s: %v", e.path, err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatalf("Write %s: %v", e.path, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return buf.Bytes()
}

func uploadWheel(t *testing.T, h http.Handler, repo, name, version string) {
	t.Helper()
	wheel := pipWheel(t, name, version)
	sum := sha256.Sum256(wheel)
	res := multipartUpload(t, h, "/pypi/"+repo+"/upload", map[string]string{
		":action": "file_upload", "name": name, "version": version, "sha256_digest": hex.EncodeToString(sum[:]),
	}, strings.ReplaceAll(name, "-", "_")+"-"+version+"-py3-none-any.whl", wheel)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload %s %s: %d %s", name, version, res.StatusCode, res.Body)
	}
}

func yank(t *testing.T, h http.Handler, method, repo, name, version, body string) {
	t.Helper()
	res := mustDo(t, h, method, "/api/v1/repositories/"+repo+"/pypi/"+name+"/"+version+"/yank", []byte(body), "application/json", "")
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("%s yank of %s %s: %d %s", method, name, version, res.StatusCode, res.Body)
	}
}

func TestPyPI_YankedFilesAreMarkedInBothSimpleSerializations(t *testing.T) {
	h := newTestHandler(t)
	createRepo(t, h, "internal", "pypi")
	uploadWheel(t, h, "internal", "demo-package", "1.0.0")
	uploadWheel(t, h, "internal", "demo-package", "2.0.0")

	index := func() (jsonYanked map[string]any, html string) {
		js := mustDo(t, h, http.MethodGet, "/pypi/internal/simple/demo-package/", nil, "", "application/vnd.pypi.simple.v1+json")
		var doc struct {
			Files []struct {
				Filename string `json:"filename"`
				Yanked   any    `json:"yanked"`
			} `json:"files"`
		}
		if err := json.Unmarshal([]byte(js.Body), &doc); err != nil {
			t.Fatalf("decoding index: %v\n%s", err, js.Body)
		}
		jsonYanked = map[string]any{}
		for _, f := range doc.Files {
			jsonYanked[f.Filename] = f.Yanked
		}
		return jsonYanked, mustDo(t, h, http.MethodGet, "/pypi/internal/simple/demo-package/", nil, "", "").Body
	}
	const v1, v2 = "demo_package-1.0.0-py3-none-any.whl", "demo_package-2.0.0-py3-none-any.whl"

	got, html := index()
	if got[v1] != false || got[v2] != false || strings.Contains(html, "data-yanked") {
		t.Fatalf("before a yank: JSON %v, HTML %s; want nothing yanked", got, html)
	}

	yank(t, h, http.MethodPost, "internal", "demo-package", "2.0.0", `{"reason":"breaks <everything> \"badly\""}`)
	got, html = index()
	if got[v1] != false || got[v2] != `breaks <everything> "badly"` {
		t.Fatalf("after a yank with a reason: JSON %v", got)
	}
	if want := `data-yanked="breaks &lt;everything&gt; &#34;badly&#34;"`; !strings.Contains(html, want) || strings.Count(html, "data-yanked") != 1 {
		t.Fatalf("HTML lacks exactly one %s:\n%s", want, html)
	}

	yank(t, h, http.MethodPost, "internal", "demo-package", "2.0.0", ``)
	got, html = index()
	if got[v2] != true || !strings.Contains(html, `data-yanked=""`) {
		t.Fatalf("after a yank with no reason: JSON %v, HTML %s; want true and an empty data-yanked", got, html)
	}

	// Yanking keeps the bytes: the file is still downloadable, so a pin works.
	if dl := mustDo(t, h, http.MethodGet, "/pypi/internal/packages/demo-package/"+v2, nil, "", ""); dl.StatusCode != http.StatusOK {
		t.Fatalf("download of a yanked file: %d", dl.StatusCode)
	}

	yank(t, h, http.MethodDelete, "internal", "demo-package", "2.0.0", ``)
	got, html = index()
	if got[v2] != false || strings.Contains(html, "data-yanked") {
		t.Fatalf("after an un-yank: JSON %v, HTML %s; want nothing yanked", got, html)
	}
}

// TestPyPI_PipSkipsAYankedVersionUnlessPinned runs real pip against a real
// listener, which is the only proof that the index means to pip what PEP 592
// says it means. It needs python3 with pip and skips without them.
func TestPyPI_PipSkipsAYankedVersionUnlessPinned(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed; this test runs real pip against Sindri")
	}
	if out, err := exec.CommandContext(t.Context(), python, "-m", "pip", "--version").CombinedOutput(); err != nil {
		t.Skipf("python3 has no pip (%v: %s); this test runs real pip against Sindri", err, out)
	}

	h := newTestHandler(t)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	createRepo(t, h, "internal", "pypi")
	uploadWheel(t, h, "internal", "demo-package", "1.0.0")
	uploadWheel(t, h, "internal", "demo-package", "2.0.0")
	yank(t, h, http.MethodPost, "internal", "demo-package", "2.0.0", `{"reason":"2.0.0 leaks a token"}`)

	host := strings.TrimPrefix(srv.URL, "http://")
	indexURL := "http://token:" + testToken + "@" + host + "/pypi/internal/simple/"
	pageURL := indexURL + "demo-package/"

	// pip reads the JSON serialization from --index-url and the HTML one from
	// --find-links, so the two cases prove both.
	sources := map[string][]string{
		"JSON index":      {"--index-url", indexURL},
		"HTML find-links": {"--no-index", "--find-links", pageURL},
	}
	for name, source := range sources {
		pip := func(t *testing.T, target string, req string) (installed, output string) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			args := append([]string{"-m", "pip", "install", "--no-deps", "--disable-pip-version-check", "--no-cache-dir",
				"--target", target}, source...)
			cmd := exec.CommandContext(ctx, python, append(args, req)...)
			cmd.Env = append(os.Environ(), "PIP_CONFIG_FILE=/dev/null", "PIP_REQUIRE_VIRTUALENV=0")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("pip install %s: %v\n%s", req, err, out)
			}
			matches, _ := filepath.Glob(filepath.Join(target, "demo_package-*.dist-info"))
			if len(matches) != 1 {
				t.Fatalf("pip install %s left %v in %s\n%s", req, matches, target, out)
			}
			return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(matches[0]), "demo_package-"), ".dist-info"), string(out)
		}

		t.Run(name+"/an unpinned install skips the yanked version", func(t *testing.T) {
			if got, out := pip(t, t.TempDir(), "demo-package"); got != "1.0.0" {
				t.Fatalf("pip installed %s, want 1.0.0, the newest version that is not yanked:\n%s", got, out)
			}
		})
		t.Run(name+"/an exact pin still installs it, with pip's warning", func(t *testing.T) {
			got, out := pip(t, t.TempDir(), "demo-package==2.0.0")
			if got != "2.0.0" {
				t.Fatalf("pip installed %s, want the pinned 2.0.0:\n%s", got, out)
			}
			if !strings.Contains(out, "yanked") || !strings.Contains(out, "2.0.0 leaks a token") {
				t.Fatalf("pip's output should warn that the version is yanked, with the reason:\n%s", out)
			}
		})
	}

	yank(t, h, http.MethodDelete, "internal", "demo-package", "2.0.0", ``)
	t.Run("after an un-yank an unpinned install takes the newest version", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), python, "-m", "pip", "install", "--no-deps", "--disable-pip-version-check",
			"--no-cache-dir", "--target", t.TempDir(), "--index-url", indexURL, "demo-package")
		cmd.Env = append(os.Environ(), "PIP_CONFIG_FILE=/dev/null")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "Successfully installed demo-package-2.0.0") {
			t.Fatalf("pip install after un-yank: %v\n%s", err, out)
		}
	})
}
