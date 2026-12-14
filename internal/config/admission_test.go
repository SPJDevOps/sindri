package config_test

import (
	"strings"
	"testing"

	"github.com/spj/sindri/internal/config"
)

func TestAdmission_AFileHoldingOnlyTheSectionLoadsWithDefaults(t *testing.T) {
	cfg, err := config.Parse([]byte("admission:\n  sindriUrl: http://sindri.sindri.svc:5000\n"), "admission.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	a := cfg.Admission
	if a.Listen != ":8443" || a.MetricsListen != ":9090" || a.EnvironmentLabel != "sindri.dev/environment" {
		t.Errorf("defaults = %+v, want :8443, :9090 and sindri.dev/environment", a)
	}
}

func TestAdmission_ServeFileWithoutTheSectionStillLoads(t *testing.T) {
	cfg, err := config.Parse([]byte("log: warn\n"), "serve.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Admission.SindriURL != "" {
		t.Errorf("SindriURL = %q, want empty", cfg.Admission.SindriURL)
	}
}

func TestAdmission_RequireNamesTheFirstMissingField(t *testing.T) {
	full := "admission:\n  sindriUrl: https://s.example\n  tokenFile: /t\n  tls: { certFile: /c, keyFile: /k }\n"
	cfg, err := config.Parse([]byte(full), "full.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Admission.Require(); err != nil {
		t.Fatalf("Require on a complete section: %v", err)
	}
	for _, tc := range []struct{ name, drop, want string }{
		{"SindriURL", "  sindriUrl: https://s.example\n", "admission.sindriUrl"},
		{"TokenFile", "  tokenFile: /t\n", "admission.tokenFile"},
		{"CertFile", "  tls: { certFile: /c, keyFile: /k }\n", "admission.tls.certFile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := config.Parse([]byte(strings.Replace(full, tc.drop, "", 1)), "x.yaml")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Admission.Require(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Require = %v, want an error naming %s", err, tc.want)
			}
		})
	}
	c, _ := config.Parse([]byte("admission:\n  sindriUrl: https://s.example\n  tokenFile: /t\n  tls: { certFile: /c }\n"), "x.yaml")
	if err := c.Admission.Require(); err == nil || !strings.Contains(err.Error(), "admission.tls.keyFile") {
		t.Errorf("Require = %v, want an error naming admission.tls.keyFile", err)
	}
}

func TestAdmission_LoadRejectsAMalformedValue(t *testing.T) {
	for name, body := range map[string]string{
		"sindriUrl not a URL":      "admission:\n  sindriUrl: sindri\n",
		"sindriUrl has credential": "admission:\n  sindriUrl: http://u:p@sindri\n",
		"registry with a path":     "admission:\n  registries: [sindri.example/team]\n",
		"cluster with a space":     "admission:\n  cluster: prod eu\n",
		"cluster too long":         "admission:\n  cluster: " + strings.Repeat("a", 254) + "\n",
		"unknown key":              "admission:\n  nope: 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Parse([]byte(body), "x.yaml"); err == nil {
				t.Error("Parse succeeded, want an error")
			}
		})
	}
}
