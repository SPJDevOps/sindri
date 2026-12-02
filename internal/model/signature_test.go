package model

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"regexp"
	"testing"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
)

func TestAnchoredRegExp(t *testing.T) {
	cases := []struct {
		name    string
		expr    string
		matches []string
		misses  []string
		invalid bool
	}{
		{name: "MatchesTheWholeSubjectOnly", expr: `ci@example\.invalid`,
			matches: []string{"ci@example.invalid"}, misses: []string{"xci@example.invalid", "ci@example.invalid.evil", ""}},
		{name: "AlternationIsAnchoredAsAWhole", expr: `a|b`,
			matches: []string{"a", "b"}, misses: []string{"ab", "xa", "bx"}},
		{name: "WorkflowRefPattern", expr: `https://github\.com/org/repo/\.github/workflows/release\.yml@refs/tags/v.*`,
			matches: []string{"https://github.com/org/repo/.github/workflows/release.yml@refs/tags/v1.2.3"},
			misses:  []string{"https://evil.example/https://github.com/org/repo/.github/workflows/release.yml@refs/tags/v1"}},
		{name: "AlreadyAnchoredStaysAnchored", expr: `^ci$`, matches: []string{"ci"}, misses: []string{"xci"}},
		{name: "EscapeAttemptClosingTheGroupIsRefused", expr: `x)|(?:.*`, invalid: true},
		{name: "EscapeAttemptWithExtraParenIsRefused", expr: `x))|((.*`, invalid: true},
		{name: "UnbalancedOpenIsRefused", expr: `(x`, invalid: true},
		{name: "SyntaxErrorIsRefused", expr: `[`, invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := AnchoredRegExp(tc.expr)
			if tc.invalid {
				if err == nil {
					t.Fatalf("AnchoredRegExp(%q) = %q, want an error", tc.expr, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("AnchoredRegExp(%q): %v", tc.expr, err)
			}
			re := regexp.MustCompile(got)
			for _, s := range tc.matches {
				if !re.MatchString(s) {
					t.Errorf("%s does not match %q", got, s)
				}
			}
			for _, s := range tc.misses {
				if re.MatchString(s) {
					t.Errorf("%s matches %q, want it refused", got, s)
				}
			}
		})
	}
}

func publicKeyPEM(t *testing.T, pub any) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestValidatePublicKeyPEM_AcceptsOnlyKeysTheVerifierLoads(t *testing.T) {
	rsa1024, _ := rsa.GenerateKey(rand.Reader, 1024)
	rsa2048, _ := rsa.GenerateKey(rand.Reader, 2048)
	p224, _ := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	p521, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	x, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		pem  string
		ok   bool
	}{
		{"Ed25519", publicKeyPEM(t, edPub), true},
		{"ECDSAP256", publicKeyPEM(t, &p256.PublicKey), true},
		{"ECDSAP384", publicKeyPEM(t, &p384.PublicKey), true},
		{"ECDSAP521", publicKeyPEM(t, &p521.PublicKey), true},
		{"RSA2048", publicKeyPEM(t, &rsa2048.PublicKey), true},
		{"RSA1024IsTooSmall", publicKeyPEM(t, &rsa1024.PublicKey), false},
		{"ECDSAP224IsNotSupported", publicKeyPEM(t, &p224.PublicKey), false},
		{"X25519IsNotASigningKey", publicKeyPEM(t, x.PublicKey()), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePublicKeyPEM(tc.pem)
			if (err == nil) != tc.ok {
				t.Fatalf("ValidatePublicKeyPEM = %v, want ok=%v", err, tc.ok)
			}
			// What validation admits must be what verification can load.
			pub, perr := cryptoutils.UnmarshalPEMToPublicKey([]byte(tc.pem))
			if perr != nil {
				t.Fatal(perr)
			}
			if _, lerr := signature.LoadVerifier(pub, crypto.SHA256); tc.ok && lerr != nil {
				t.Errorf("validation admits a key the verifier cannot load: %v", lerr)
			}
		})
	}
}
