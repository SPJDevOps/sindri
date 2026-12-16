package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spj/sindri/internal/api"
	"github.com/spj/sindri/internal/config"
)

// The client commands (apply, diff, config check, config show) are what the
// Windows build is for, and CI runs these tests on windows-latest. They need
// no database, no shell, and no path with a fixed separator: the server is an
// httptest server and the manifests are the repository's testdata.

var (
	clientSindriYAML = filepath.Join("..", "..", "testdata", "config", "sindri.yaml")
	clientManifests  = filepath.Join("..", "..", "testdata", "manifests")
)

// seenRequest is what a stub server received.
type seenRequest struct {
	Method, Path, Query, Authorization, ContentType string
	Body                                            []byte
}

// stubServer answers every request with the given status and body, and
// records what it was sent.
type stubServer struct {
	*httptest.Server
	mu   sync.Mutex
	seen []seenRequest
}

func newStubServer(t *testing.T, status int, body string) *stubServer {
	t.Helper()
	s := &stubServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, seenRequest{
			Method:        r.Method,
			Path:          r.URL.Path,
			Query:         r.URL.RawQuery,
			Authorization: r.Header.Get("Authorization"),
			ContentType:   r.Header.Get("Content-Type"),
			Body:          raw,
		})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

// only returns the one request the server saw.
func (s *stubServer) only(t *testing.T) seenRequest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(s.seen))
	}
	return s.seen[0]
}

// runClient runs one sindri command in process.
func runClient(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}

func TestClient_ApplySendsTheManifestsAndTheBearerToken(t *testing.T) {
	t.Setenv("SINDRI_TOKEN", "client-test-token")
	srv := newStubServer(t, http.StatusOK, `{"repositories":{"created":["docker"],"unchanged":["pypi"]}}`)

	stdout, _, err := runClient(t, "apply", "-f", clientManifests, "--server", srv.URL)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	got := srv.only(t)
	if got.Method != http.MethodPost || got.Path != "/api/v1/config/apply" {
		t.Errorf("request = %s %s, want POST /api/v1/config/apply", got.Method, got.Path)
	}
	if got.Query != "" {
		t.Errorf("query = %q, want none without --prune", got.Query)
	}
	if got.Authorization != "Bearer client-test-token" {
		t.Errorf("Authorization = %q, want the bearer token from SINDRI_TOKEN", got.Authorization)
	}
	if got.ContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got.ContentType)
	}
	want, err := config.LoadManifests(clientManifests)
	if err != nil {
		t.Fatal(err)
	}
	wantBody, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Body, wantBody) {
		t.Errorf("the body is not the loaded manifests:\n got %.200s\nwant %.200s", got.Body, wantBody)
	}
	if !strings.Contains(stdout, "created") || !strings.Contains(stdout, "docker") {
		t.Errorf("apply printed %q, want it to report the created repository", stdout)
	}
}

func TestClient_ApplyWithoutATokenSendsNoAuthorization(t *testing.T) {
	t.Setenv("SINDRI_TOKEN", "")
	srv := newStubServer(t, http.StatusOK, `{"repositories":{"unchanged":["docker"]}}`)

	if _, _, err := runClient(t, "apply", "-f", clientManifests, "--server", srv.URL); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := srv.only(t).Authorization; got != "" {
		t.Errorf("Authorization = %q, want none", got)
	}
}

func TestClient_PruneAddsTheQuery(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantQuery string
	}{
		{name: "WithPrune", args: []string{"--prune"}, wantQuery: "prune=true"},
		{name: "WithoutPrune", wantQuery: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newStubServer(t, http.StatusOK, `{"repositories":{}}`)
			args := append([]string{"apply", "-f", clientManifests, "--server", srv.URL}, tc.args...)
			if _, _, err := runClient(t, args...); err != nil {
				t.Fatalf("apply: %v", err)
			}
			if got := srv.only(t).Query; got != tc.wantQuery {
				t.Errorf("query = %q, want %q", got, tc.wantQuery)
			}
		})
	}
}

func TestClient_DiffExitsWithErrDriftWhenTheServerDiffers(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantDrift bool
	}{
		{name: "CreatedIsDrift", body: `{"repositories":{"created":["docker"]}}`, wantDrift: true},
		{name: "OrphanedIsDrift", body: `{"repositories":{"orphaned":["old"]}}`, wantDrift: true},
		{name: "NothingToDoIsNotDrift", body: `{"repositories":{"unchanged":["docker"]}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newStubServer(t, http.StatusOK, tc.body)

			stdout, _, err := runClient(t, "diff", "-f", clientManifests, "--server", srv.URL)

			if got := srv.only(t); got.Path != "/api/v1/config/diff" || got.Query != "" {
				t.Errorf("request = %s?%s, want /api/v1/config/diff with no query", got.Path, got.Query)
			}
			if tc.wantDrift != errors.Is(err, errDrift) {
				t.Fatalf("diff err = %v, want errDrift = %v", err, tc.wantDrift)
			}
			if !tc.wantDrift && err != nil {
				t.Fatalf("diff: %v", err)
			}
			if stdout == "" {
				t.Error("diff printed nothing")
			}
		})
	}
}

func TestClient_AServerRefusalIsReported(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{
			name:    "ErrorBodyNamesCodeAndMessage",
			status:  http.StatusForbidden,
			body:    `{"code":"FORBIDDEN","message":"admin role required"}`,
			wantErr: "FORBIDDEN: admin role required",
		},
		{
			name:    "ABodyThatIsNotTheErrorModelNamesTheStatus",
			status:  http.StatusBadGateway,
			body:    `<html>bad gateway</html>`,
			wantErr: "server answered 502",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newStubServer(t, tc.status, tc.body)

			_, _, err := runClient(t, "apply", "-f", clientManifests, "--server", srv.URL)

			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("apply err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestClient_ServerValidationDetailsAreReportedAsConfigErrors(t *testing.T) {
	body, err := json.Marshal(api.ErrorBody{
		Code:    "INVALID_CONFIG",
		Message: "the configuration is invalid",
		Details: []*config.FieldError{{File: "m.yaml", Line: 3, Field: "spec.type", Msg: "is not a repository type"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := newStubServer(t, http.StatusBadRequest, string(body))

	_, stderr, err := runClient(t, "apply", "-f", clientManifests, "--server", srv.URL)

	if !errors.Is(err, errReported) {
		t.Fatalf("apply err = %v, want a reported configuration problem", err)
	}
	if !strings.Contains(stderr, "spec.type") {
		t.Errorf("stderr = %q, want it to name the field", stderr)
	}
}

func TestClient_AnUnreachableServerNamesIt(t *testing.T) {
	srv := newStubServer(t, http.StatusOK, `{}`)
	url := srv.URL
	srv.Close()

	_, _, err := runClient(t, "diff", "-f", clientManifests, "--server", url)

	if err == nil || !strings.Contains(err.Error(), "contacting "+url) {
		t.Fatalf("diff err = %v, want it to name %s", err, url)
	}
}

func TestClient_ConfigCheckAcceptsTheTestdata(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "ServerConfiguration", path: clientSindriYAML},
		{name: "ManifestDirectory", path: clientManifests},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runClient(t, "config", "check", "-f", tc.path)
			if err != nil {
				t.Fatalf("config check: %v\n%s", err, stderr)
			}
			if !strings.Contains(stdout, ": ok (") {
				t.Errorf("config check printed %q, want an ok line", stdout)
			}
		})
	}
}

func TestClient_ConfigCheckReportsAMistake(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sindri.yaml")
	if err := os.WriteFile(file, []byte("listen: :8080\nstorag: ./data\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, stderr, err := runClient(t, "config", "check", "-f", file)

	if !errors.Is(err, errReported) {
		t.Fatalf("config check err = %v, want a reported problem", err)
	}
	if !strings.Contains(stderr, "storag") {
		t.Errorf("stderr = %q, want it to name the field", stderr)
	}
}

func TestClient_ConfigShowRedactsSecrets(t *testing.T) {
	// testdata/config/sindri.yaml reads the static token from SINDRI_TOKEN.
	const secret = "client-test-secret-token"
	t.Setenv("SINDRI_TOKEN", secret)

	stdout, stderr, err := runClient(t, "config", "show", "-f", clientSindriYAML)
	if err != nil {
		t.Fatalf("config show: %v\n%s", err, stderr)
	}

	if !strings.Contains(stdout, "listen:") || !strings.Contains(stdout, "storage:") {
		t.Errorf("config show printed %q, want the loaded configuration", stdout)
	}
	if strings.Contains(stdout, secret) {
		t.Errorf("config show printed the token:\n%s", stdout)
	}
	if !strings.Contains(stdout, "<redacted>") {
		t.Errorf("config show printed no redaction marker:\n%s", stdout)
	}
}

func TestClient_ConfigShowExpandedPrintsTheLongForm(t *testing.T) {
	stdout, stderr, err := runClient(t, "config", "show", "--expanded", "-f", clientManifests)
	if err != nil {
		t.Fatalf("config show --expanded: %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "kind: Lifecycle") {
		t.Errorf("config show --expanded printed %.300q, want long-form manifests", stdout)
	}
}
