//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/spj/sindri/internal/admission"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/testsupport"
)

type labelsFor map[string]string

func (l labelsFor) Labels(context.Context, string) (map[string]string, error) { return l, nil }

// review posts a pod to the webhook handler as the API server would and
// returns the answer.
func review(t *testing.T, h http.Handler, path string, pod corev1.Pod) *admissionv1.AdmissionResponse {
	t.Helper()
	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	in := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID: "uid-1", Namespace: pod.Namespace, Operation: admissionv1.Create,
			Kind:   metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
			Object: runtime.RawExtension{Raw: raw},
		},
	}
	body, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST %s: %d %s", path, rec.Code, rec.Body)
	}
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Response == nil {
		t.Fatalf("POST %s: undecodable answer (%v): %s", path, err, rec.Body)
	}
	return out.Response
}

// The webhook is proven against a real serve, not a fake: the decisions API's
// field names and the refusal sentence are the contract between the two.
func TestAdmission_PinsRefusesAndAllowsThroughARealServer(t *testing.T) {
	dbURL := testsupport.DatabaseURL(t)
	s := startServe(t, dbURL, "repos:\n  docker: { protocol: oci, lifecycle: [dev, prod] }\nlifecycle:\n  stages: [dev, prod]\n", nil)
	digest := s.push("docker/demo/app", "1.0", "admission")

	token := s.issueToken(`{"name":"admission","role":"read"}`)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sindriURL, err := url.Parse(s.base)
	if err != nil {
		t.Fatal(err)
	}
	const host = "sindri.example.test"
	hook, err := admission.New(admission.Options{
		SindriURL:  sindriURL,
		Registries: []string{host},
		TokenFile:  tokenFile,
		Cluster:    "kind-it",
		Namespaces: labelsFor{admission.DefaultEnvironmentLabel: "prod"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := hook.Handler()

	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-1", Namespace: "shop",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web", Controller: new(true)}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: host + "/docker/demo/app:1.0"}}},
	}

	t.Run("MutatePinsTheTagToTheDigestSindriHolds", func(t *testing.T) {
		resp := review(t, h, "/mutate", pod)
		if !resp.Allowed {
			t.Fatalf("mutate denied: %+v", resp.Result)
		}
		var patch []struct{ Op, Path, Value string }
		if err := json.Unmarshal(resp.Patch, &patch); err != nil || len(patch) != 1 {
			t.Fatalf("patch = %s (%v), want one operation", resp.Patch, err)
		}
		if want := host + "/docker/demo/app@" + digest; patch[0].Value != want || patch[0].Path != "/spec/containers/0/image" {
			t.Errorf("patch = %+v, want %s at /spec/containers/0/image", patch[0], want)
		}
	})

	pinned := pod
	pinned.Spec = *pod.Spec.DeepCopy()
	pinned.Spec.Containers[0].Image = host + "/docker/demo/app@" + digest

	t.Run("ValidateRefusesWhatIsNotApprovedWithTheSentenceSindriUses", func(t *testing.T) {
		resp := review(t, h, "/validate", pinned)
		want := digest + " is not approved for prod"
		if resp.Allowed || resp.Result == nil || !strings.Contains(resp.Result.Message, want) {
			t.Fatalf("validate = allowed %v, %+v; want a denial containing %q", resp.Allowed, resp.Result, want)
		}
	})

	t.Run("ValidateAllowsAfterPromotionToProd", func(t *testing.T) {
		s.promoteIn(digest, "docker", "dev")
		s.promoteIn(digest, "docker", "prod")
		if resp := review(t, h, "/validate", pinned); !resp.Allowed {
			t.Fatalf("validate denied after promotion: %+v", resp.Result)
		}
	})

	t.Run("DecisionLogRecordsClusterNamespaceAndWorkload", func(t *testing.T) {
		database, err := db.Open(t.Context(), testsupport.DBOptions(dbURL))
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		waitFor(t, "the webhook's decisions to be written", func() bool {
			var n int
			if err := database.Pool().QueryRow(t.Context(),
				`SELECT count(*) FROM admission_decisions
				 WHERE cluster = 'kind-it' AND namespace = 'shop' AND workload = 'ReplicaSet/web' AND environment = 'prod' AND digest = $1`,
				digest).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n >= 2 // the refusal and the approval
		})
	})
}
