package model

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
)

// AnchoredRegExp is the expression a signature gate's subjectRegExp is matched
// with: it must match the whole certificate subject, so a partial match
// cannot pass (ADR 36).
func AnchoredRegExp(expr string) string { return "^(?:" + expr + ")$" }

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
	if _, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		return fmt.Errorf("is not a public key: %w", err)
	}
	return nil
}
