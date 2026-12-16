package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spj/sindri/internal/config"
)

// testCA signs client certificates for the tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	der  []byte
	// chain is what a client sends after its own certificate: the
	// intermediates between it and the root.
	chain [][]byte
}

func newTestCA(t *testing.T, commonName string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: commonName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, der: der}
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 100))
	if err != nil {
		panic(err) // the OS random source failed; nothing in a test can continue
	}
	return n
}

func (c *testCA) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.der})
}

// leafOptions say what a test certificate is.
type leafOptions struct {
	cn        string
	dns       []string
	usages    []x509.ExtKeyUsage
	notBefore time.Time
	notAfter  time.Time
}

// issue signs a certificate and returns it as a client would present it.
func (c *testCA) issue(t *testing.T, o leafOptions) tls.Certificate {
	t.Helper()
	if o.usages == nil {
		o.usages = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	if o.notBefore.IsZero() {
		o.notBefore = time.Now().Add(-time.Hour)
	}
	if o.notAfter.IsZero() {
		o.notAfter = time.Now().Add(time.Hour)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: o.cn}, DNSNames: o.dns,
		NotBefore: o.notBefore, NotAfter: o.notAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: o.usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: append([][]byte{der}, c.chain...), PrivateKey: key}
}

// intermediate makes a CA signed by c; clients of it send the chain up to c.
func (c *testCA) intermediate(t *testing.T, commonName string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: commonName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(12 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, der: der, chain: append([][]byte{der}, c.chain...)}
}

var mtimeTick atomic.Int64

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Distinct modification times, whatever the file system's resolution.
	future := time.Now().Add(time.Duration(mtimeTick.Add(1)) * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
}

func leafOf(t *testing.T, c tls.Certificate) *x509.Certificate {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

func trusts(t *testing.T, r *caReloader, c tls.Certificate) bool {
	t.Helper()
	inter := x509.NewCertPool()
	for _, der := range c.Certificate[1:] {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		inter.AddCert(parsed)
	}
	_, err := leafOf(t, c).Verify(x509.VerifyOptions{Roots: r.Pool(), Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	return err == nil
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestCAReloader_ServesTheNewPoolAfterTheFileChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ca.crt")
	first, second := newTestCA(t, "first"), newTestCA(t, "second")
	writeFile(t, path, first.pem())
	now := time.Now()
	r, err := newCAReloader(path, 10*time.Second, discardLogger())
	if err != nil {
		t.Fatalf("newCAReloader: %v", err)
	}
	r.now = func() time.Time { return now }
	fromFirst, fromSecond := first.issue(t, leafOptions{cn: "a"}), second.issue(t, leafOptions{cn: "b"})
	if !trusts(t, r, fromFirst) || trusts(t, r, fromSecond) {
		t.Fatal("the pool does not hold exactly the first CA")
	}

	writeFile(t, path, append(first.pem(), second.pem()...))
	now = now.Add(5 * time.Second)
	if trusts(t, r, fromSecond) {
		t.Error("a change inside the check interval was looked for")
	}
	now = now.Add(6 * time.Second)
	if !trusts(t, r, fromFirst) || !trusts(t, r, fromSecond) {
		t.Error("after the interval the pool does not hold both CAs")
	}

	writeFile(t, path, second.pem())
	now = now.Add(11 * time.Second)
	if trusts(t, r, fromFirst) || !trusts(t, r, fromSecond) {
		t.Error("after the old CA was dropped the pool still trusts it, or lost the new one")
	}
}

func TestCAReloader_KeepsTheOldPoolAndWarnsWhenTheNewFileIsUnusable(t *testing.T) {
	good := newTestCA(t, "good")
	for _, tc := range []struct {
		name  string
		apply func(t *testing.T, path string)
	}{
		{"NotACertificate", func(t *testing.T, path string) { writeFile(t, path, []byte("not a certificate")) }},
		{"EmptyFile", func(t *testing.T, path string) { writeFile(t, path, nil) }},
		{"GoodCertificateThenGarbage", func(t *testing.T, path string) {
			writeFile(t, path, append(newTestCA(t, "other").pem(), []byte("garbage")...))
		}},
		{"Removed", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ca.crt")
			writeFile(t, path, good.pem())
			var logs bytes.Buffer
			now := time.Now()
			r, err := newCAReloader(path, 10*time.Second, slog.New(slog.NewTextHandler(&logs, nil)))
			if err != nil {
				t.Fatal(err)
			}
			r.now = func() time.Time { return now }
			tc.apply(t, path)
			now = now.Add(time.Minute)
			if !trusts(t, r, good.issue(t, leafOptions{cn: "a"})) {
				t.Error("the old pool was dropped")
			}
			if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "clientCAFile") {
				t.Errorf("log = %q, want a warning naming clientCAFile", logs.String())
			}
		})
	}
}

func TestCAReloader_RefusesToStartWithoutAUsableFile(t *testing.T) {
	good := newTestCA(t, "good")
	notCA := "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"Missing", nil},
		{"Empty", []byte("")},
		{"NoPEM", []byte("hello")},
		{"CertificateThatDoesNotParse", []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")},
		{"OtherBlockType", []byte(notCA)},
		{"GoodCertificateThenOtherBlock", append(good.pem(), []byte(notCA)...)},
		{"GoodCertificateThenGarbage", append(good.pem(), []byte("garbage\n")...)},
		{"DamagedCertificateThenGood", append([]byte("-----BEGIN CERTIFICATE-----\n!!!\n-----END CERTIFICATE-----\n"), good.pem()...)},
		{"CutOffCertificateThenGood", append([]byte("-----BEGIN CERTIFICATE-----\nAAAA\n"), good.pem()...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ca.crt")
			if tc.body != nil {
				writeFile(t, path, tc.body)
			}
			_, err := newCAReloader(path, time.Second, discardLogger())
			if err == nil || !strings.Contains(err.Error(), "admission.tls.clientCAFile") {
				t.Errorf("newCAReloader = %v, want an error naming admission.tls.clientCAFile", err)
			}
		})
	}
	t.Run("CommentBeforeACertificateIsFine", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ca.crt")
		writeFile(t, path, append([]byte("subject=CN = good\n"), good.pem()...))
		if _, err := newCAReloader(path, time.Second, discardLogger()); err != nil {
			t.Errorf("newCAReloader: %v", err)
		}
	})
	t.Run("TrailingWhitespaceIsFine", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ca.crt")
		writeFile(t, path, append(good.pem(), '\n', '\n', ' '))
		if _, err := newCAReloader(path, time.Second, discardLogger()); err != nil {
			t.Errorf("newCAReloader: %v", err)
		}
	})
}

// stubSindri counts the requests it gets.
type stubSindri struct {
	*httptest.Server
	hits atomic.Int64
}

func newStubSindri(t *testing.T) *stubSindri {
	t.Helper()
	s := &stubSindri{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(s.Close)
	return s
}

// runningWebhook is a started `sindri admission` with its addresses.
type runningWebhook struct {
	tlsAddr, metricsAddr string
	sindri               *stubSindri
	caFile               string
}

// startWebhook runs runAdmission with the given TLS settings. caPEM is written
// to the client CA file when non-nil, and the setting is on.
func startWebhook(t *testing.T, caPEM []byte, names []string) *runningWebhook {
	t.Helper()
	dir := t.TempDir()
	certPath, keyPath := selfSigned(t, dir, "webhook")
	token := filepath.Join(dir, "token")
	writeFile(t, token, []byte("t\n"))
	w := &runningWebhook{sindri: newStubSindri(t)}
	cfg := config.Default()
	cfg.Admission = config.Admission{
		SindriURL: w.sindri.URL, TokenFile: token, EnvironmentLabel: "env",
		Listen: "127.0.0.1:0", MetricsListen: "127.0.0.1:0",
		TLS: config.AdmissionTLS{CertFile: certPath, KeyFile: keyPath},
	}
	if caPEM != nil {
		w.caFile = filepath.Join(dir, "ca.crt")
		writeFile(t, w.caFile, caPEM)
		cfg.Admission.TLS.ClientCAFile = w.caFile
		cfg.Admission.TLS.ClientNames = names
	}
	ctx, cancel := context.WithCancel(t.Context())
	addrs := make(chan [2]string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runAdmission(ctx, &cfg, admissionHooks{
			namespaces: fixedLabels{},
			listening:  func(tlsAddr, metricsAddr string) { addrs <- [2]string{tlsAddr, metricsAddr} },
			certCheck:  10 * time.Millisecond,
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("runAdmission did not stop")
		}
	})
	select {
	case a := <-addrs:
		w.tlsAddr, w.metricsAddr = a[0], a[1]
	case err := <-done:
		t.Fatalf("runAdmission exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("runAdmission did not listen")
	}
	return w
}

const emptyReview = `{"request":{"uid":"u1","kind":{"kind":"Pod"},"namespace":"n","object":{"spec":{"containers":[]}}}}`

// call posts to the webhook, presenting cert when it is not nil.
func (w *runningWebhook) call(t *testing.T, cert *tls.Certificate, method, path string) (int, string) {
	t.Helper()
	client := w.client(cert, nil)
	defer client.CloseIdleConnections()
	return w.callWith(t, client, method, path)
}

func (w *runningWebhook) client(cert *tls.Certificate, asked *atomic.Bool) *http.Client {
	cfg := &tls.Config{InsecureSkipVerify: true, //nolint:gosec // the test certificate is self-signed
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if asked != nil {
				asked.Store(true)
			}
			if cert == nil {
				return &tls.Certificate{}, nil
			}
			return cert, nil
		}}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
}

func (w *runningWebhook) callWith(t *testing.T, client *http.Client, method, path string) (int, string) {
	t.Helper()
	body := ""
	if method == http.MethodPost {
		body = emptyReview
	}
	resp, err := do(t, client, method, "https://"+w.tlsAddr+path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (w *runningWebhook) metrics(t *testing.T) string {
	t.Helper()
	m, err := do(t, http.DefaultClient, http.MethodGet, "http://"+w.metricsAddr+"/metrics", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Body.Close() }()
	b, _ := io.ReadAll(m.Body)
	return string(b)
}

func TestRunAdmission_ClientCertificate(t *testing.T) {
	ca, other := newTestCA(t, "cluster-ca"), newTestCA(t, "other-ca")
	inter := ca.intermediate(t, "intermediate")
	good := ca.issue(t, leafOptions{cn: "kube-apiserver-sindri"})
	for _, tc := range []struct {
		name  string
		names []string
		cert  func() *tls.Certificate
		want  int
	}{
		{"NoCertificateIsRefused", nil, func() *tls.Certificate { return nil }, 403},
		{"CertificateFromAnotherCAIsRefused", nil, func() *tls.Certificate { c := other.issue(t, leafOptions{cn: "x"}); return &c }, 403},
		{"ServerAuthOnlyCertificateIsRefused", nil, func() *tls.Certificate {
			c := ca.issue(t, leafOptions{cn: "x", usages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
			return &c
		}, 403},
		{"ExpiredCertificateIsRefused", nil, func() *tls.Certificate {
			c := ca.issue(t, leafOptions{cn: "x", notBefore: time.Now().Add(-2 * time.Hour), notAfter: time.Now().Add(-time.Hour)})
			return &c
		}, 403},
		{"WrongNameIsRefused", []string{"kube-apiserver-sindri"}, func() *tls.Certificate {
			c := ca.issue(t, leafOptions{cn: "kubelet-node-1", dns: []string{"node-1"}})
			return &c
		}, 403},
		{"CertificateWithoutCommonNameIsRefusedWhenNamesAreSet", []string{"kube-apiserver-sindri"}, func() *tls.Certificate {
			c := ca.issue(t, leafOptions{})
			return &c
		}, 403},
		{"MatchingCommonNameIsAccepted", []string{"kube-apiserver-sindri"}, func() *tls.Certificate { return &good }, 200},
		{"MatchingDNSNameIsAccepted", []string{"apiserver.example"}, func() *tls.Certificate {
			c := ca.issue(t, leafOptions{cn: "x", dns: []string{"apiserver.example"}})
			return &c
		}, 200},
		{"AnyCertificateOfTheCAIsAcceptedWithoutNames", nil, func() *tls.Certificate { return &good }, 200},
		{"CertificateViaAnIntermediateSentByTheClientIsAccepted", []string{"via-intermediate"}, func() *tls.Certificate {
			c := inter.issue(t, leafOptions{cn: "via-intermediate"})
			return &c
		}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startWebhook(t, ca.pem(), tc.names)
			cert := tc.cert()
			for _, path := range []string{"/mutate", "/validate"} {
				status, body := w.call(t, cert, http.MethodPost, path)
				if status != tc.want {
					t.Fatalf("POST %s = %d %q, want %d", path, status, body, tc.want)
				}
				if tc.want == 403 && !strings.Contains(body, "client certificate") {
					t.Errorf("POST %s body = %q, want the sentence about client certificates", path, body)
				}
				if tc.want == 403 && strings.Contains(body, "kube-apiserver-sindri") {
					t.Errorf("POST %s body = %q names an accepted name", path, body)
				}
			}
			if got := w.sindri.hits.Load(); got != 0 {
				t.Errorf("Sindri got %d requests, want none", got)
			}
			m := w.metrics(t)
			for _, hook := range []string{"mutate", "validate"} {
				line := `sindri_admission_reviews_total{result="unauthenticated",webhook="` + hook + `"} 1`
				if has := strings.Contains(m, line); has != (tc.want == 403) {
					t.Errorf("metrics contain %q = %v, want %v:\n%s", line, has, tc.want == 403, m)
				}
			}
		})
	}
}

func TestRunAdmission_HealthzNeedsNoCertificateEvenWithTheSettingOn(t *testing.T) {
	w := startWebhook(t, newTestCA(t, "ca").pem(), []string{"x"})
	if status, body := w.call(t, nil, http.MethodGet, "/healthz"); status != http.StatusOK {
		t.Errorf("GET /healthz = %d %q, want 200", status, body)
	}
}

func TestRunAdmission_WithTheSettingOffNoCertificateIsAskedForOrNeeded(t *testing.T) {
	w := startWebhook(t, nil, nil)
	var asked atomic.Bool
	client := w.client(nil, &asked)
	defer client.CloseIdleConnections()
	for _, path := range []string{"/mutate", "/validate"} {
		if status, body := w.callWith(t, client, http.MethodPost, path); status != http.StatusOK {
			t.Errorf("POST %s = %d %q, want 200", path, status, body)
		}
	}
	if asked.Load() {
		t.Error("the server asked for a client certificate with the setting off")
	}
	// A certificate nobody trusts changes nothing either.
	c := newTestCA(t, "any").issue(t, leafOptions{cn: "x"})
	if status, _ := w.call(t, &c, http.MethodPost, "/mutate"); status != http.StatusOK {
		t.Errorf("POST /mutate with a certificate = %d, want 200", status)
	}
}

func TestRunAdmission_ACARemovedFromTheFileStopsAnOpenConnection(t *testing.T) {
	oldCA, newCA := newTestCA(t, "old"), newTestCA(t, "new")
	cert := oldCA.issue(t, leafOptions{cn: "kube-apiserver-sindri"})
	w := startWebhook(t, oldCA.pem(), nil)
	client := w.client(&cert, nil)
	defer client.CloseIdleConnections()

	reused := func() (int, bool) {
		var wasReused bool
		trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { wasReused = i.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodPost,
			"https://"+w.tlsAddr+"/validate", strings.NewReader(emptyReview))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, wasReused
	}
	if status, _ := reused(); status != http.StatusOK {
		t.Fatalf("first call = %d, want 200", status)
	}
	if status, again := reused(); status != http.StatusOK || !again {
		t.Fatalf("second call = %d reused=%v, want 200 on the same connection", status, again)
	}

	writeFile(t, w.caFile, newCA.pem())
	time.Sleep(100 * time.Millisecond) // past the 10ms check interval
	status, again := reused()
	if !again {
		t.Fatal("the connection was not reused, so the test proves nothing about open connections")
	}
	if status != http.StatusForbidden {
		t.Errorf("call after the CA changed = %d on the same connection, want 403", status)
	}
}

func TestRunAdmission_ACARemovedFromTheFileStopsAResumedSession(t *testing.T) {
	oldCA, newCA := newTestCA(t, "old"), newTestCA(t, "new")
	cert := oldCA.issue(t, leafOptions{cn: "kube-apiserver-sindri"})
	w := startWebhook(t, oldCA.pem(), nil)
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true, // a new connection, and so a resumption, per call
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // the test certificate is self-signed
			Certificates:       []tls.Certificate{cert},
			ClientSessionCache: tls.NewLRUClientSessionCache(1),
		},
	}}
	call := func() (status int, resumed bool) {
		resp, err := do(t, client, http.MethodPost, "https://"+w.tlsAddr+"/validate", emptyReview)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.TLS.DidResume
	}
	if status, _ := call(); status != http.StatusOK {
		t.Fatalf("first call = %d, want 200", status)
	}
	if status, resumed := call(); status != http.StatusOK || !resumed {
		t.Fatalf("second call = %d resumed=%v, want 200 on a resumed session", status, resumed)
	}

	writeFile(t, w.caFile, newCA.pem())
	time.Sleep(100 * time.Millisecond) // past the 10ms check interval
	status, resumed := call()
	if !resumed {
		t.Fatal("the session was not resumed, so the test proves nothing about resumption")
	}
	if status != http.StatusForbidden {
		t.Errorf("call after the CA changed = %d on a resumed session, want 403", status)
	}
}

func TestRunAdmission_RefusesToStartWithAnUnusableClientCA(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := selfSigned(t, dir, "webhook")
	token := filepath.Join(dir, "token")
	writeFile(t, token, []byte("t\n"))
	cfg := config.Default()
	cfg.Admission = config.Admission{
		SindriURL: "http://sindri.invalid:5000", TokenFile: token, Listen: "127.0.0.1:0", MetricsListen: "127.0.0.1:0",
		TLS: config.AdmissionTLS{CertFile: certPath, KeyFile: keyPath, ClientCAFile: filepath.Join(dir, "missing.crt")},
	}
	err := runAdmission(t.Context(), &cfg, admissionHooks{namespaces: fixedLabels{}})
	if err == nil || !strings.Contains(err.Error(), "admission.tls.clientCAFile") {
		t.Errorf("runAdmission = %v, want an error naming admission.tls.clientCAFile", err)
	}
}
