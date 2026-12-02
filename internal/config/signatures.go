package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Signatures configures where signature verification gets its Sigstore trust
// root (ADR 36). It is a server-level section with no manifest form: which
// trust root a server believes is an operator concern, not a repository one.
// The gate's identities and keys are in the lifecycle section.
type Signatures struct {
	// Path to a `trusted_root.json`, as written by `cosign trusted-root create`
	// or copied from a Sigstore deployment. Setting it turns network access
	// for verification off: nothing is fetched, which is the setting for an
	// air-gapped install and for a private Sigstore deployment. Empty uses the
	// Sigstore public-good instance through its TUF repository, fetched on the
	// first promotion that needs it, never at startup.
	TrustedRoot string `yaml:"trustedRoot"`
	// Where the TUF client keeps its metadata between promotions. Empty uses
	// `sindri/sigstore-tuf` under the user's cache directory (`$XDG_CACHE_HOME`,
	// or `~/.cache` on Linux). Cannot be combined with `trustedRoot`, which
	// reads no cache.
	TUFCacheDir string `yaml:"tufCacheDir"`
}

func defaultSignatures() Signatures { return Signatures{} }

// UnmarshalYAML accepts only the mapping.
func (s *Signatures) UnmarshalYAML(node *yaml.Node) error {
	type raw Signatures
	return strictDecode(node, (*raw)(s))
}

func (s *Signatures) applyDefaults() {}

// ResolvedTUFCacheDir is the directory the TUF client keeps its metadata in:
// TUFCacheDir, or `sindri/sigstore-tuf` under the user's cache directory when
// that is empty. It does not create the directory.
func (s Signatures) ResolvedTUFCacheDir() (string, error) {
	if s.TUFCacheDir != "" {
		return s.TUFCacheDir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("signatures.tufCacheDir is unset and the user cache directory is unknown: %w", err)
	}
	return filepath.Join(base, "sindri", "sigstore-tuf"), nil
}

func (s *Signatures) validate() error {
	if s.TrustedRoot != "" && s.TUFCacheDir != "" {
		return fmt.Errorf("signatures.tufCacheDir: has no effect with signatures.trustedRoot, which reads no TUF cache; remove one of them")
	}
	return nil
}
