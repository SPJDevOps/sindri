//go:build integration

package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/spj/sindri/internal/api"
	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/reconcile"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/server"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/testsupport"
)

// The client promise in docs/gitops.md: a server accepts the requests of a
// client one minor release older. testdata/compat/v1.13/request.json is the
// body the v1.13.1 `sindri apply` really sent for the manifests next to it.
//
// To regenerate it, or to add testdata/compat/v1.N for a new release:
//
//  1. git worktree add --detach /tmp/sindri-v1.N v1.N.0, then build the client
//     there: go build -o /tmp/sindri-v1.N/sindri ./cmd/sindri
//  2. Start any HTTP server that writes the body of POST /api/v1/config/apply
//     to a file and answers 200 with {}.
//  3. In the checkout, run the old binary on the manifests directory:
//     SINDRI_TOKEN=x /tmp/sindri-v1.N/sindri apply -f testdata/compat/v1.N/manifests --server http://127.0.0.1:PORT
//  4. Write the captured body, indented with `python3 -m json.tool`, to
//     testdata/compat/v1.N/request.json.
//
// At each minor release, add the new directory and keep only the two newest, so
// the test checks the release before the one being cut. Point `compatRequests`
// at them. The manifests directory is kept so the capture can be repeated.
var compatRequests = []struct {
	name string
	file string
}{
	{name: "V1_13Client", file: filepath.Join("..", "..", "testdata", "compat", "v1.13", "request.json")},
}

func newCompatHandler(t *testing.T) http.Handler {
	t.Helper()
	database := testsupport.MigratedDB(t)
	blobs := memstore.New()
	casStore := cas.New(blobs, cas.WithReserver(db.NewBlobReserver(database, "memory")))
	reg := registry.New(database, casStore, "memory")
	// The credentials the fixture manifests name.
	known := map[string]model.CredentialKind{"mirror": model.CredentialBasic, "hf-read": model.CredentialToken}
	handler := api.Handler(api.Options{
		Registry:    reg,
		Lifecycle:   lifecycle.New(database),
		Evidence:    evidence.New(database, casStore, "memory"),
		Auth:        testPrincipals,
		RequestID:   server.RequestIDFromContext,
		Credentials: func() map[string]model.CredentialKind { return known },
		Reconciler:  reconcile.New(database, reg, func() map[string]model.CredentialKind { return known }),
	})
	srv, err := server.New(server.Options{
		Address:  "127.0.0.1:0",
		Database: database,
		Blobs:    blobs,
		API:      handler,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv.Handler()
}

func postConfig(t *testing.T, h http.Handler, action string, body []byte) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/config/"+action, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestConfigApply_AcceptsTheRequestOfTheOlderMinorClient(t *testing.T) {
	for _, tc := range compatRequests {
		t.Run(tc.name, func(t *testing.T) {
			body, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			h := newCompatHandler(t)

			status, out := postConfig(t, h, "diff", body)
			if status != http.StatusOK {
				t.Fatalf("POST /config/diff: %d, want 200:\n%s", status, out)
			}
			var res reconcile.Result
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("diff answer is not a result: %v\n%s", err, out)
			}
			if !res.Drift() {
				t.Errorf("diff against an empty server reports no drift:\n%s", out)
			}

			if status, out = postConfig(t, h, "apply", body); status != http.StatusOK {
				t.Fatalf("POST /config/apply: %d, want 200:\n%s", status, out)
			}
			// What the client sent is now what the server holds: a second
			// diff finds nothing to change.
			status, out = postConfig(t, h, "diff", body)
			if status != http.StatusOK {
				t.Fatalf("POST /config/diff after apply: %d:\n%s", status, out)
			}
			var after reconcile.Result
			if err := json.Unmarshal([]byte(out), &after); err != nil {
				t.Fatal(err)
			}
			if after.Drift() {
				t.Errorf("drift remains after apply:\n%s", out)
			}
		})
	}
}

// The other half of the promise: a newer client is not guaranteed to work,
// because the server refuses a field it does not know.
func TestConfigApply_RefusesFieldsItDoesNotKnow(t *testing.T) {
	h := newCompatHandler(t)
	status, out := postConfig(t, h, "diff", []byte(`{"repositories":[],"fromTheFuture":true}`))
	if status != http.StatusBadRequest {
		t.Fatalf("a request with an unknown field: %d, want 400:\n%s", status, out)
	}
}
