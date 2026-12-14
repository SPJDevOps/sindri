package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/admission"
	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

func TestRefusalSentence_AgreesWithLifecycleRefusalMessage(t *testing.T) {
	const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	for _, tc := range []struct {
		name     string
		approved bool
		reason   string
	}{
		{"Approved", true, lifecycle.ReasonApproved},
		{"UnknownEnvironment", false, lifecycle.ReasonUnknownEnvironment},
		{"NotApproved", false, lifecycle.ReasonNotApproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := model.ParseDigest(digest)
			if err != nil {
				t.Fatal(err)
			}
			want := lifecycle.RefusalMessage(lifecycle.Decision{Digest: parsed, Environment: "prod", Approved: tc.approved, Reason: tc.reason})
			decision := "denied"
			if tc.approved {
				decision = "approved"
			}
			if got := admission.RefusalSentence(digest, "prod", decision, tc.reason); got != want {
				t.Errorf("RefusalSentence = %q, lifecycle.RefusalMessage = %q", got, want)
			}
		})
	}
}

// selfSigned writes a certificate for commonName to dir and returns its paths.
func selfSigned(t *testing.T, dir, commonName string) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func commonName(t *testing.T, r *certReloader) string {
	t.Helper()
	c, err := r.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.Subject.CommonName
}

func TestCertReloader_ServesTheNewPairAfterEitherFileChanges(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := selfSigned(t, dir, "first")
	now := time.Now()
	r, err := newCertReloader(certPath, keyPath, 10*time.Second)
	if err != nil {
		t.Fatalf("newCertReloader: %v", err)
	}
	r.now = func() time.Time { return now }
	if got := commonName(t, r); got != "first" {
		t.Fatalf("served %q, want first", got)
	}

	selfSigned(t, dir, "second")
	// A change inside the check interval is not looked for.
	future := time.Now().Add(time.Minute)
	for _, p := range []string{certPath, keyPath} {
		if err := os.Chtimes(p, future, future); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(5 * time.Second)
	if got := commonName(t, r); got != "first" {
		t.Errorf("served %q inside the interval, want first", got)
	}
	now = now.Add(6 * time.Second)
	if got := commonName(t, r); got != "second" {
		t.Errorf("served %q after the interval, want second", got)
	}
}

func TestCertReloader_KeepsServingTheOldPairWhenTheNewOneIsBroken(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := selfSigned(t, dir, "first")
	now := time.Now()
	r, err := newCertReloader(certPath, keyPath, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r.now = func() time.Time { return now }
	if err := os.WriteFile(certPath, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(certPath, future, future); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if got := commonName(t, r); got != "first" {
		t.Errorf("served %q, want the old pair to stay", got)
	}
}

func TestCertReloader_RefusesToStartWithoutAUsablePair(t *testing.T) {
	if _, err := newCertReloader(filepath.Join(t.TempDir(), "missing.crt"), "missing.key", time.Second); err == nil {
		t.Fatal("newCertReloader succeeded on missing files")
	}
}

type fixedLabels map[string]string

func (f fixedLabels) Labels(context.Context, string) (map[string]string, error) { return f, nil }

func TestRunAdmission_ServesTLSAndMetricsAndStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := selfSigned(t, dir, "webhook")
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Admission = config.Admission{
		SindriURL: "http://sindri.invalid:5000", TokenFile: token, EnvironmentLabel: "env",
		Listen: "127.0.0.1:0", MetricsListen: "127.0.0.1:0",
		TLS: config.AdmissionTLS{CertFile: certPath, KeyFile: keyPath},
	}
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan [2]string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runAdmission(ctx, &cfg, admissionHooks{
			namespaces: fixedLabels{},
			listening:  func(tlsAddr, metricsAddr string) { addrs <- [2]string{tlsAddr, metricsAddr} },
		})
	}()
	var got [2]string
	select {
	case got = <-addrs:
	case err := <-done:
		t.Fatalf("runAdmission exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("runAdmission did not listen")
	}

	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // the test certificate is self-signed
	resp, err := do(t, client, http.MethodGet, "https://"+got[0]+"/healthz", "")
	if err != nil {
		t.Fatalf("GET /healthz over TLS: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz = %d, want 200", resp.StatusCode)
	}
	// A pod in a namespace labelled env="" is not decided about; this proves
	// the handler is wired and its metrics are registered.
	review := `{"request":{"uid":"u1","kind":{"kind":"Pod"},"namespace":"n","object":{"spec":{"containers":[]}}}}`
	resp, err = do(t, client, http.MethodPost, "https://"+got[0]+"/validate", review)
	if err != nil {
		t.Fatalf("POST /validate: %v", err)
	}
	_ = resp.Body.Close()
	m, err := do(t, http.DefaultClient, http.MethodGet, "http://"+got[1]+"/metrics", "")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	body, _ := io.ReadAll(m.Body)
	_ = m.Body.Close()
	if !strings.Contains(string(body), `sindri_admission_reviews_total{result="allowed",webhook="validate"} 1`) {
		t.Errorf("metrics do not show the validate review:\n%s", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("runAdmission after cancel: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("runAdmission did not stop")
	}
}

func TestAdmissionCmd_NamesWhatIsMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.yaml")
	if err := os.WriteFile(path, []byte("admission:\n  sindriUrl: http://s:5000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"NoConfigFlag", []string{"admission"}, "--config is required"},
		{"MissingTokenFile", []string{"admission", "--config", path}, "admission.tokenFile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRootCmd()
			root.SetArgs(tc.args)
			err := root.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func do(t *testing.T, c *http.Client, method, target, body string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(req)
}
