//go:build integration

package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// yankEnv is a hosted PyPI repository whose writers are team:a and whose
// readers also include team:b, plus a PyPI proxy and an OCI repository.
func yankEnv(t *testing.T) *auditEnv {
	t.Helper()
	e := newAuditEnv(t)
	if _, err := e.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "py-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolPyPI,
		Access: model.Access{Read: []string{"team:a", "team:b"}, Write: []string{"team:a"}},
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	for _, f := range []struct{ version, filename string }{
		{"1.0", "demo_pkg-1.0.tar.gz"},
		{"1.0", "demo_pkg-1.0-py3-none-any.whl"},
		{"2.0", "demo_pkg-2.0.tar.gz"},
	} {
		if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
			Repo: "py-hosted", Package: "Demo.Pkg", Version: f.version, Filename: f.filename,
			Body: strings.NewReader(f.filename), Size: int64(len(f.filename)),
		}); err != nil {
			t.Fatalf("Publish %s: %v", f.filename, err)
		}
	}
	if _, err := e.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "oci-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI,
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	return e
}

func (e *auditEnv) doBody(t *testing.T, token, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func yankedFiles(t *testing.T, e *auditEnv) map[string]string {
	t.Helper()
	files, err := e.reg.ListPackageFiles(t.Context(), "py-hosted", "demo-pkg")
	if err != nil {
		t.Fatalf("ListPackageFiles: %v", err)
	}
	out := map[string]string{}
	for _, f := range files {
		if f.Yanked {
			out[f.Filename] = f.YankReason
		}
	}
	return out
}

func TestAPI_YankMarksEveryFileOfTheVersionAndUnyankClearsIt(t *testing.T) {
	e := yankEnv(t)
	const path = "/api/v1/repositories/py-hosted/pypi/Demo_Pkg/1.0/yank"

	if status, body := e.doBody(t, "alice", http.MethodPost, path, `{"reason":"leaks a token"}`); status != http.StatusNoContent {
		t.Fatalf("yank = %d %s, want 204", status, body)
	}
	got := yankedFiles(t, e)
	want := map[string]string{"demo_pkg-1.0.tar.gz": "leaks a token", "demo_pkg-1.0-py3-none-any.whl": "leaks a token"}
	if len(got) != len(want) || got["demo_pkg-1.0.tar.gz"] != "leaks a token" || got["demo_pkg-1.0-py3-none-any.whl"] != "leaks a token" {
		t.Fatalf("yanked files = %v, want %v (and not version 2.0)", got, want)
	}

	// Yanking again, with no body, replaces the reason rather than failing.
	if status, body := e.do(t, "alice", http.MethodPost, path); status != http.StatusNoContent {
		t.Fatalf("second yank = %d %s, want 204", status, body)
	}
	if got := yankedFiles(t, e); got["demo_pkg-1.0.tar.gz"] != "" || len(got) != 2 {
		t.Fatalf("yanked files after a bodiless yank = %v, want both with no reason", got)
	}

	if status, body := e.do(t, "alice", http.MethodDelete, path); status != http.StatusNoContent {
		t.Fatalf("unyank = %d %s, want 204", status, body)
	}
	if got := yankedFiles(t, e); len(got) != 0 {
		t.Fatalf("yanked files after unyank = %v, want none", got)
	}
}

func TestAPI_YankAuthorizesAsPublish(t *testing.T) {
	cases := []struct {
		name       string
		token      string
		method     string
		wantStatus int
	}{
		{name: "publisher may yank", token: "alice", method: http.MethodPost, wantStatus: http.StatusNoContent},
		{name: "admin may yank", token: "admin", method: http.MethodPost, wantStatus: http.StatusNoContent},
		{name: "reader is refused a yank", token: "bob", method: http.MethodPost, wantStatus: http.StatusForbidden},
		{name: "reader is refused an unyank", token: "bob", method: http.MethodDelete, wantStatus: http.StatusForbidden},
		{name: "a caller who cannot read the repository gets not found", token: "tok-a", method: http.MethodPost, wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := yankEnv(t)
			status, body := e.do(t, tc.token, tc.method, "/api/v1/repositories/py-hosted/pypi/demo-pkg/2.0/yank")
			if status != tc.wantStatus {
				t.Fatalf("%s as %s = %d %s, want %d", tc.method, tc.token, status, body, tc.wantStatus)
			}
			if tc.wantStatus != http.StatusNoContent {
				if got := yankedFiles(t, e); len(got) != 0 {
					t.Fatalf("a refused caller changed state: %v", got)
				}
			}
		})
	}
}

func TestAPI_YankIsNotFoundForWhatCannotBeYanked(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{name: "unknown version", path: "/api/v1/repositories/py-hosted/pypi/demo-pkg/9.9/yank"},
		{name: "unknown package", path: "/api/v1/repositories/py-hosted/pypi/nope/1.0/yank"},
		{name: "unknown repository", path: "/api/v1/repositories/nope/pypi/demo-pkg/1.0/yank"},
		{name: "repository is not PyPI", path: "/api/v1/repositories/oci-hosted/pypi/demo-pkg/1.0/yank"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := yankEnv(t)
			for _, method := range []string{http.MethodPost, http.MethodDelete} {
				if status, body := e.do(t, "admin", method, tc.path); status != http.StatusNotFound {
					t.Fatalf("%s %s = %d %s, want 404", method, tc.path, status, body)
				}
			}
		})
	}
}

func TestAPI_YankRefusesAnOverlongReason(t *testing.T) {
	e := yankEnv(t)
	status, _ := e.doBody(t, "alice", http.MethodPost, "/api/v1/repositories/py-hosted/pypi/demo-pkg/1.0/yank",
		`{"reason":"`+strings.Repeat("x", 2000)+`"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("overlong reason = %d, want 400", status)
	}
}

func TestAPI_YankRefusesReasonsATerminalWouldObey(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "escape sequence", body: `{"reason":"x\u001b[2Jy"}`},
		{name: "newline", body: `{"reason":"a\nb"}`},
		{name: "tab", body: `{"reason":"a\tb"}`},
		{name: "NUL", body: `{"reason":"a\u0000b"}`},
		{name: "DEL", body: `{"reason":"a\u007fb"}`},
		{name: "C1 control", body: `{"reason":"a\u009bb"}`},
		{name: "invalid UTF-8", body: "{\"reason\":\"a\xffb\"}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := yankEnv(t)
			status, body := e.doBody(t, "alice", http.MethodPost, "/api/v1/repositories/py-hosted/pypi/demo-pkg/2.0/yank", tc.body)
			if status != http.StatusBadRequest || !strings.Contains(body, "INVALID_ARGUMENT") {
				t.Fatalf("yank = %d %s, want 400 INVALID_ARGUMENT", status, body)
			}
			if got := yankedFiles(t, e); len(got) != 0 {
				t.Fatalf("a refused reason changed state: %v", got)
			}
		})
	}
}
