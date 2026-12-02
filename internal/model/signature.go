package model

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"regexp"
	"regexp/syntax"
)

// AnchoredRegExp returns the expression a signature gate's subjectRegExp is
// matched with: it must match the whole certificate subject, so a partial match
// cannot pass (ADR 36).
//
// The anchored expression is built from the parsed syntax tree, never by
// concatenating strings: expr must parse and compile on its own, so text such
// as `x)|(?:.*` that would close the anchor's group is rejected, not
// reinterpreted. The result renders as \A(?:expr)\z.
func AnchoredRegExp(expr string) (string, error) {
	if _, err := regexp.Compile(expr); err != nil {
		return "", err
	}
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return "", err
	}
	anchored := &syntax.Regexp{
		Op: syntax.OpConcat,
		Sub: []*syntax.Regexp{
			{Op: syntax.OpBeginText},
			parsed,
			{Op: syntax.OpEndText},
		},
	}
	out := anchored.String()
	if _, err := regexp.Compile(out); err != nil {
		return "", fmt.Errorf("anchoring the expression: %w", err)
	}
	return out, nil
}

// ValidatePublicKeyPEM accepts exactly one PEM block holding a PKIX public
// key, which is what `cosign generate-key-pair` writes to cosign.pub.
func ValidatePublicKeyPEM(s string) error {
	block, rest := pem.Decode([]byte(s))
	if block == nil {
		return fmt.Errorf("is not PEM")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return fmt.Errorf("holds more than one PEM block")
	}
	if block.Type != "PUBLIC KEY" {
		return fmt.Errorf("is a %q block, not a PUBLIC KEY", block.Type)
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("is not a public key: %w", err)
	}
	return checkSigningKey(pub)
}

// checkSigningKey admits what signature verification can load and what is
// strong enough to trust: RSA of at least 2048 bits, ECDSA on P-256, P-384, or
// P-521, and Ed25519. A key of another kind, such as X25519 (an encryption
// key), would otherwise pass here and fail every promotion later.
func checkSigningKey(pub any) error {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return fmt.Errorf("is an RSA key of %d bits; use at least 2048", k.N.BitLen())
		}
	case *ecdsa.PublicKey:
		switch k.Curve {
		case elliptic.P256(), elliptic.P384(), elliptic.P521():
		default:
			return fmt.Errorf("is an ECDSA key on curve %s; use P-256, P-384, or P-521", k.Curve.Params().Name)
		}
	case ed25519.PublicKey:
	default:
		return fmt.Errorf("is a %T key; use RSA (2048 bits or more), ECDSA (P-256, P-384, P-521), or Ed25519", pub)
	}
	return nil
}
