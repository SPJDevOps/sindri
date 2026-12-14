//go:build integration

package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/spj/sindri/internal/config"
)

// admissionArgs are the values an enabled webhook needs, on top of the
// storage the base chart needs.
var admissionArgs = []string{"--set", "config.storage=s3://b",
	"--set", "admission.enabled=true", "--set", "admission.tokenSecret.name=sindri-admission-token"}

// renderDocs decodes every rendered object as a generic map, by kind/name.
func renderDocs(t *testing.T, out string) map[string]map[string]any {
	t.Helper()
	docs := map[string]map[string]any{}
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return docs
			}
			t.Fatalf("decoding the rendered chart: %v\n%s", err, out)
		}
		if doc == nil {
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		kind, _ := doc["kind"].(string)
		docs[kind+"/"+name] = doc
	}
}

// field reads a nested value from a generic document, or nil.
func field(doc map[string]any, keys ...string) any {
	var cur any = doc
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

func TestChartAdmission_RendersNothingByDefault(t *testing.T) {
	objs, out, err := renderChart(t, "--set", "config.storage=s3://b")
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	for key := range objs {
		if strings.Contains(key, "admission") {
			t.Errorf("rendered %s without admission.enabled", key)
		}
	}
	if strings.Contains(out, "WebhookConfiguration") {
		t.Errorf("rendered a webhook configuration without admission.enabled:\n%s", out)
	}
}

func TestChartAdmission_RefusesWhatCannotRun(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no token Secret", []string{"--set", "config.storage=s3://b", "--set", "admission.enabled=true"}, "admission.tokenSecret.name is required"},
		{"cert-manager without an issuer", append([]string{"--set", "admission.certManager.enabled=true"}, admissionArgs...), "admission.certManager.issuerRef.name is required"},
		{"no replicas", append([]string{"--set", "admission.replicaCount=0"}, admissionArgs...), "schema"},
		{"a misspelled value", append([]string{"--set", "admission.tokenSecrett=x"}, admissionArgs...), "schema"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, out, err := renderChart(t, tc.args...)
			if err == nil {
				t.Fatalf("rendered, want a refusal mentioning %q", tc.want)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("refused for another reason, want %q:\n%s", tc.want, out)
			}
		})
	}
}

func TestChartAdmission_WebhooksFailClosedAndSkipTheirOwnNamespace(t *testing.T) {
	_, out, err := renderChart(t, append([]string{"--namespace", "sindri"}, admissionArgs...)...)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	docs := renderDocs(t, out)
	for _, tc := range []struct{ key, hook, path string }{
		{"MutatingWebhookConfiguration/s-sindri-admission-sindri", "mutate.admission.sindri.dev", "/mutate"},
		{"ValidatingWebhookConfiguration/s-sindri-admission-sindri", "validate.admission.sindri.dev", "/validate"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			doc, ok := docs[tc.key]
			if !ok {
				t.Fatalf("%s not rendered", tc.key)
			}
			hooks, _ := doc["webhooks"].([]any)
			if len(hooks) != 1 {
				t.Fatalf("%d webhooks, want 1", len(hooks))
			}
			hook, _ := hooks[0].(map[string]any)
			if got := field(hook, "name"); got != tc.hook {
				t.Errorf("webhook name %v, want %s", got, tc.hook)
			}
			if got := field(hook, "failurePolicy"); got != "Fail" {
				t.Errorf("failurePolicy %v, want Fail", got)
			}
			if got := field(hook, "sideEffects"); got != "None" {
				t.Errorf("sideEffects %v, want None", got)
			}
			if got := field(hook, "clientConfig", "service", "path"); got != tc.path {
				t.Errorf("path %v, want %s", got, tc.path)
			}
			if got, _ := field(hook, "clientConfig", "caBundle").(string); got == "" {
				t.Error("caBundle is empty: the API server could not verify the webhook")
			}
			if got := field(hook, "timeoutSeconds"); got != 10 {
				t.Errorf("timeoutSeconds %v, want 10", got)
			}
			if got := field(hook, "matchPolicy"); got != "Equivalent" {
				t.Errorf("matchPolicy %v, want Equivalent", got)
			}
			if got := field(hook, "admissionReviewVersions"); !reflect.DeepEqual(got, []any{"v1"}) {
				t.Errorf("admissionReviewVersions %v, want [v1]", got)
			}
			wantReinvoke := any(nil)
			if tc.path == "/mutate" {
				wantReinvoke = "IfNeeded"
			}
			if got := field(hook, "reinvocationPolicy"); got != wantReinvoke {
				t.Errorf("reinvocationPolicy %v, want %v", got, wantReinvoke)
			}
			wantRules := []any{
				map[string]any{"apiGroups": []any{""}, "apiVersions": []any{"v1"},
					"operations": []any{"CREATE", "UPDATE"}, "resources": []any{"pods"}},
				map[string]any{"apiGroups": []any{""}, "apiVersions": []any{"v1"},
					"operations": []any{"UPDATE"}, "resources": []any{"pods/ephemeralcontainers"}},
			}
			if got := field(hook, "rules"); !reflect.DeepEqual(got, wantRules) {
				t.Errorf("rules %v, want %v: a pod's images can change by UPDATE", got, wantRules)
			}
			exprs, _ := field(hook, "namespaceSelector", "matchExpressions").([]any)
			var haveExists, haveNotIn bool
			for _, e := range exprs {
				expr, _ := e.(map[string]any)
				switch field(expr, "operator") {
				case "Exists":
					haveExists = field(expr, "key") == "sindri.dev/environment"
				case "NotIn":
					vals, _ := field(expr, "values").([]any)
					haveNotIn = field(expr, "key") == "kubernetes.io/metadata.name" &&
						len(vals) == 2 && vals[0] == "sindri" && vals[1] == "kube-system"
				}
			}
			if !haveExists || !haveNotIn {
				t.Errorf("namespaceSelector %v must require the environment label and exclude sindri and kube-system", exprs)
			}
		})
	}
	if got := field(docs["MutatingWebhookConfiguration/s-sindri-admission-sindri"], "webhooks"); got == nil {
		t.Fatal("no mutating webhook")
	}
	if _, ok := docs["PodDisruptionBudget/s-sindri-admission"]; !ok {
		t.Error("no PodDisruptionBudget for the webhook")
	}
	if got := field(docs["PodDisruptionBudget/s-sindri-admission"], "spec", "minAvailable"); got != 1 {
		t.Errorf("minAvailable %v, want 1", got)
	}
	if got := field(docs["Service/s-sindri-admission"], "spec", "ports"); got == nil {
		t.Error("no webhook Service")
	}
	if got := field(docs["Deployment/s-sindri-admission"], "spec", "template", "spec", "automountServiceAccountToken"); got != true {
		t.Errorf("automountServiceAccountToken %v, want true: the webhook reads namespaces through it", got)
	}
}

func TestChartAdmission_CertManagerInjectsTheCAInsteadOfEmbeddingOne(t *testing.T) {
	_, out, err := renderChart(t, append([]string{"--namespace", "sindri",
		"--set", "admission.certManager.enabled=true", "--set", "admission.certManager.issuerRef.name=ca"}, admissionArgs...)...)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	docs := renderDocs(t, out)
	if _, ok := docs["Certificate/s-sindri-admission"]; !ok {
		t.Error("no Certificate")
	}
	if _, ok := docs["Secret/s-sindri-admission-tls"]; ok {
		t.Error("rendered a generated TLS Secret next to cert-manager's")
	}
	for _, key := range []string{
		"MutatingWebhookConfiguration/s-sindri-admission-sindri",
		"ValidatingWebhookConfiguration/s-sindri-admission-sindri",
	} {
		doc := docs[key]
		if got := field(doc, "metadata", "annotations", "cert-manager.io/inject-ca-from"); got != "sindri/s-sindri-admission" {
			t.Errorf("%s: inject-ca-from %v, want sindri/s-sindri-admission", key, got)
		}
		hooks, _ := doc["webhooks"].([]any)
		hook, _ := hooks[0].(map[string]any)
		if got := field(hook, "clientConfig", "caBundle"); got != nil {
			t.Errorf("%s: caBundle %v, want none: cainjector fills it", key, got)
		}
	}
}

func TestChartAdmission_ConfigMapHoldsOnlyTheAdmissionSection(t *testing.T) {
	_, out, err := renderChart(t, append([]string{"--namespace", "sindri",
		"--set", "admission.cluster=prod-eu", "--set", "admission.registries={registry.example.com}",
		"--set", "admission.tokenSecret.key=pat"}, admissionArgs...)...)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	cm := renderDocs(t, out)["ConfigMap/s-sindri-admission"]
	data, _ := field(cm, "data", "sindri.yaml").(string)
	if data == "" {
		t.Fatalf("no sindri.yaml in the admission ConfigMap:\n%s", out)
	}
	var sections map[string]any
	if err := yaml.Unmarshal([]byte(data), &sections); err != nil {
		t.Fatal(err)
	}
	if len(sections) != 1 || sections["admission"] == nil {
		t.Fatalf("sections %v, want only admission", sections)
	}
	file := filepath.Join(t.TempDir(), "sindri.yaml")
	if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(file)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	a := cfg.Admission
	if err := a.Require(); err != nil {
		t.Errorf("the rendered section lacks what sindri admission needs: %v", err)
	}
	if a.SindriURL != "http://s-sindri.sindri.svc:8080" {
		t.Errorf("sindriUrl %q, want the release's in-cluster Service", a.SindriURL)
	}
	if a.TokenFile != "/var/run/sindri-admission/token/pat" {
		t.Errorf("tokenFile %q, want the key under the token mount", a.TokenFile)
	}
	if a.Cluster != "prod-eu" || len(a.Registries) != 1 || a.Registries[0] != "registry.example.com" {
		t.Errorf("cluster %q registries %v, want prod-eu and registry.example.com", a.Cluster, a.Registries)
	}
}

func TestChartAdmission_PodDisruptionBudgetNeedsMoreThanOneReplica(t *testing.T) {
	for name, tc := range map[string]struct {
		replicas string
		want     bool
	}{
		"one replica renders none, so a drain is not blocked": {"1", false},
		"two replicas render one":                             {"2", true},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"--set", "admission.replicaCount=" + tc.replicas}, admissionArgs...)
			_, out, err := renderChart(t, args...)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, out)
			}
			_, got := renderDocs(t, out)["PodDisruptionBudget/s-sindri-admission"]
			if got != tc.want {
				t.Errorf("PodDisruptionBudget rendered = %v, want %v", got, tc.want)
			}
		})
	}
}
