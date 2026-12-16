package admission

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func review(t *testing.T, kind string, obj any, namespace string) []byte {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	ar := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID:       types.UID("uid-123"),
			Kind:      metav1.GroupVersionKind{Version: "v1", Kind: kind},
			Namespace: namespace,
			Object:    runtime.RawExtension{Raw: raw},
		},
	}
	b, err := json.Marshal(ar)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func post(t *testing.T, f *fixture, path string, body []byte) (*httptest.ResponseRecorder, admissionv1.AdmissionReview) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.webhook.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(body)))
	var out admissionv1.AdmissionReview
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decoding response: %v", err)
		}
	}
	return rec, out
}

func TestHandler_MutateKeepsUIDAndEmitsAJSONPatch(t *testing.T) {
	f := newFixture(t, nil)
	rec, out := post(t, f, "/mutate", review(t, "Pod", pod("registry.example.com/team/app:v1"), "shop"))
	if rec.Code != http.StatusOK || out.Response == nil {
		t.Fatalf("status %d, response %v", rec.Code, out.Response)
	}
	if out.Response.UID != "uid-123" || !out.Response.Allowed {
		t.Errorf("response = %+v, want allowed with the request UID", out.Response)
	}
	if out.APIVersion != "admission.k8s.io/v1" || out.Kind != "AdmissionReview" {
		t.Errorf("type meta = %v", out.TypeMeta)
	}
	if out.Response.PatchType == nil || *out.Response.PatchType != admissionv1.PatchTypeJSONPatch {
		t.Fatalf("patchType = %v, want JSONPatch", out.Response.PatchType)
	}
	var ops []JSONPatchOp
	if err := json.Unmarshal(out.Response.Patch, &ops); err != nil {
		t.Fatal(err)
	}
	want := JSONPatchOp{Op: "replace", Path: "/spec/containers/0/image", Value: "registry.example.com/team/app@" + digestA}
	if len(ops) != 1 || ops[0] != want {
		t.Errorf("patch = %+v, want %+v", ops, want)
	}
}

func TestHandler_MutateWithNothingToPinHasNoPatch(t *testing.T) {
	f := newFixture(t, nil)
	_, out := post(t, f, "/mutate", review(t, "Pod", pod("registry.example.com/team/app@"+digestA), "shop"))
	if !out.Response.Allowed || out.Response.Patch != nil || out.Response.PatchType != nil {
		t.Errorf("response = %+v, want allowed without a patch", out.Response)
	}
}

func TestHandler_MutateDeniesWhatIsNotInSindri(t *testing.T) {
	f := newFixture(t, nil)
	_, out := post(t, f, "/mutate", review(t, "Pod", pod("registry.example.com/team/nope:v1"), "shop"))
	if out.Response.Allowed || out.Response.Result == nil ||
		out.Response.Result.Message != "registry.example.com/team/nope:v1 is not in Sindri" {
		t.Errorf("response = %+v", out.Response)
	}
	if got := testutil.ToFloat64(f.webhook.opts.Metrics.reviews.WithLabelValues("mutate", "denied")); got != 1 {
		t.Errorf("denied mutate reviews = %v, want 1", got)
	}
}

func TestHandler_MutateFailsClosedWhenSindriIsDown(t *testing.T) {
	f := newFixture(t, nil)
	f.sindri.status = http.StatusServiceUnavailable
	_, out := post(t, f, "/mutate", review(t, "Pod", pod("registry.example.com/team/app:v1"), "shop"))
	if out.Response.Allowed {
		t.Fatal("allowed with Sindri down")
	}
	if got := testutil.ToFloat64(f.webhook.opts.Metrics.reviews.WithLabelValues("mutate", "error")); got != 1 {
		t.Errorf("error mutate reviews = %v, want 1", got)
	}
	if got := testutil.ToFloat64(f.webhook.opts.Metrics.upstreamErrors.WithLabelValues("sindri")); got != 1 {
		t.Errorf("sindri upstream errors = %v, want 1", got)
	}
}

func TestHandler_Validate(t *testing.T) {
	approved := "registry.example.com/team/app@" + digestA
	denied := "registry.example.com/team/app@" + digestB
	tests := []struct {
		name      string
		image     string
		namespace string
		setup     func(*fixture)
		allowed   bool
		message   string
		result    string
		asked     int
	}{
		{name: "ApprovedPodIsAllowed", image: approved, namespace: "shop", allowed: true, result: "allowed", asked: 1},
		{
			name: "DeniedPodCarriesTheRefusalSentence", image: denied, namespace: "shop",
			message: denied + ": " + digestB + " is not approved for prod", result: "denied", asked: 1,
		},
		{name: "UnlabelledNamespaceIsAllowedWithoutAskingSindri", image: denied, namespace: "plain", allowed: true, result: "allowed"},
		{name: "EmptyLabelIsUnlabelled", image: denied, namespace: "blank", allowed: true, result: "allowed"},
		{name: "UnknownNamespaceIsUnlabelled", image: denied, namespace: "nowhere", allowed: true, result: "allowed"},
		{
			name: "NamespaceLookupErrorFailsClosed", image: approved, namespace: "shop",
			setup:  func(f *fixture) { f.webhook.opts.Namespaces = fakeNamespaces{err: errors.New("boom")} },
			result: "error",
		},
		{
			name: "SindriDownFailsClosed", image: approved, namespace: "shop",
			setup:  func(f *fixture) { f.sindri.status = http.StatusInternalServerError },
			result: "error",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, out := post(t, f, "/validate", review(t, "Pod", pod(tc.image), tc.namespace))
			if out.Response == nil || out.Response.UID != "uid-123" {
				t.Fatalf("response = %+v", out.Response)
			}
			if out.Response.Allowed != tc.allowed {
				t.Errorf("allowed = %v, want %v (%+v)", out.Response.Allowed, tc.allowed, out.Response.Result)
			}
			if tc.message != "" && (out.Response.Result == nil || out.Response.Result.Message != tc.message) {
				t.Errorf("result = %+v, want message %q", out.Response.Result, tc.message)
			}
			if !tc.allowed && (out.Response.Result == nil || out.Response.Result.Message == "") {
				t.Error("a denial must say why")
			}
			if len(f.sindri.queries) != tc.asked && tc.setup == nil {
				t.Errorf("decision queries = %d, want %d", len(f.sindri.queries), tc.asked)
			}
			if got := testutil.ToFloat64(f.webhook.opts.Metrics.reviews.WithLabelValues("validate", tc.result)); got != 1 {
				t.Errorf("%s validate reviews = %v, want 1", tc.result, got)
			}
		})
	}
}

func TestHandler_NamespaceLookupFailureCountsAKubernetesError(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.Namespaces = fakeNamespaces{err: errors.New("boom")} })
	post(t, f, "/validate", review(t, "Pod", pod("registry.example.com/team/app@"+digestA), "shop"))
	if got := testutil.ToFloat64(f.webhook.opts.Metrics.upstreamErrors.WithLabelValues("kubernetes")); got != 1 {
		t.Errorf("kubernetes upstream errors = %v, want 1", got)
	}
}

func TestHandler_FailsClosedOnWhatItCannotRead(t *testing.T) {
	f := newFixture(t, nil)
	notPod := review(t, "Deployment", map[string]string{"kind": "Deployment"}, "shop")
	garbage := review(t, "Pod", "not an object", "shop")
	for _, tc := range []struct {
		name, path string
		body       []byte
	}{
		{"NonPodMutate", "/mutate", notPod},
		{"NonPodValidate", "/validate", notPod},
		{"UndecodablePodValidate", "/validate", garbage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out := post(t, f, tc.path, tc.body)
			if out.Response == nil || out.Response.Allowed || out.Response.UID != "uid-123" {
				t.Errorf("response = %+v, want a denial with the UID", out.Response)
			}
		})
	}
}

func TestHandler_RejectsAReviewWithoutARequest(t *testing.T) {
	f := newFixture(t, nil)
	rec, _ := post(t, f, "/validate", []byte(`{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview"}`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
	rec, _ = post(t, f, "/validate", []byte(`not json`))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestHandler_EphemeralContainersUpdateIsDecidedAsAPod(t *testing.T) {
	f := newFixture(t, nil)
	p := pod("registry.example.com/team/app@" + digestA)
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg", Image: "docker.io/library/busybox"}},
	}
	_, out := post(t, f, "/validate", review(t, "Pod", p, "shop"))
	if out.Response.Allowed {
		t.Error("a foreign ephemeral container must be refused")
	}
}

func TestHandler_HealthzDoesNotCallSindri(t *testing.T) {
	f := newFixture(t, nil)
	f.server.Close()
	rec := httptest.NewRecorder()
	f.webhook.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

func TestHandler_OnlyPostReachesTheWebhooks(t *testing.T) {
	f := newFixture(t, nil)
	rec := httptest.NewRecorder()
	f.webhook.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/validate", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

func ephemeralReview(t *testing.T, p *corev1.Pod) []byte {
	t.Helper()
	var ar admissionv1.AdmissionReview
	if err := json.Unmarshal(review(t, "Pod", p, "shop"), &ar); err != nil {
		t.Fatal(err)
	}
	ar.Request.SubResource = "ephemeralcontainers"
	b, _ := json.Marshal(ar)
	return b
}

func TestHandler_EphemeralUpdateConsidersOnlyEphemeralContainers(t *testing.T) {
	p := pod("docker.io/library/old:1", "registry.example.com/team/app:v1")
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "d", Image: "registry.example.com/team/app:v1"}},
	}
	old := p.DeepCopy()
	old.Spec.EphemeralContainers = nil
	f := newFixture(t, nil)
	_, out := post(t, f, "/mutate", ephemeralUpdateReview(t, p, old, nil, false))
	var ops []JSONPatchOp
	if err := json.Unmarshal(out.Response.Patch, &ops); err != nil || len(ops) != 1 ||
		ops[0].Path != "/spec/ephemeralContainers/0/image" {
		t.Errorf("patch = %s (%v)", out.Response.Patch, err)
	}
	p.Spec.EphemeralContainers[0].Image = "registry.example.com/team/app@" + digestA
	_, out = post(t, f, "/validate", ephemeralUpdateReview(t, p, old, nil, false))
	if !out.Response.Allowed {
		t.Errorf("regular containers must not be re-decided: %+v", out.Response.Result)
	}
}

// ephemeralUpdateReview is a pods/ephemeralcontainers UPDATE; rawOld, when
// non-nil, replaces the encoded old pod, and omitOld leaves OldObject empty.
func ephemeralUpdateReview(t *testing.T, updated, old *corev1.Pod, rawOld []byte, omitOld bool) []byte {
	t.Helper()
	var ar admissionv1.AdmissionReview
	if err := json.Unmarshal(ephemeralReview(t, updated), &ar); err != nil {
		t.Fatal(err)
	}
	switch {
	case omitOld:
	case rawOld != nil:
		ar.Request.OldObject = runtime.RawExtension{Raw: rawOld}
	default:
		raw, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		ar.Request.OldObject = runtime.RawExtension{Raw: raw}
	}
	b, err := json.Marshal(ar)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHandler_EphemeralUpdateLeavesExistingEphemeralContainersAlone(t *testing.T) {
	old := pod("registry.example.com/team/app@" + digestA)
	old.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "d1", Image: "registry.example.com/team/app:v1"}},
	}
	updated := old.DeepCopy()
	updated.Spec.EphemeralContainers = append(updated.Spec.EphemeralContainers,
		corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "d2", Image: "registry.example.com/team/app:v1"}})
	f := newFixture(t, nil)
	_, out := post(t, f, "/mutate", ephemeralUpdateReview(t, updated, old, nil, false))
	var ops []JSONPatchOp
	if err := json.Unmarshal(out.Response.Patch, &ops); err != nil || len(ops) != 1 ||
		ops[0].Path != "/spec/ephemeralContainers/1/image" {
		t.Errorf("patch = %s (%v), want only the new container", out.Response.Patch, err)
	}
}

func TestHandler_EphemeralUpdateWithoutAReadableOldObjectIsDenied(t *testing.T) {
	p := pod("registry.example.com/team/app@" + digestA)
	p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "d", Image: "registry.example.com/team/app@" + digestA}},
	}
	for name, body := range map[string][]byte{
		"missing":    ephemeralUpdateReview(t, p, nil, nil, true),
		"undecoding": ephemeralUpdateReview(t, p, nil, []byte(`{"spec":"x"}`), false),
	} {
		for _, path := range []string{"/mutate", "/validate"} {
			t.Run(name+path, func(t *testing.T) {
				f := newFixture(t, nil)
				_, out := post(t, f, path, body)
				if out.Response.Allowed {
					t.Errorf("allowed with %s old object", name)
				}
			})
		}
	}
}

// updateReview is a pods UPDATE from old to updated.
func updateReview(t *testing.T, updated, old *corev1.Pod, rawOld []byte) []byte {
	t.Helper()
	var ar admissionv1.AdmissionReview
	if err := json.Unmarshal(review(t, "Pod", updated, "shop"), &ar); err != nil {
		t.Fatal(err)
	}
	ar.Request.Operation = admissionv1.Update
	if rawOld != nil {
		ar.Request.OldObject = runtime.RawExtension{Raw: rawOld}
	} else {
		raw, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		ar.Request.OldObject = runtime.RawExtension{Raw: raw}
	}
	b, err := json.Marshal(ar)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHandler_UpdateDecidesOnlyImagesThatChanged(t *testing.T) {
	approved := "registry.example.com/team/app@" + digestA
	denied := "registry.example.com/team/app@" + digestB
	t.Run("SwitchToAnUnapprovedImageIsDenied", func(t *testing.T) {
		f := newFixture(t, nil)
		_, out := post(t, f, "/validate", updateReview(t, pod(denied), pod(approved), nil))
		if out.Response.Allowed {
			t.Fatal("an image switched to an unapproved one was allowed")
		}
	})
	t.Run("SwitchToATaggedSindriImageIsPinned", func(t *testing.T) {
		f := newFixture(t, nil)
		_, out := post(t, f, "/mutate", updateReview(t, pod("registry.example.com/team/app:v1"), pod(approved), nil))
		var ops []JSONPatchOp
		if err := json.Unmarshal(out.Response.Patch, &ops); err != nil || len(ops) != 1 ||
			ops[0].Path != "/spec/containers/0/image" || ops[0].Value != "registry.example.com/team/app@"+digestA {
			t.Errorf("patch = %s (%v)", out.Response.Patch, err)
		}
	})
	t.Run("OnlyTheChangedContainerIsDecided", func(t *testing.T) {
		f := newFixture(t, nil)
		_, out := post(t, f, "/validate", updateReview(t, pod(approved, approved), pod(approved, denied), nil))
		if !out.Response.Allowed {
			t.Errorf("denied: %+v", out.Response.Result)
		}
		if len(f.sindri.queries) != 1 {
			t.Errorf("%d decisions asked, want 1", len(f.sindri.queries))
		}
	})
	t.Run("MetadataOnlyUpdateAsksNobodyWhileSindriIsDown", func(t *testing.T) {
		f := newFixture(t, nil)
		f.sindri.status = http.StatusServiceUnavailable
		p := pod("registry.example.com/team/app:v1", denied)
		for _, path := range []string{"/mutate", "/validate"} {
			_, out := post(t, f, path, updateReview(t, p, p, nil))
			if !out.Response.Allowed {
				t.Errorf("%s denied a metadata-only update: %+v", path, out.Response.Result)
			}
		}
		if len(f.sindri.auths) != 0 {
			t.Errorf("%d calls to Sindri, want none", len(f.sindri.auths))
		}
	})
	t.Run("UndecodableOldObjectIsDenied", func(t *testing.T) {
		f := newFixture(t, nil)
		for _, path := range []string{"/mutate", "/validate"} {
			_, out := post(t, f, path, updateReview(t, pod(approved), nil, []byte(`"not a pod"`)))
			if out.Response.Allowed {
				t.Errorf("%s allowed an update whose old object could not be read", path)
			}
		}
	})
	t.Run("MissingOldObjectIsDenied", func(t *testing.T) {
		f := newFixture(t, nil)
		var ar admissionv1.AdmissionReview
		if err := json.Unmarshal(updateReview(t, pod(approved), pod(approved), nil), &ar); err != nil {
			t.Fatal(err)
		}
		ar.Request.OldObject = runtime.RawExtension{}
		b, _ := json.Marshal(ar)
		if _, out := post(t, f, "/validate", b); out.Response.Allowed {
			t.Error("allowed an update with no old object")
		}
	})
}

// failingBody fails the test if anything reads it.
type failingBody struct{ t *testing.T }

func (b failingBody) Read([]byte) (int, error) {
	b.t.Helper()
	b.t.Error("the request body was read before the caller was authenticated")
	return 0, errors.New("body must not be read")
}

func TestHandler_AuthenticateRefusesBeforeReadingTheBody(t *testing.T) {
	for _, path := range []string{"/mutate", "/validate"} {
		t.Run(path, func(t *testing.T) {
			var logs bytes.Buffer
			f := newFixture(t, func(o *Options) {
				o.Authenticate = func(*http.Request) error { return errors.New("no client certificate") }
				o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, failingBody{t})
			req.RemoteAddr = "10.1.2.3:4567"
			f.webhook.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
				t.Errorf("content type = %q, want text/plain (an AdmissionReview answer would be a 200)", ct)
			}
			body := rec.Body.String()
			if !strings.Contains(body, "client certificate") || !strings.Contains(body, "CA") {
				t.Errorf("body = %q, want a sentence about client certificates from the configured CA", body)
			}
			if strings.Contains(body, "no client certificate") {
				t.Errorf("body = %q repeats the reason, which is for the log", body)
			}
			if !strings.Contains(logs.String(), "no client certificate") || !strings.Contains(logs.String(), "10.1.2.3:4567") {
				t.Errorf("log = %q, want the reason and the remote address", logs.String())
			}
			if got := testutil.ToFloat64(f.webhook.opts.Metrics.reviews.WithLabelValues(path[1:], "unauthenticated")); got != 1 {
				t.Errorf("unauthenticated reviews = %v, want 1", got)
			}
			f.sindri.mu.Lock()
			defer f.sindri.mu.Unlock()
			if len(f.sindri.auths) != 0 {
				t.Errorf("Sindri saw %d requests, want none", len(f.sindri.auths))
			}
		})
	}
}

func TestHandler_AuthenticateAcceptingLetsTheReviewThrough(t *testing.T) {
	calls := 0
	f := newFixture(t, func(o *Options) {
		o.Authenticate = func(*http.Request) error { calls++; return nil }
	})
	_, out := post(t, f, "/mutate", review(t, "Pod", pod("registry.example.com/team/app:v1"), "shop"))
	if out.Response == nil || !out.Response.Allowed || calls != 1 {
		t.Errorf("response = %+v after %d authentications, want an allowed answer after one", out.Response, calls)
	}
}

func TestHandler_HealthzNeverAuthenticates(t *testing.T) {
	f := newFixture(t, func(o *Options) {
		o.Authenticate = func(*http.Request) error { return errors.New("refused") }
	})
	rec := httptest.NewRecorder()
	f.webhook.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}
