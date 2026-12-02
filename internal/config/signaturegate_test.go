package config_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spj/sindri/internal/config"
)

const signatureGateKey = "-----BEGIN PUBLIC KEY-----\\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEkRuTKHDnH0V8pZ0fuYI0zGNZeOQx\\nRZsibAOg7+meNN2FzUkKIAytob2DTSlOpxiXlcVXIAXeADyjQY2+3ykgCw==\\n-----END PUBLIC KEY-----\\n"

// x25519Key is an X25519 public key, which parses as PKIX but cannot verify
// signatures, written for a YAML double-quoted scalar.
func x25519Key(t *testing.T) string {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), "\n", `\n`)
}

func TestSignatureGate_ShortAndLongFormsAgree(t *testing.T) {
	short := "lifecycle:\n  stages: [dev, prod]\n  gates:\n    prod:\n      - signature: {identities: [{issuer: https://i.example, subject: ci@example.com}, {issuer: https://i.example, subjectRegExp: 'https://github.com/acme/.*'}], keys: [\"" + signatureGateKey + "\"]}\n"
	long := "kind: Lifecycle\nspec:\n  stages:\n    - name: dev\n    - name: prod\n      gates:\n        - signature: {identities: [{issuer: https://i.example, subject: ci@example.com}, {issuer: https://i.example, subjectRegExp: 'https://github.com/acme/.*'}], keys: [\"" + signatureGateKey + "\"]}\n"
	cfg, err := config.Parse([]byte(short), "sindri.yaml")
	if err != nil {
		t.Fatalf("short form: %v", err)
	}
	m, err := config.ParseManifests([]byte(long), "m.yaml")
	if err != nil {
		t.Fatalf("long form: %v", err)
	}
	g := cfg.Desired.Lifecycle.Stages[1].Gates
	if len(g) != 1 || g[0].Signature == nil || len(g[0].Signature.Identities) != 2 || len(g[0].Signature.Keys) != 1 {
		t.Fatalf("gates = %+v, want one signature gate with two identities and a key", g)
	}
	if diff := cmp.Diff(m.Lifecycle.Stages, cfg.Desired.Lifecycle.Stages); diff != "" {
		t.Fatalf("short and long forms differ:\n%s", diff)
	}
}

func TestSignatureGate_Rejects(t *testing.T) {
	cases := []struct {
		name string
		gate string
		want []string
	}{
		{"Empty", `{signature: {}}`, []string{"[0].signature", "at least one identity or key"}},
		{"IdentityWithoutIssuer", `{signature: {identities: [{subject: a}]}}`, []string{"identities[0]", "issuer"}},
		{"IdentityWithBothSubjects", `{signature: {identities: [{issuer: i, subject: a, subjectRegExp: b}]}}`, []string{"identities[0]", "exactly one of subject and subjectRegExp"}},
		{"IdentityWithNeitherSubject", `{signature: {identities: [{issuer: i}]}}`, []string{"identities[0]", "exactly one of subject and subjectRegExp"}},
		{"RegExpThatEscapesTheAnchorIsRefused", `{signature: {identities: [{issuer: i, subjectRegExp: "x)|(?:.*"}]}}`, []string{"identities[0].subjectRegExp", "does not compile"}},
		{"RegExpDoesNotCompile", `{signature: {identities: [{issuer: i, subjectRegExp: "("}]}}`, []string{"identities[0].subjectRegExp", "does not compile"}},
		{"KeyIsX25519AndCannotSign", "{signature: {keys: [\"" + x25519Key(t) + "\"]}}", []string{"keys[0]", "use RSA"}},
		{"KeyIsNotPEM", `{signature: {keys: [nope]}}`, []string{"keys[0]", "is not PEM"}},
		{"UnknownField", `{signature: {keys: [x], threshold: 2}}`, []string{`unknown field "threshold"`}},
		{"TwoSignatureRules", "{signature: {keys: [\"" + signatureGateKey + "\"]}}, {signature: {keys: [\"" + signatureGateKey + "\"]}}", []string{"[1].signature", "one signature rule"}},
	}
	for _, tc := range cases {
		t.Run("Short"+tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte("lifecycle:\n  stages: [dev]\n  gates:\n    dev: ["+tc.gate+"]\n"), "sindri.yaml")
			assertMentions(t, err, tc.want)
		})
		t.Run("Long"+tc.name, func(t *testing.T) {
			_, err := config.ParseManifests([]byte("kind: Lifecycle\nspec:\n  stages:\n    - name: dev\n      gates: ["+tc.gate+"]\n"), "m.yaml")
			assertMentions(t, err, tc.want)
		})
	}
}

func assertMentions(t *testing.T, err error, want []string) {
	t.Helper()
	if err == nil {
		t.Fatal("accepted")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not mention %q", err, w)
		}
	}
}

func TestBareSignatureGate_LogsADeprecationWarning(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	cases := []struct {
		name  string
		input string
		warns int
	}{
		{"BareSignatureWarns", "lifecycle:\n  stages: [dev, prod]\n  gates:\n    prod: [sbom, signature]\n", 1},
		{"EachOccurrenceWarns", "lifecycle:\n  stages: [dev, prod]\n  gates:\n    dev: [signature]\n    prod: [signature]\n", 2},
		{"VerifyingFormDoesNotWarn", "lifecycle:\n  stages: [dev]\n  gates:\n    dev: [{signature: {keys: [\"" + signatureGateKey + "\"]}}]\n", 0},
		{"OtherEvidenceDoesNotWarn", "lifecycle:\n  stages: [dev]\n  gates:\n    dev: [sbom]\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			if _, err := config.Parse([]byte(tc.input), "sindri.yaml"); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(buf.String(), "bare signature gate"); got != tc.warns {
				t.Fatalf("%d warnings, want %d; log:\n%s", got, tc.warns, buf.String())
			}
		})
	}
}
