package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"
)

// Admission configures `sindri admission`, the Kubernetes admission webhook
// (SIN-40). It is a server-level section with no manifest form: where the
// webhook reaches Sindri and which certificate it serves are operator
// concerns. `serve` ignores it. A file holding only this section loads, and
// the fields marked required are checked when `sindri admission` starts.
type Admission struct {
	// Where the webhook reaches Sindri, usually the in-cluster Service, for
	// example `http://sindri.sindri.svc:5000`. An absolute `http` or `https`
	// URL without credentials. Required by `sindri admission`.
	SindriURL string `yaml:"sindriUrl"`
	// File holding a machine token with read access to every repository the
	// webhook decides about. It is read again on every request, so a mounted
	// Secret can rotate in place. Required by `sindri admission`.
	TokenFile string `yaml:"tokenFile"`
	// Image hosts (`host` or `host:port`) that mean "this Sindri". Pods name
	// Sindri by its public host while the webhook reaches it through the
	// Service, so the two usually differ. Empty means the host of `sindriUrl`.
	Registries []string `yaml:"registries"`
	// Name of this cluster, recorded with each decision so the decision log
	// says where a question came from. Optional.
	Cluster string `yaml:"cluster"`
	// The namespace label that names its environment. A namespace without it
	// is not decided about.
	EnvironmentLabel string `yaml:"environmentLabel"`
	// Address the webhook serves TLS on.
	Listen string `yaml:"listen"`
	// The certificate and key the webhook serves, and optionally the CA that
	// identifies its caller. Each file is re-read when it changes, so a
	// rotated certificate needs no restart.
	TLS AdmissionTLS `yaml:"tls"`
	// Address the plain-HTTP `/metrics` endpoint is served on.
	MetricsListen string `yaml:"metricsListen"`
}

// AdmissionTLS is the certificate the webhook serves.
type AdmissionTLS struct {
	// Path to the PEM certificate chain. Required by `sindri admission`.
	CertFile string `yaml:"certFile"`
	// Path to the PEM private key. Required by `sindri admission`.
	KeyFile string `yaml:"keyFile"`
	// Path to a PEM file with the certificate of the CA that signs the
	// Kubernetes API server's client certificate. When set, the webhook
	// refuses `/mutate` and `/validate` calls that do not present a
	// certificate from this CA, with a 403. `/healthz` stays open for
	// kubelet probes. The file is re-read when it changes, so a CA can be
	// rotated by holding the old and the new certificate together. Unset
	// means every caller is accepted. Optional.
	ClientCAFile string `yaml:"clientCAFile"`
	// Names a client certificate must carry, as its common name or one of
	// its DNS names, exactly and without wildcards. Set it when the CA signs
	// more than the API server's certificate: any certificate from the CA
	// passes otherwise. Needs `clientCAFile`. Empty means any certificate
	// from the CA. Optional.
	ClientNames []string `yaml:"clientNames"`
}

// Defaults of the admission section.
const (
	DefaultAdmissionEnvironmentLabel = "sindri.dev/environment"
	DefaultAdmissionListen           = ":8443"
	DefaultAdmissionMetricsListen    = ":9090"
)

func defaultAdmission() Admission {
	return Admission{
		EnvironmentLabel: DefaultAdmissionEnvironmentLabel,
		Listen:           DefaultAdmissionListen,
		MetricsListen:    DefaultAdmissionMetricsListen,
	}
}

// UnmarshalYAML accepts only the mapping.
func (a *Admission) UnmarshalYAML(node *yaml.Node) error {
	type raw Admission
	return strictDecode(node, (*raw)(a))
}

// UnmarshalYAML accepts only the mapping.
func (t *AdmissionTLS) UnmarshalYAML(node *yaml.Node) error {
	type raw AdmissionTLS
	return strictDecode(node, (*raw)(t))
}

func (a *Admission) applyDefaults() {
	d := defaultAdmission()
	if a.EnvironmentLabel == "" {
		a.EnvironmentLabel = d.EnvironmentLabel
	}
	if a.Listen == "" {
		a.Listen = d.Listen
	}
	if a.MetricsListen == "" {
		a.MetricsListen = d.MetricsListen
	}
}

// validate checks what is written. What is missing is Require's business, so a
// file for `serve` need not carry the section.
func (a *Admission) validate() error {
	if a.SindriURL != "" {
		u, err := url.Parse(a.SindriURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("admission.sindriUrl: must be an absolute http or https URL")
		}
		if u.User != nil {
			return errors.New("admission.sindriUrl: must not contain credentials")
		}
	}
	for _, r := range a.Registries {
		if r == "" || strings.ContainsAny(r, "/@ \t\r\n") {
			return fmt.Errorf("admission.registries: %q is not a host or host:port", r)
		}
	}
	if len(a.TLS.ClientNames) > 0 && a.TLS.ClientCAFile == "" {
		return errors.New("admission.tls.clientNames: needs admission.tls.clientCAFile, because names are checked on certificates from that CA")
	}
	for _, n := range a.TLS.ClientNames {
		if n == "" || strings.ContainsAny(n, " \t\r\n") {
			return fmt.Errorf("admission.tls.clientNames: %q is not a name; it must be non-empty and contain no whitespace", n)
		}
	}
	return validateCluster(a.Cluster)
}

// validateCluster applies the decision API's rule for the cluster name, so a
// typo fails at start instead of refusing every pod with a 400 from Sindri.
func validateCluster(cluster string) error {
	if len(cluster) > 253 {
		return errors.New("admission.cluster: must be at most 253 characters")
	}
	for _, r := range cluster {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/", r)
		if !ok {
			return fmt.Errorf("admission.cluster: %q is not allowed; use letters, digits and - _ . : /", r)
		}
	}
	return nil
}

// Require reports the first field `sindri admission` cannot run without.
func (a *Admission) Require() error {
	switch {
	case a.SindriURL == "":
		return errors.New("admission.sindriUrl: required by sindri admission")
	case a.TokenFile == "":
		return errors.New("admission.tokenFile: required by sindri admission")
	case a.TLS.CertFile == "":
		return errors.New("admission.tls.certFile: required by sindri admission")
	case a.TLS.KeyFile == "":
		return errors.New("admission.tls.keyFile: required by sindri admission")
	}
	return nil
}
