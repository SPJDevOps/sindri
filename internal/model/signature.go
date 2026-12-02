package model

import (
	"bytes"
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
	if _, err := x509.ParsePKIXPublicKey(block.Bytes); err != nil {
		return fmt.Errorf("is not a public key: %w", err)
	}
	return nil
}
