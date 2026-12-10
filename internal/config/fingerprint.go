package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"gopkg.in/yaml.v3"
)

// Fingerprint is a hex SHA-256 over the loaded configuration in its long form:
// every server section with its secrets as resolved, then the desired state as
// the expanded manifests. Replicas that print the same fingerprint run the same
// configuration, so a difference between instances is drift, including a
// rotated Secret that has not been rolled out yet.
//
// It is a hash, so nothing in it can be read back. The tree itself is never
// logged. Error locations (Source) are not part of it, and neither is which
// spelling the file used, because the manifests are the desugared form and
// yaml.v3 writes map keys in sorted order.
func Fingerprint(c *Config) (string, error) {
	server := *c
	server.Desired = nil
	raw, err := yaml.Marshal(&server)
	if err != nil {
		return "", fmt.Errorf("serialising the server settings: %w", err)
	}
	h := sha256.New()
	_, _ = h.Write(raw)
	// A separator no YAML document line can equal, so the two parts cannot
	// shift into one another.
	_, _ = h.Write([]byte("\n\x00desired\x00\n"))
	if c.Desired != nil {
		desired, err := MarshalManifests(c.Desired)
		if err != nil {
			return "", fmt.Errorf("serialising the desired state: %w", err)
		}
		_, _ = h.Write(desired)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
