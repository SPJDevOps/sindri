//go:build integration

package main

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// chartObject is the part of a rendered manifest these tests read.
type chartObject struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Replicas *int `yaml:"replicas"`
		Strategy struct {
			Type string `yaml:"type"`
		} `yaml:"strategy"`
		Selector struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		} `yaml:"selector"`
		// A Service's selector is a plain map.
		ServiceSelector map[string]string `yaml:"-"`
		Template        struct {
			Metadata struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
			Spec struct {
				Containers []struct {
					Args      []string `yaml:"args"`
					Lifecycle *struct {
						PreStop struct {
							Sleep struct {
								Seconds int `yaml:"seconds"`
							} `yaml:"sleep"`
						} `yaml:"preStop"`
					} `yaml:"lifecycle"`
				} `yaml:"containers"`
			} `yaml:"spec"`
		} `yaml:"template"`
	} `yaml:"spec"`
}

// renderChart runs helm template on charts/sindri with the three required
// values and args, returning the rendered objects by kind/name.
func renderChart(t *testing.T, args ...string) (map[string]chartObject, string, error) {
	t.Helper()
	h := newHelm(t)
	chart := filepath.Join("..", "..", "charts", "sindri")
	base := []string{"template", "s", chart,
		"--set", "config.database=x", "--set", "config.auth.static_token=y"}
	out, err := h.run("", append(base, args...)...)
	if err != nil {
		return nil, out, err
	}
	objects := map[string]chartObject{}
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var raw map[string]any
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding the rendered chart: %v\n%s", err, out)
		}
		if raw == nil {
			continue
		}
		doc, err := yaml.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		var o chartObject
		if err := yaml.NewDecoder(bytes.NewReader(doc)).Decode(&o); err != nil {
			t.Fatal(err)
		}
		if o.Kind == "Service" {
			var svc struct {
				Spec struct {
					Selector map[string]string `yaml:"selector"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal(doc, &svc); err != nil {
				t.Fatal(err)
			}
			o.Spec.ServiceSelector = svc.Spec.Selector
		}
		objects[o.Kind+"/"+o.Metadata.Name] = o
	}
	return objects, out, nil
}

// matches reports whether selector selects a pod with labels.
func matches(selector, labels map[string]string) bool {
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return len(selector) > 0
}

func TestChart_RefusesWhatCannotRun(t *testing.T) {
	fs := []string{"--set", "config.storage=/var/lib/sindri", "--set", "persistence.enabled=true"}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"several replicas on the filesystem backend", append(slices.Clone(fs), "--set", "replicaCount=2"), "need config.storage on the S3 backend"},
		{"a worker Deployment on the filesystem backend", append(slices.Clone(fs), "--set", "workerDeployment.enabled=true"), "need config.storage on the S3 backend"},
		{"a worker Deployment with the worker off", []string{"--set", "config.storage=s3://b", "--set", "workerDeployment.enabled=true", "--set", "config.worker.enabled=false"}, "needs config.worker.enabled"},
		{"no replicas", []string{"--set", "config.storage=s3://b", "--set", "replicaCount=0"}, "schema"},
		{"several replicas sharing a ReadWriteOnce volume", []string{"--set", "config.storage=s3://b", "--set", "persistence.enabled=true", "--set", "replicaCount=2"}, "need persistence.enabled false"},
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

func TestChart_StrategyFollowsTheBackend(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"S3 rolls", []string{"--set", "config.storage=s3://b"}, "RollingUpdate"},
		{"S3 in long form rolls", []string{"--set", "config.storage.backend=s3", "--set", "config.storage.bucket=b"}, "RollingUpdate"},
		{"the filesystem recreates", []string{"--set", "config.storage=/var/lib/sindri", "--set", "persistence.enabled=true"}, "Recreate"},
		{"S3 with a volume kept recreates", []string{"--set", "config.storage=s3://b", "--set", "persistence.enabled=true"}, "Recreate"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs, out, err := renderChart(t, tc.args...)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, out)
			}
			if got := objs["Deployment/s-sindri"].Spec.Strategy.Type; got != tc.want {
				t.Fatalf("strategy %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChart_OneReplicaByDefaultWithNoDisruptionBudget(t *testing.T) {
	objs, out, err := renderChart(t, "--set", "config.storage=s3://b")
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	d := objs["Deployment/s-sindri"]
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
		t.Fatalf("replicas %v, want 1", d.Spec.Replicas)
	}
	if args := d.Spec.Template.Spec.Containers[0].Args; slices.Contains(args, "--api-only") || slices.Contains(args, "--worker-only") {
		t.Fatalf("a lone process runs %v, want neither mode flag", args)
	}
	if _, ok := objs["PodDisruptionBudget/s-sindri"]; ok {
		t.Fatal("one replica rendered a PodDisruptionBudget, which would block every node drain")
	}
	if _, ok := objs["Deployment/s-sindri-worker"]; ok {
		t.Fatal("a worker Deployment rendered without workerDeployment.enabled")
	}
}

func TestChart_SplitModesWithSelectorsThatDoNotOverlap(t *testing.T) {
	objs, out, err := renderChart(t, "--set", "config.storage=s3://b",
		"--set", "replicaCount=3", "--set", "workerDeployment.enabled=true", "--set", "workerDeployment.replicaCount=2")
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	api, worker := objs["Deployment/s-sindri"], objs["Deployment/s-sindri-worker"]
	if worker.Kind == "" {
		t.Fatal("no worker Deployment")
	}
	if *api.Spec.Replicas != 3 || *worker.Spec.Replicas != 2 {
		t.Fatalf("replicas api %d worker %d, want 3 and 2", *api.Spec.Replicas, *worker.Spec.Replicas)
	}
	if args := api.Spec.Template.Spec.Containers[0].Args; !slices.Contains(args, "--api-only") {
		t.Fatalf("API pods run %v, want --api-only", args)
	}
	if args := worker.Spec.Template.Spec.Containers[0].Args; !slices.Contains(args, "--worker-only") {
		t.Fatalf("worker pods run %v, want --worker-only", args)
	}

	// The API selector is the one earlier charts shipped: a Deployment's
	// selector is immutable, so changing it would break helm upgrade.
	wantAPI := map[string]string{"app.kubernetes.io/name": "sindri", "app.kubernetes.io/instance": "s"}
	if got := api.Spec.Selector.MatchLabels; !maps.Equal(got, wantAPI) {
		t.Fatalf("API selector %v, want %v", got, wantAPI)
	}
	apiPod, workerPod := api.Spec.Template.Metadata.Labels, worker.Spec.Template.Metadata.Labels
	svc := objs["Service/s-sindri"].Spec.ServiceSelector
	for _, c := range []struct {
		what     string
		selector map[string]string
		pod      map[string]string
		want     bool
	}{
		{"the API Deployment selects its pods", api.Spec.Selector.MatchLabels, apiPod, true},
		{"the API Deployment leaves the worker pods alone", api.Spec.Selector.MatchLabels, workerPod, false},
		{"the worker Deployment selects its pods", worker.Spec.Selector.MatchLabels, workerPod, true},
		{"the worker Deployment leaves the API pods alone", worker.Spec.Selector.MatchLabels, apiPod, false},
		{"the Service routes to the API pods", svc, apiPod, true},
		{"the Service never routes to a worker, which answers 404", svc, workerPod, false},
		{"the disruption budget covers the API pods", objs["PodDisruptionBudget/s-sindri"].Spec.Selector.MatchLabels, apiPod, true},
	} {
		if got := matches(c.selector, c.pod); got != c.want {
			t.Errorf("%s: selector %v on pod labels %v matched=%v", c.what, c.selector, c.pod, got)
		}
	}

	if l := api.Spec.Template.Spec.Containers[0].Lifecycle; l == nil || l.PreStop.Sleep.Seconds != 10 {
		t.Errorf("API pods have no 10 second preStop delay: %+v", l)
	}
	if l := worker.Spec.Template.Spec.Containers[0].Lifecycle; l != nil {
		t.Errorf("the worker takes no traffic, so needs no preStop delay: %+v", l)
	}
}

// TestChart_UpgradesWithTheValuesOfAnEarlierChart is `helm upgrade
// --reuse-values` from 1.11: the stored values lack every key 1.12 added, so
// the templates must fall back to the same defaults values.yaml gives.
func TestChart_UpgradesWithTheValuesOfAnEarlierChart(t *testing.T) {
	objs, out, err := renderChart(t, "--set", "config.storage=s3://b",
		"--set", "replicaCount=null", "--set", "workerDeployment=null", "--set", "podDisruptionBudget=null",
		"--set", "shutdownDelaySeconds=null", "--set", "terminationGracePeriodSeconds=null")
	if err != nil {
		t.Fatalf("render without the keys 1.12 added: %v\n%s", err, out)
	}
	d := objs["Deployment/s-sindri"]
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
		t.Fatalf("replicas %v, want 1", d.Spec.Replicas)
	}
	if l := d.Spec.Template.Spec.Containers[0].Lifecycle; l == nil || l.PreStop.Sleep.Seconds != 10 {
		t.Fatalf("no default 10 second preStop delay: %+v", l)
	}
	if !strings.Contains(out, "terminationGracePeriodSeconds: 45") {
		t.Fatalf("no default grace period:\n%s", out)
	}
}

// TestChart_NoDrainDelayWhereItCannotHelpOrRun: the preStop sleep action needs
// Kubernetes 1.30, and with one pod that stops first no other pod takes over.
func TestChart_NoDrainDelayWhereItCannotHelpOrRun(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"Kubernetes 1.29", []string{"--set", "config.storage=s3://b", "--kube-version", "1.29.0"}},
		{"the filesystem backend", []string{"--set", "config.storage=/var/lib/sindri", "--set", "persistence.enabled=true"}},
		{"turned off", []string{"--set", "config.storage=s3://b", "--set", "shutdownDelaySeconds=0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs, out, err := renderChart(t, tc.args...)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, out)
			}
			if l := objs["Deployment/s-sindri"].Spec.Template.Spec.Containers[0].Lifecycle; l != nil {
				t.Fatalf("rendered a preStop delay: %+v", l)
			}
		})
	}
}
