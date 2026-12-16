package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/model"
)

// ignoreSource drops error locations from comparisons: where a document was
// written is not part of the state it describes.
var ignoreSource = cmp.Options{
	cmpopts.IgnoreFields(config.Repository{}, "Source"),
	cmpopts.IgnoreFields(config.Lifecycle{}, "Source"),
	cmpopts.IgnoreFields(config.OrgPolicy{}, "Source"),
}

// The desugaring guarantee of ADR 7 for the desired-state sections: the
// short form in one sindri.yaml and the long form in a manifest directory load
// into identical trees. If this fails, the two spellings have become two
// parsers. Do not relax it; fix whichever side drifted.
func TestManifests_ShortAndLongFormsAreIdentical(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "testdata", "config", "sindri.yaml"))
	if err != nil {
		t.Fatalf("loading the short form: %v", err)
	}
	if cfg.Desired == nil {
		t.Fatal("the short form produced no desired state")
	}
	long, err := config.LoadManifests(filepath.Join("..", "..", "testdata", "manifests"))
	if err != nil {
		t.Fatalf("loading the long form: %v", err)
	}
	if diff := cmp.Diff(long, cfg.Desired, ignoreSource); diff != "" {
		t.Fatalf("short and long forms differ (-long +short):\n%s", diff)
	}
}

// The expanded form is itself valid long form, and reads back unchanged. That
// is what makes `config show --expanded` a way to learn the explicit form
// rather than a lossy summary.
func TestMarshalManifests_RoundTrips(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "testdata", "config", "sindri.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := config.MarshalManifests(cfg.Desired)
	if err != nil {
		t.Fatal(err)
	}
	back, err := config.ParseManifests(raw, "expanded.yaml")
	if err != nil {
		t.Fatalf("expanded output does not load:\n%s\n%v", raw, err)
	}
	if diff := cmp.Diff(cfg.Desired, back, ignoreSource); diff != "" {
		t.Fatalf("round trip changed the tree (-before +after):\n%s", diff)
	}
}

func TestDesugar_InfersTypesAndProtocols(t *testing.T) {
	cfg := mustParse(t, `
repos:
  internal: { protocol: pypi }
  pypi:     { upstream: pypi }
  python:   { members: [internal, pypi] }
`)
	got := map[string]config.RepositorySpec{}
	for _, r := range cfg.Desired.Repositories {
		got[r.Name] = r.Spec
	}
	want := map[string]config.RepositorySpec{
		"internal": {Type: model.RepoTypeHosted, Protocol: model.ProtocolPyPI},
		"pypi": {Type: model.RepoTypeProxy, Protocol: model.ProtocolPyPI, Upstream: &config.Upstream{
			URL: "https://pypi.org/simple", TTL: config.Duration(time.Hour), NegativeTTL: config.Duration(5 * time.Minute),
		}},
		"python": {Type: model.RepoTypeVirtual, Protocol: model.ProtocolPyPI, Members: []config.MemberRef{
			{Ref: "hosted/internal"}, {Ref: "proxy/pypi"},
		}},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("desugared specs differ (-want +got):\n%s", diff)
	}
}

// Precedence for a proxy's upstream, lowest first: preset, defaults.proxy,
// then the repository's own object.
func TestDesugar_UpstreamPrecedence(t *testing.T) {
	cfg := mustParse(t, `
credentials:
  mirror: { username: u, password: p }
defaults:
  proxy: { ttl: 10m, credentials: mirror }
repos:
  a: { upstream: pypi }
  b: { upstream: { preset: pypi, ttl: 2m } }
  c: { protocol: oci, upstream: { url: https://registry.example.com, negativeTtl: 1m } }
`)
	got := map[string]config.Upstream{}
	for _, r := range cfg.Desired.Repositories {
		got[r.Name] = *r.Spec.Upstream
	}
	want := map[string]config.Upstream{
		"a": {URL: "https://pypi.org/simple", TTL: config.Duration(10 * time.Minute), NegativeTTL: config.Duration(5 * time.Minute), Credentials: "mirror"},
		"b": {URL: "https://pypi.org/simple", TTL: config.Duration(2 * time.Minute), NegativeTTL: config.Duration(5 * time.Minute), Credentials: "mirror"},
		"c": {URL: "https://registry.example.com", TTL: config.Duration(10 * time.Minute), NegativeTTL: config.Duration(time.Minute), Credentials: "mirror"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("upstreams differ (-want +got):\n%s", diff)
	}
}

func TestDesugar_Rejects(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string // substrings the operator needs to see, beyond the file name
	}{
		{
			name:  "MembersAndUpstream",
			input: "repos:\n  a: { protocol: pypi }\n  bad:\n    members: [a]\n    upstream: pypi\n",
			want:  []string{"sindri.yaml:5:", "repos.bad", "both members (line 4) and upstream (line 5)"},
		},
		{
			name: "VirtualMembersDisagreeOnProtocol",
			input: "repos:\n  py: { protocol: pypi }\n  img: { protocol: oci }\n" +
				"  mixed:\n    members: [py, img]\n",
			want: []string{"sindri.yaml:5:", "repos.mixed.members", "py is pypi, img is oci"},
		},
		{
			name:  "ExplicitTypeContradictsInference",
			input: "repos:\n  a: { type: hosted, upstream: pypi }\n",
			want:  []string{"repos.a.type", "upstream makes it proxy"},
		},
		{
			name:  "HostedWithoutProtocol",
			input: "repos:\n  a: {}\n",
			want:  []string{"repos.a.protocol", "needs a protocol"},
		},
		{
			name:  "UnknownPreset",
			input: "repos:\n  a: { upstream: pypy }\n",
			want:  []string{"repos.a.upstream", `"pypy" is not a preset`},
		},
		{
			name:  "PresetForUnservedProtocol",
			input: "repos:\n  a: { upstream: maven-central }\n",
			want:  []string{"repos.a.upstream", "this build does not serve"},
		},
		{
			name:  "UnknownMember",
			input: "repos:\n  v: { members: [ghost] }\n",
			want:  []string{"repos.v.members[0]", `"ghost" is not declared`},
		},
		{
			name:  "BareNumberTTL",
			input: "repos:\n  p: { upstream: { preset: pypi, ttl: 3600 } }\n",
			want:  []string{"repos.p.upstream.ttl", "needs a unit"},
		},
		{
			name:  "UnknownRepoKey",
			input: "repos:\n  a: { protocol: pypi, mebers: [x] }\n",
			want:  []string{"repos.a", `unknown field "mebers"`},
		},
		{
			name:  "GateOnUndeclaredStage",
			input: "lifecycle:\n  stages: [dev]\n  gates:\n    prod: [sbom]\n",
			want:  []string{"sindri.yaml:4:", "lifecycle.gates.prod", "does not declare"},
		},
		{
			name:  "ScanGateUnknownKey",
			input: "lifecycle:\n  stages: [dev]\n  gates:\n    dev:\n      - scan: {maxSeverity: high, zzz: 1}\n",
			want:  []string{"sindri.yaml:5:", "lifecycle.gates.dev[0].scan", `unknown field "zzz", expected one of: maxSeverity`},
		},
		{
			name:  "GateMappingUnknownKey",
			input: "lifecycle:\n  stages: [dev]\n  gates:\n    dev:\n      - {sca: {maxSeverity: high}}\n",
			want:  []string{"sindri.yaml:5:", `unknown field "sca", expected one of: scan`},
		},
		{
			name:  "ScanGateUnknownSeverity",
			input: "lifecycle:\n  stages: [dev]\n  gates:\n    dev:\n      - scan: {maxSeverity: severe}\n",
			want:  []string{"sindri.yaml:5:", "lifecycle.gates.dev[0].scan.maxSeverity", `unknown severity "severe", expected one of: critical, high, medium, low`},
		},
		{
			name:  "ScanGateWithoutSeverity",
			input: "lifecycle:\n  stages: [dev]\n  gates:\n    dev:\n      - scan: {}\n",
			want:  []string{"lifecycle.gates.dev[0].scan", "must set maxSeverity"},
		},
		{
			name:  "TwoScanGatesOnOneStage",
			input: "lifecycle:\n  stages: [dev]\n  gates:\n    dev:\n      - scan: {maxSeverity: high}\n      - scan: {maxSeverity: low}\n",
			want:  []string{"sindri.yaml:6:", "lifecycle.gates.dev[1].scan", "one scan rule"},
		},
		{
			name:  "ScanGateInBothPlaces",
			input: "lifecycle:\n  stages:\n    - {name: dev, gates: [{scan: {maxSeverity: high}}]}\n  gates:\n    dev: [{scan: {maxSeverity: low}}]\n",
			want:  []string{"lifecycle.gates.dev", "write them in one place"},
		},
		{
			name:  "HostedDefaultsTakeNoTTL",
			input: "defaults:\n  hosted: { ttl: 1h }\n",
			want:  []string{"defaults.hosted", `unknown field "ttl"`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.input), "sindri.yaml")
			if err == nil {
				t.Fatalf("Parse accepted:\n%s", tc.input)
			}
			for _, w := range append([]string{"sindri.yaml"}, tc.want...) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not mention %q", err, w)
				}
			}
		})
	}
}

// Every mistake is reported in one pass, so a pull request is fixed in one
// round trip.
func TestDesugar_ReportsEveryError(t *testing.T) {
	_, err := config.Parse([]byte("repos:\n  a: {}\n  b: { upstream: nope }\n"), "sindri.yaml")
	if got := len(config.AsErrors(err)); got != 2 {
		t.Fatalf("got %d errors, want 2: %v", got, err)
	}
}

func TestLoadManifests_Rejects(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"LongFormScanGateUnknownSeverity", "kind: Lifecycle\nspec:\n  stages:\n    - name: p\n      gates: [{scan: {maxSeverity: severe}}]\n", []string{"Lifecycle.spec.stages[0].gates[0].scan.maxSeverity", `unknown severity "severe"`}},
		{"LongFormTwoScanGates", "kind: Lifecycle\nspec:\n  stages:\n    - name: p\n      gates: [{scan: {maxSeverity: high}}, {scan: {maxSeverity: low}}]\n", []string{"gates[1].scan", "one scan rule"}},
		{"MissingKind", "metadata: { name: a }\n", []string{"needs a kind"}},
		{"UnknownKind", "kind: Repo\n", []string{`"Repo" is not a kind`}},
		{"MissingType", "kind: Repository\nmetadata: { name: a }\nspec: { protocol: oci }\n", []string{"Repository[a].spec.type", "is required"}},
		{"UnknownSpecField", "kind: Repository\nmetadata: { name: a }\nspec: { type: hosted, protocol: oci, upstrem: x }\n", []string{`unknown field "upstrem"`}},
		{"TwoLifecycles", "kind: Lifecycle\nspec: { stages: [] }\n---\nkind: Lifecycle\nspec: { stages: [] }\n", []string{"declared twice"}},
		{"BadMode", "kind: OrgPolicy\nspec: { mode: anarchy }\n", []string{"OrgPolicy.spec.mode"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ParseManifests([]byte(tc.input), "m.yaml")
			if err == nil {
				t.Fatalf("accepted:\n%s", tc.input)
			}
			for _, w := range append([]string{"m.yaml"}, tc.want...) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not mention %q", err, w)
				}
			}
		})
	}
}

func TestLoadManifests_NamespacedNames(t *testing.T) {
	m, err := config.ParseManifests([]byte(`
kind: Repository
metadata: { name: python, namespace: payments }
spec: { type: virtual, protocol: pypi, members: [{ ref: hosted/internal }] }
`), "m.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Repositories[0].FullName(); got != "payments/python" {
		t.Fatalf("FullName = %q, want payments/python", got)
	}
}

// Anchors and merge keys are the sanctioned alternative to `extends:`.
func TestDesugar_AnchorsStandInForExtends(t *testing.T) {
	cfg := mustParse(t, `
repos:
  a: &py { protocol: pypi, read: [team:x] }
  b: { <<: *py, write: [team:y] }
`)
	b := cfg.Desired.Repositories[1]
	if b.Spec.Protocol != model.ProtocolPyPI || len(b.Spec.Access.Read) != 1 || b.Spec.Access.Write[0] != "team:y" {
		t.Fatalf("merge key not applied: %+v", b.Spec)
	}
}

func TestShow_RedactsSecrets(t *testing.T) {
	t.Setenv("M7_SECRET", "hunter2-upstream")
	cfg := mustParse(t, `
database: postgres://sindri:dbpass-123@db:5432/sindri
auth:
  static_token: bootstrap-secret-xyz
  oidc: { issuer: https://idp.example.com, clientId: sindri, clientSecret: oidc-secret-abc }
credentials:
  mirror:
    username: robot
    password: ${M7_SECRET}
  npm-private:
    token: npm-token-abc
`)
	raw, err := config.MarshalServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	for _, secret := range []string{"hunter2-upstream", "dbpass-123", "bootstrap-secret-xyz", "oidc-secret-abc", "robot", "npm-token-abc"} {
		if strings.Contains(out, secret) {
			t.Errorf("config show printed %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "mirror") {
		t.Errorf("config show hid the credential's name, which is not a secret:\n%s", out)
	}
	if !strings.Contains(out, "npm-private") {
		t.Errorf("config show hid the token credential's name:\n%s", out)
	}
	if cfg.Credentials["npm-private"].Token != "npm-token-abc" || cfg.Credentials["npm-private"].Password != "" {
		t.Error("redacting for display changed the loaded token credential")
	}
	if strings.Count(out, "\n    token: <redacted>") != 1 || strings.Count(out, "password: <redacted>") != 1 {
		t.Errorf("config show should redact one token and one password:\n%s", out)
	}
	if cfg.Credentials["mirror"].Password != "hunter2-upstream" {
		t.Error("redacting for display changed the loaded configuration")
	}
}

func TestLooksLikeManifests(t *testing.T) {
	if !config.LooksLikeManifests([]byte("# c\nkind: Repository\n")) {
		t.Error("an enveloped document was not recognised")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "config", "sindri.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if config.LooksLikeManifests(raw) {
		t.Error("sindri.yaml was taken for manifests")
	}
}

func TestAsErrors_KeepsLocations(t *testing.T) {
	_, err := config.Parse([]byte("repos:\n  a: {}\n"), "f.yaml")
	es := config.AsErrors(err)
	var fe *config.FieldError
	if len(es) != 1 || !errors.As(es[0], &fe) || fe.File != "f.yaml" || fe.Line != 2 {
		t.Fatalf("location lost: %#v", es)
	}
}

func mustParse(t *testing.T, input string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(input), "sindri.yaml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

// shopManifest is one repository document, enough to tell a file read twice.
const shopManifest = `kind: Repository
metadata:
  name: shop
spec:
  type: hosted
  protocol: oci
`

func TestLoadManifests_ConfigMapMountReadsEachFileOnce(t *testing.T) {
	// The shape the kubelet gives a mounted ConfigMap: the data lives in a
	// timestamped hidden directory, ..data points at it, and each key is a
	// symlink through ..data. Reading both the symlink and the hidden
	// directory would declare every repository twice.
	mount := t.TempDir()
	if err := os.Mkdir(filepath.Join(mount, "..2026_12_16_10_00_00.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "..2026_12_16_10_00_00.1", "shop.yaml"), []byte(shopManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..2026_12_16_10_00_00.1", filepath.Join(mount, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..data", "shop.yaml"), filepath.Join(mount, "shop.yaml")); err != nil {
		t.Fatal(err)
	}

	m, err := config.LoadManifests(mount)
	if err != nil {
		t.Fatalf("LoadManifests(ConfigMap mount): %v", err)
	}
	if len(m.Repositories) != 1 || m.Repositories[0].Name != "shop" {
		t.Fatalf("repositories = %+v, want shop once", m.Repositories)
	}
}

func TestLoadManifests_HiddenDirectories(t *testing.T) {
	tests := []struct {
		name string
		// root is the directory handed to LoadManifests, relative to a temp dir.
		root string
		// file is where the manifest sits, relative to the root.
		file string
		want int
	}{
		{name: "a hidden root is still read", root: ".manifests", file: "shop.yaml", want: 1},
		{name: "a nested directory is read", root: "manifests", file: "team/shop.yaml", want: 1},
		{name: "a hidden directory below the root is skipped", root: "manifests", file: ".git/shop.yaml", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			path := filepath.Join(base, tt.root, tt.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(shopManifest), 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.want == 0 {
				// Something visible, so the directory is not empty.
				other := strings.Replace(shopManifest, "shop", "other", 1)
				if err := os.WriteFile(filepath.Join(base, tt.root, "other.yaml"), []byte(other), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m, err := config.LoadManifests(filepath.Join(base, tt.root))
			if err != nil {
				t.Fatalf("LoadManifests: %v", err)
			}
			shops := 0
			for _, r := range m.Repositories {
				if r.Name == "shop" {
					shops++
				}
			}
			if shops != tt.want {
				t.Errorf("shop declared %d times, want %d", shops, tt.want)
			}
		})
	}

	t.Run("a root of dot is read", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "shop.yaml"), []byte(shopManifest), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		m, err := config.LoadManifests(".")
		if err != nil {
			t.Fatalf("LoadManifests(.): %v", err)
		}
		if len(m.Repositories) != 1 {
			t.Errorf("repositories = %d, want 1", len(m.Repositories))
		}
	})
}
