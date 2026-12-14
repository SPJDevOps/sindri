package admission

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInClusterNamespaces_ReadsLabelsWithTheServiceAccount(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/api/v1/namespaces/shop":
			_, _ = w.Write([]byte(`{"kind":"Namespace","metadata":{"name":"shop","labels":{"sindri.dev/environment":"prod"}}}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokenPath, []byte("sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caPath, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := x509.ParseCertificate(srv.Certificate().Raw); err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "https://")

	ns, err := NewInClusterNamespaces(tokenPath, caPath, host)
	if err != nil {
		t.Fatal(err)
	}
	labels, err := ns.Labels(t.Context(), "shop")
	if err != nil {
		t.Fatalf("Labels: %v", err)
	}
	if labels["sindri.dev/environment"] != "prod" {
		t.Errorf("labels = %v", labels)
	}
	if gotPath != "/api/v1/namespaces/shop" || gotAuth != "Bearer sa-token" {
		t.Errorf("request = %q with %q", gotPath, gotAuth)
	}

	if _, err := ns.Labels(t.Context(), "locked"); err == nil {
		t.Error("a 403 must be an error, not an empty label set")
	}
	if _, err := ns.Labels(t.Context(), "../etc"); err == nil {
		t.Error("a path-shaped namespace must be refused")
	}
}

func TestNewInClusterNamespaces_RejectsAnUnusableSetup(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(bad, []byte("not pem"), 0o600)
	tests := []struct{ name, ca, host string }{
		{"MissingCA", filepath.Join(dir, "none"), "k8s:443"},
		{"GarbageCA", bad, "k8s:443"},
		{"NoHost", bad, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewInClusterNamespaces(filepath.Join(dir, "token"), tc.ca, tc.host); err == nil {
				t.Error("want an error")
			}
		})
	}
}
