package lifecycle

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
)

func testPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func x25519PEM(t *testing.T) string {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestParseGateRule_SignatureRule(t *testing.T) {
	pemKey, _ := json.Marshal(testPEM(t))
	x25519Key, _ := json.Marshal(x25519PEM(t))
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{"KeyOnly", `{"signature":{"keys":[` + string(pemKey) + `]}}`, ""},
		{"IdentityWithSubject", `{"signature":{"identities":[{"issuer":"https://issuer.example","subject":"ci@example.com"}]}}`, ""},
		{"IdentityWithRegExp", `{"signature":{"identities":[{"issuer":"https://issuer.example","subject_regexp":"https://github.com/acme/.*"}]}}`, ""},
		{"KeysAndIdentities", `{"signature":{"identities":[{"issuer":"i","subject":"s"}],"keys":[` + string(pemKey) + `]}}`, ""},
		{"EmptyRule", `{"signature":{}}`, "at least one identity or key"},
		{"NullSignatureIsNoRule", `{"signature":null}`, "must name"},
		{"IdentityWithoutIssuer", `{"signature":{"identities":[{"subject":"s"}]}}`, "issuer"},
		{"IdentityWithoutSubject", `{"signature":{"identities":[{"issuer":"i"}]}}`, "exactly one of subject"},
		{"IdentityWithBothSubjects", `{"signature":{"identities":[{"issuer":"i","subject":"s","subject_regexp":"s.*"}]}}`, "exactly one of subject"},
		{"RegExpDoesNotCompile", `{"signature":{"identities":[{"issuer":"i","subject_regexp":"("}]}}`, "subject_regexp"},
		{"KeyIsX25519AndCannotSign", `{"signature":{"keys":[` + string(x25519Key) + `]}}`, "keys[0]"},
		{"RegExpThatEscapesTheAnchor", `{"signature":{"identities":[{"issuer":"i","subject_regexp":"x)|(?:.*"}]}}`, "subject_regexp"},
		{"KeyIsNotPEM", `{"signature":{"keys":["not a key"]}}`, "keys[0]"},
		{"KeyIsAPrivateKeyBlock", `{"signature":{"keys":["-----BEGIN EC PRIVATE KEY-----\nAAAA\n-----END EC PRIVATE KEY-----\n"]}}`, "keys[0]"},
		{"BothEvidenceAndSignature", `{"evidence":"sbom","signature":{"keys":[` + string(pemKey) + `]}}`, "exactly one"},
		{"BothScanAndSignature", `{"scan":{"max_severity":"high"},"signature":{"keys":[` + string(pemKey) + `]}}`, "exactly one"},
		{"UnknownFieldInSignature", `{"signature":{"keys":[` + string(pemKey) + `],"threshold":2}}`, "unknown field"},
		{"UnknownFieldInIdentity", `{"signature":{"identities":[{"issuer":"i","subject":"s","extra":"x"}]}}`, "unknown field"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule, err := ParseGateRule([]byte(tc.raw))
			if tc.wantErr != "" {
				if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want ErrInvalidInput mentioning %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseGateRule: %v", err)
			}
			if rule.Signature == nil {
				t.Fatalf("rule = %+v, want a signature rule", rule)
			}
			// A stored rule round-trips.
			again, err := marshalRule(rule)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseGateRule(again); err != nil {
				t.Fatalf("re-parsing %s: %v", again, err)
			}
		})
	}
}

func TestValidateStages_SignatureRules(t *testing.T) {
	key := testPEM(t)
	sig := GateRule{Signature: &SignatureRule{Keys: []string{key}}}
	other := GateRule{Signature: &SignatureRule{Identities: []SignatureIdentity{{Issuer: "i", Subject: "s"}}}}
	cases := []struct {
		name    string
		gates   []GateRule
		wantErr bool
	}{
		{"BareSignatureAndVerifyingRuleCoexist", []GateRule{{Evidence: "signature"}, sig}, false},
		{"TwoVerifyingRulesAreOneTooMany", []GateRule{sig, other}, true},
		{"OneVerifyingRule", []GateRule{sig}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateStages([]StageSpec{{Name: "prod", Gates: tc.gates}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestSignatureRule_StringNamesTheRule(t *testing.T) {
	r := GateRule{Signature: &SignatureRule{
		Identities: []SignatureIdentity{{Issuer: "https://i", Subject: "me"}, {Issuer: "https://i", SubjectRegExp: "a.*"}},
		Keys:       []string{"k"},
	}}
	got := r.String()
	for _, want := range []string{"signature", "me", "a.*", "key "} {
		if !strings.Contains(got, want) {
			t.Errorf("String() = %q, want it to mention %q", got, want)
		}
	}
}
