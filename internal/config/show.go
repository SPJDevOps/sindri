package config

import (
	"bytes"
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/spj/sindri/internal/model"
)

// Redacted is what `config show` prints in place of a secret.
const Redacted = model.Redacted

// RedactedCopy returns the server sections with every secret replaced, for
// printing. A secret is never shown, even to the operator who wrote it: the
// output of `config show` ends up pasted into issues and chat (ADR 15).
func (c *Config) RedactedCopy() Config {
	out := *c
	out.Desired = nil
	out.Database.URL = c.Database.Redacted()
	out.PublicURL = RedactUserinfo(c.PublicURL)
	out.UI.DocsURL = RedactUserinfo(c.UI.DocsURL)
	out.Admission.SindriURL = RedactUserinfo(c.Admission.SindriURL)
	out.Storage.Endpoint = RedactUserinfo(c.Storage.Endpoint)
	out.Scanning.DBRepository = RedactUserinfo(c.Scanning.DBRepository)
	out.Scanning.JavaDBRepository = RedactUserinfo(c.Scanning.JavaDBRepository)
	if len(c.Notifications.Webhooks) > 0 {
		out.Notifications.Webhooks = make([]Webhook, len(c.Notifications.Webhooks))
		for i, w := range c.Notifications.Webhooks {
			// The path and query of a webhook URL commonly carry its token.
			w.URL = model.URLHost(w.URL)
			if w.Secret != "" {
				w.Secret = Redacted
			}
			out.Notifications.Webhooks[i] = w
		}
	}
	if out.Storage.SecretAccessKey != "" {
		out.Storage.SecretAccessKey = Redacted
	}
	if out.Storage.SessionToken != "" {
		out.Storage.SessionToken = Redacted
	}
	if out.Auth.StaticToken != "" {
		out.Auth.StaticToken = Redacted
	}
	if c.Auth.OIDC != nil {
		o := *c.Auth.OIDC
		if o.ClientSecret != "" {
			o.ClientSecret = Redacted
		}
		o.Issuer = RedactUserinfo(o.Issuer)
		o.RedirectURL = RedactUserinfo(o.RedirectURL)
		out.Auth.OIDC = &o
	}
	if len(c.Credentials) > 0 {
		out.Credentials = make(Credentials, len(c.Credentials))
		for name, cred := range c.Credentials {
			if cred.Username != "" {
				cred.Username = Redacted
			}
			if cred.Password != "" {
				cred.Password = Redacted
			}
			if cred.Token != "" {
				cred.Token = Redacted
			}
			out.Credentials[name] = cred
		}
	}
	return out
}

// RedactUserinfo replaces the credentials written into a URL or an image
// reference, as in https://user:pass@host or user:pass@registry/path. The
// whole userinfo goes, not only the password: a token is often written where
// the user name belongs. A value without credentials is returned unchanged.
// It is the one helper `show`, the UI and `diff` share (SIN-116).
func RedactUserinfo(s string) string { return model.RedactUserinfo(s) }

type docOut struct {
	Kind     string   `yaml:"kind"`
	Metadata *metaOut `yaml:"metadata,omitempty"`
	Spec     any      `yaml:"spec"`
}

type metaOut struct {
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace,omitempty"`
}

type repoSpecOut struct {
	Type      string        `yaml:"type"`
	Protocol  string        `yaml:"protocol"`
	Upstream  *upstreamOut  `yaml:"upstream,omitempty"`
	Members   []MemberRef   `yaml:"members,omitempty"`
	Access    *accessOut    `yaml:"access,omitempty"`
	Lifecycle *lifecycleOut `yaml:"lifecycle,omitempty"`
}

type upstreamOut struct {
	URL         string   `yaml:"url"`
	TTL         Duration `yaml:"ttl"`
	NegativeTTL Duration `yaml:"negativeTtl"`
	Credentials string   `yaml:"credentials,omitempty"`
	AllowGated  bool     `yaml:"allowGated,omitempty"`
}

type accessOut struct {
	Read  []string `yaml:"read,omitempty"`
	Write []string `yaml:"write,omitempty"`
}

type lifecycleOut struct {
	Stages []string `yaml:"stages"`
}

type orgPolicyOut struct {
	Mode           string            `yaml:"mode"`
	MandatoryRepos []mandatoryOut    `yaml:"mandatoryRepos,omitempty"`
	Namespaces     []namespaceOutDoc `yaml:"namespaces,omitempty"`
}

type mandatoryOut struct {
	Name   string `yaml:"name"`
	Locked bool   `yaml:"locked,omitempty"`
}

type namespaceOutDoc struct {
	Name   string   `yaml:"name"`
	Admins []string `yaml:"admins,omitempty"`
}

type stagesOut struct {
	Stages []stageOut `yaml:"stages"`
}

type stageOut struct {
	Name  string    `yaml:"name"`
	Gates []gateOut `yaml:"gates,omitempty"`
}

// gateOut writes an evidence gate as a bare string and a scan gate as a
// `scan` mapping, the spelling the loader reads.
type gateOut struct {
	evidence  string
	scan      *scanOut
	signature *signatureOut
}

type signatureOut struct {
	Identities []identityOut `yaml:"identities,omitempty"`
	Keys       []string      `yaml:"keys,omitempty"`
}

type identityOut struct {
	Issuer        string `yaml:"issuer"`
	Subject       string `yaml:"subject,omitempty"`
	SubjectRegExp string `yaml:"subjectRegExp,omitempty"`
}

type scanOut struct {
	MaxSeverity string `yaml:"maxSeverity"`
}

func (g gateOut) MarshalYAML() (any, error) {
	if g.signature != nil {
		return struct {
			Signature signatureOut `yaml:"signature"`
		}{*g.signature}, nil
	}
	if g.scan != nil {
		return struct {
			Scan scanOut `yaml:"scan"`
		}{*g.scan}, nil
	}
	return g.evidence, nil
}

// MarshalManifests renders the long form as a multi-document YAML stream,
// which LoadManifests reads back to the same tree. Credentials appear only by
// reference name; secrets are not part of Manifests at all.
func MarshalManifests(m *Manifests) ([]byte, error) {
	var docs []docOut
	if m.OrgPolicy != nil {
		p := orgPolicyOut{Mode: string(m.OrgPolicy.Mode)}
		for _, r := range m.OrgPolicy.MandatoryRepos {
			p.MandatoryRepos = append(p.MandatoryRepos, mandatoryOut(r))
		}
		for _, n := range m.OrgPolicy.Namespaces {
			p.Namespaces = append(p.Namespaces, namespaceOutDoc(n))
		}
		docs = append(docs, docOut{Kind: KindOrgPolicy, Spec: p})
	}
	if m.Lifecycle != nil {
		s := stagesOut{Stages: []stageOut{}}
		for _, st := range m.Lifecycle.Stages {
			o := stageOut{Name: st.Name}
			for _, g := range st.Gates {
				if g.Signature != nil {
					sig := &signatureOut{Keys: g.Signature.Keys}
					for _, id := range g.Signature.Identities {
						sig.Identities = append(sig.Identities, identityOut(id))
					}
					o.Gates = append(o.Gates, gateOut{signature: sig})
					continue
				}
				if g.Scan != nil {
					o.Gates = append(o.Gates, gateOut{scan: &scanOut{MaxSeverity: g.Scan.MaxSeverity}})
					continue
				}
				o.Gates = append(o.Gates, gateOut{evidence: string(g.Evidence)})
			}
			s.Stages = append(s.Stages, o)
		}
		docs = append(docs, docOut{Kind: KindLifecycle, Spec: s})
	}
	for _, r := range m.Repositories {
		spec := repoSpecOut{
			Type:     string(r.Spec.Type),
			Protocol: string(r.Spec.Protocol),
			Members:  r.Spec.Members,
		}
		if u := r.Spec.Upstream; u != nil {
			spec.Upstream = &upstreamOut{URL: RedactUserinfo(u.URL), TTL: u.TTL, NegativeTTL: u.NegativeTTL, Credentials: u.Credentials, AllowGated: u.AllowGated}
		}
		if len(r.Spec.Access.Read) > 0 || len(r.Spec.Access.Write) > 0 {
			spec.Access = &accessOut{Read: r.Spec.Access.Read, Write: r.Spec.Access.Write}
		}
		if r.Spec.Lifecycle != nil {
			stages := r.Spec.Lifecycle.Stages
			if stages == nil {
				stages = []string{}
			}
			spec.Lifecycle = &lifecycleOut{Stages: stages}
		}
		docs = append(docs, docOut{
			Kind:     KindRepository,
			Metadata: &metaOut{Name: r.Name, Namespace: r.Namespace},
			Spec:     spec,
		})
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, fmt.Errorf("rendering %s: %w", d.Kind, err)
		}
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("rendering manifests: %w", err)
	}
	return buf.Bytes(), nil
}

// MarshalServer renders the server sections, secrets redacted.
func MarshalServer(c *Config) ([]byte, error) {
	red := c.RedactedCopy()
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(red); err != nil {
		return nil, fmt.Errorf("rendering configuration: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("rendering configuration: %w", err)
	}
	return buf.Bytes(), nil
}
