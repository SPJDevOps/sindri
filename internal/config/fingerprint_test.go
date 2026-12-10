package config_test

import (
	"path/filepath"
	"testing"

	"github.com/spj/sindri/internal/config"
)

func loadGolden(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load(filepath.Join("..", "..", "testdata", "config", "sindri.yaml"))
	if err != nil {
		t.Fatalf("loading the short form: %v", err)
	}
	if cfg.Desired == nil {
		t.Fatal("the short form produced no desired state")
	}
	return cfg
}

func mustFingerprint(t *testing.T, c *config.Config) string {
	t.Helper()
	fp, err := config.Fingerprint(c)
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	return fp
}

func TestFingerprint_ShortAndLongFormsHashEqual(t *testing.T) {
	short := loadGolden(t)
	long, err := config.LoadManifests(filepath.Join("..", "..", "testdata", "manifests"))
	if err != nil {
		t.Fatalf("loading the long form: %v", err)
	}
	withLong := *short
	withLong.Desired = long

	if a, b := mustFingerprint(t, short), mustFingerprint(t, &withLong); a != b {
		t.Fatalf("short form hashes to %s, long form to %s; they must be equal", a, b)
	}
}

func TestFingerprint_ChangedValueGivesDifferentHash(t *testing.T) {
	tests := []struct {
		name   string
		change func(*config.Config)
	}{
		{name: "ServerSetting", change: func(c *config.Config) { c.Log.Level = "debug" }},
		{name: "ResolvedSecret", change: func(c *config.Config) { c.Auth.StaticToken += "-rotated" }},
		{name: "DesiredState", change: func(c *config.Config) { c.Desired.Repositories[0].Name += "-x" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := mustFingerprint(t, loadGolden(t))
			changed := loadGolden(t)
			tt.change(changed)
			if got := mustFingerprint(t, changed); got == base {
				t.Fatalf("hash did not change for %s", tt.name)
			}
		})
	}
}

func TestFingerprint_IsStableAcrossLoads(t *testing.T) {
	a, b := mustFingerprint(t, loadGolden(t)), mustFingerprint(t, loadGolden(t))
	if a != b {
		t.Fatalf("two loads of one file hash to %s and %s", a, b)
	}
}
