//go:build integration

package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A repository in a team namespace is called team/py, and its slash has to
// arrive as %2F to stay inside one path segment. Every route below
// /repositories/{repo} must find it, and must authorize the decoded name
// (SIN-159). The steps run in order, because later ones need what earlier ones
// made. A route that this list leaves out fails the test.
func TestAPI_EveryRepositoryRouteTakesANamespacedName(t *testing.T) {
	e := newRouteEnv(t)
	for _, body := range []string{
		`{"name":"team/py","protocol":"pypi","read":["team:a"],"write":["team:a"]}`,
		`{"name":"team/empty","protocol":"oci","read":["team:a"],"write":["team:a"]}`,
		`{"name":"team/hf","protocol":"huggingface","read":["team:a"],"write":["team:a"]}`,
		`{"name":"team/hub","type":"proxy","protocol":"oci","upstream_url":"https://registry.example.com","read":["team:a"]}`,
	} {
		if status, got := e.do(t, "admin", http.MethodPost, "/repositories", body); status != http.StatusCreated {
			t.Fatalf("creating %s: %d %s", body, status, got)
		}
	}
	// A commit to team/hf takes the whole upload protocol; the package alone is
	// enough for the route to find something to remove.
	if _, err := e.database.Pool().Exec(t.Context(), `
		INSERT INTO packages (repo_id, normalized_name, display_name)
		SELECT id, 'models/acme/x', 'models/acme/x' FROM repositories WHERE name = 'team/hf'`); err != nil {
		t.Fatalf("seeding a Hugging Face package: %v", err)
	}

	const (
		version = "/repositories/team%2Fpy/packages/demo/versions/1.0%2Blocal"
		file    = version + "/files/demo-1.0%2Blocal.tar.gz"
		yank    = "/repositories/team%2Fpy/pypi/demo/1.0%2Blocal/yank"
	)
	digest := "sha256%3A" + strings.Repeat("a", 64)

	steps := []struct {
		route, path, body string
		refused           string // who must be refused, and how
		refusal           int
		allowed           string
		want              int
		contains          string
	}{
		{"GET /repositories/{name}", "/repositories/team%2Fpy", "", "bob", 404, "alice", 200, `"name":"team/py"`},
		{"PUT /repositories/{repo}/packages/{name}/versions/{version}/files/{filename}", file, "sdist", "bob", 404, "alice", 201, `"demo-1.0+local.tar.gz"`},
		{"GET /repositories/{repo}/packages/{name}/versions/{version}/files/{filename}", file, "", "bob", 404, "alice", 200, "sdist"},
		{"GET /repositories/{repo}/packages", "/repositories/team%2Fpy/packages", "", "bob", 404, "alice", 200, `"demo"`},
		{"GET /repositories/{repo}/packages/{name}/versions", "/repositories/team%2Fpy/packages/demo/versions", "", "bob", 404, "alice", 200, `"1.0+local"`},
		{"POST /repositories/{repo}/pypi/{name}/{version}/yank", yank, `{"reason":"test"}`, "bob", 404, "alice", 204, ""},
		{"DELETE /repositories/{repo}/pypi/{name}/{version}/yank", yank, "", "bob", 404, "alice", 204, ""},
		{"DELETE /repositories/{repo}/packages/{name}/versions/{version}/files/{filename}", file, "", "bob", 404, "alice", 204, ""},
		{"DELETE /repositories/{repo}/claims/{name}", "/repositories/team%2Fpy/claims/demo", "", "alice", 403, "admin", 200, `"demo"`},
		{"DELETE /repositories/{repo}/huggingface/{name}", "/repositories/team%2Fhf/huggingface/models%2Facme%2Fx", "", "alice", 403, "admin", 200, `"models/acme/x"`},
		{"PUT /repositories/{repo}/blocked/{digest}", "/repositories/team%2Fhub/blocked/" + digest, `{"reason":"test"}`, "alice", 403, "admin", 200, `"digest":"sha256:aaaa`},
		{"GET /repositories/{repo}/blocked", "/repositories/team%2Fhub/blocked", "", "alice", 403, "admin", 200, `"digest":"sha256:aaaa`},
		{"DELETE /repositories/{repo}/blocked/{digest}", "/repositories/team%2Fhub/blocked/" + digest, "", "alice", 403, "admin", 204, ""},
		{"DELETE /repositories/{name}", "/repositories/team%2Fempty", "", "alice", 403, "admin", 204, ""},
	}
	covered := map[string]bool{}
	for _, s := range steps {
		covered[s.route] = true
		method, _, _ := strings.Cut(s.route, " ")
		rctx := chi.NewRouteContext()
		if !e.routes.Match(rctx, method, s.path) || method+" "+rctx.RoutePattern() != s.route {
			t.Errorf("%s: path %s routes to %q", s.route, s.path, rctx.RoutePattern())
			continue
		}
		if status, body := e.do(t, s.refused, method, s.path, s.body); status != s.refusal {
			t.Errorf("%s as %s: %d, want %d:\n%s", s.route, s.refused, status, s.refusal, body)
		}
		status, body := e.do(t, s.allowed, method, s.path, s.body)
		if status != s.want || !strings.Contains(body, s.contains) {
			t.Errorf("%s as %s: %d, want %d and %q:\n%s", s.route, s.allowed, status, s.want, s.contains, body)
		}
	}
	if err := chi.Walk(e.routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/repositories/{") && !covered[method+" "+route] {
			t.Errorf("route %s %s has no step with a namespaced name; add one", method, route)
		}
		return nil
	}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
}

// Decoding the last segments of a publish must not let a client store a file or
// a version under a name with a slash in it: index pages and clients treat both
// as one path segment.
func TestAPI_PublishRefusesASlashInVersionOrFilename(t *testing.T) {
	e := newRouteEnv(t)
	for name, path := range map[string]string{
		"filename": "/repositories/repo-a/packages/demo/versions/1.0/files/..%2Fevil.txt",
		"version":  "/repositories/repo-a/packages/demo/versions/..%2F1.0/files/evil.txt",
	} {
		t.Run(name, func(t *testing.T) {
			status, body := e.do(t, "alice", http.MethodPut, path, "x")
			if status != http.StatusBadRequest || !strings.Contains(body, "INVALID_ARGUMENT") {
				t.Fatalf("PUT %s: %d %s, want 400 INVALID_ARGUMENT", path, status, body)
			}
		})
	}
}
