package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse_Signatures(t *testing.T) {
	tests := []struct {
		name      string
		doc       string
		wantRoot  string
		wantCache string
		wantErr   string
	}{
		{name: "AbsentIsOnlineWithTheDefaultCache", doc: ""},
		{name: "EmptyMappingIsTheSame", doc: "signatures: {}\n"},
		{name: "TrustedRootIsKept", doc: "signatures: {trustedRoot: /etc/sindri/trusted_root.json}\n", wantRoot: "/etc/sindri/trusted_root.json"},
		{name: "CacheDirIsKept", doc: "signatures: {tufCacheDir: /var/cache/sigstore}\n", wantCache: "/var/cache/sigstore"},
		{name: "TrustedRootWithCacheDirIsContradictory", doc: "signatures: {trustedRoot: /r.json, tufCacheDir: /c}\n", wantErr: "signatures.tufCacheDir: has no effect with signatures.trustedRoot"},
		{name: "UnknownKeyIsRefused", doc: "signatures: {trustedroot: x}\n", wantErr: "trustedroot"},
		{name: "ScalarIsRefused", doc: "signatures: true\n", wantErr: "expected a mapping"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.doc), "sig.yaml")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Parse error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if cfg.Signatures.TrustedRoot != tc.wantRoot || cfg.Signatures.TUFCacheDir != tc.wantCache {
				t.Errorf("Signatures = %+v, want root %q cache %q", cfg.Signatures, tc.wantRoot, tc.wantCache)
			}
		})
	}
}

func TestSignatures_ResolvedTUFCacheDir(t *testing.T) {
	base, err := os.UserCacheDir()
	if err != nil {
		t.Skipf("no user cache directory here: %v", err)
	}
	got, err := Signatures{}.ResolvedTUFCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "sindri", "sigstore-tuf"); got != want {
		t.Errorf("ResolvedTUFCacheDir() = %q, want %q", got, want)
	}
	got, err = Signatures{TUFCacheDir: "/elsewhere"}.ResolvedTUFCacheDir()
	if err != nil || got != "/elsewhere" {
		t.Errorf("explicit cache dir = %q, %v", got, err)
	}
}
