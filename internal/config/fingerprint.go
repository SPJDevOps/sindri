package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"gopkg.in/yaml.v3"
)

// FingerprintKeySize is the length of the key Fingerprint expects.
const FingerprintKeySize = 32

// Fingerprint is a hex HMAC-SHA256 over the loaded configuration in its long
// form: every server section with its secrets as resolved, then the desired
// state as the expanded manifests. Replicas that print the same fingerprint run
// the same configuration, so a difference between instances is drift.
//
// It is keyed with a per-deployment random key held in the database, so a hash
// shown to an operator cannot be used to test guesses at a weak secret offline.
// The tree itself is never logged. Error locations (Source) are not part of it,
// and neither is which spelling the file used, because the manifests are the
// desugared form and yaml.v3 writes map keys in sorted order. A relative
// storage.path is hashed as written, so the directory the file was mounted at
// does not matter.
func Fingerprint(c *Config, key []byte) (string, error) {
	if len(key) == 0 {
		return "", fmt.Errorf("fingerprinting needs a key")
	}
	server := *c
	server.Desired = nil
	if c.StoragePathAsWritten != "" {
		server.Storage.Path = c.StoragePathAsWritten
	}
	raw, err := yaml.Marshal(&server)
	if err != nil {
		return "", fmt.Errorf("serialising the server settings: %w", err)
	}
	h := hmac.New(sha256.New, key)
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
