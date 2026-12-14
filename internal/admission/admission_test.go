package admission

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeSindri answers manifest HEADs and decision queries and records them.
type fakeSindri struct {
	mu        sync.Mutex
	manifests map[string]string // "path:tag" -> digest
	status    int               // when non-zero, every request answers it
	decisions map[string]decisionBody
	heads     []string
	queries   []url.Values
	auths     []string
	basicUser string
}

type decisionBody struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
}

func (f *fakeSindri) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	switch {
	case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/v2/"):
		u, _, _ := r.BasicAuth()
		f.basicUser = u
		rest := strings.TrimPrefix(r.URL.Path, "/v2/")
		i := strings.Index(rest, "/manifests/")
		key := rest[:i] + ":" + rest[i+len("/manifests/"):]
		f.heads = append(f.heads, key)
		d, ok := f.manifests[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusOK)
	case r.URL.Path == "/api/v1/decisions":
		q := r.URL.Query()
		f.queries = append(f.queries, q)
		d, ok := f.decisions[q.Get("digest")]
		if !ok {
			d = decisionBody{Decision: "denied", Reason: "not_approved"}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"digest":"`+q.Get("digest")+`","environment":"`+q.Get("environment")+
			`","decision":"`+d.Decision+`","reason":"`+d.Reason+`","approvals":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type fakeNamespaces struct {
	labels map[string]map[string]string
	err    error
}

func (f fakeNamespaces) Labels(_ context.Context, ns string) (map[string]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.labels[ns], nil
}

type fixture struct {
	sindri  *fakeSindri
	server  *httptest.Server
	webhook *Webhook
	reg     *prometheus.Registry
	token   string
}

func newFixture(t *testing.T, mutate func(*Options)) *fixture {
	t.Helper()
	f := &fixture{sindri: &fakeSindri{
		manifests: map[string]string{"team/app:v1": digestA, "team/app:latest": digestB},
		decisions: map[string]decisionBody{digestA: {"approved", "approved"}},
	}}
	f.server = httptest.NewServer(f.sindri)
	t.Cleanup(f.server.Close)
	u, err := url.Parse(f.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.token = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f.token, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.reg = prometheus.NewRegistry()
	opts := Options{
		SindriURL:  u,
		Registries: []string{"registry.example.com"},
		TokenFile:  f.token,
		Cluster:    "prod-eu",
		Namespaces: fakeNamespaces{labels: map[string]map[string]string{
			"shop":   {"sindri.dev/environment": "prod"},
			"plain":  {},
			"blank":  {"sindri.dev/environment": ""},
			"staged": {"sindri.dev/environment": "staging"},
		}},
		Metrics: NewMetrics(f.reg),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mutate != nil {
		mutate(&opts)
	}
	w, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	f.webhook = w
	return f
}

func pod(images ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "shop"}}
	for _, img := range images {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "c", Image: img})
	}
	return p
}

func TestPin(t *testing.T) {
	tests := []struct {
		name  string
		pod   *corev1.Pod
		want  []JSONPatchOp
		heads []string
	}{
		{
			name:  "PinsATagToItsDigest",
			pod:   pod("registry.example.com/team/app:v1"),
			want:  []JSONPatchOp{{Op: "replace", Path: "/spec/containers/0/image", Value: "registry.example.com/team/app@" + digestA}},
			heads: []string{"team/app:v1"},
		},
		{
			name: "LeavesADigestAlone",
			pod:  pod("registry.example.com/team/app@" + digestA),
		},
		{
			name: "LeavesATagAndDigestAlone",
			pod:  pod("registry.example.com/team/app:v1@" + digestA),
		},
		{
			name: "LeavesAForeignImageAlone",
			pod:  pod("docker.io/library/nginx:1.27"),
		},
		{
			name:  "UntaggedMeansLatest",
			pod:   pod("registry.example.com/team/app"),
			want:  []JSONPatchOp{{Op: "replace", Path: "/spec/containers/0/image", Value: "registry.example.com/team/app@" + digestB}},
			heads: []string{"team/app:latest"},
		},
		{
			name: "PatchesInitAndEphemeralContainersAtTheirIndex",
			pod: func() *corev1.Pod {
				p := pod("docker.io/library/nginx:1", "registry.example.com/team/app:v1")
				p.Spec.InitContainers = []corev1.Container{
					{Name: "i0", Image: "docker.io/library/busybox"},
					{Name: "i1", Image: "registry.example.com/team/app:v1"},
				}
				p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "e0", Image: "registry.example.com/team/app:latest"}},
				}
				return p
			}(),
			want: []JSONPatchOp{
				{Op: "replace", Path: "/spec/containers/1/image", Value: "registry.example.com/team/app@" + digestA},
				{Op: "replace", Path: "/spec/initContainers/1/image", Value: "registry.example.com/team/app@" + digestA},
				{Op: "replace", Path: "/spec/ephemeralContainers/0/image", Value: "registry.example.com/team/app@" + digestB},
			},
			heads: []string{"team/app:v1", "team/app:latest"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			got, err := f.webhook.Pin(t.Context(), tc.pod)
			if err != nil {
				t.Fatalf("Pin: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("patch = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("patch[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
			if strings.Join(f.sindri.heads, ",") != strings.Join(tc.heads, ",") {
				t.Errorf("HEADs = %v, want %v", f.sindri.heads, tc.heads)
			}
		})
	}
}

func TestPin_SendsBasicAuthWithTheToken(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.webhook.Pin(t.Context(), pod("registry.example.com/team/app:v1")); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	req.Header.Set("Authorization", f.sindri.auths[0])
	user, pass, ok := req.BasicAuth()
	if !ok || user != "sindri-admission" || pass != "s3cret" {
		t.Errorf("auth = %q/%q ok=%v, want sindri-admission/s3cret", user, pass, ok)
	}
}

func TestPin_RefusesWhatSindriDoesNotHave(t *testing.T) {
	f := newFixture(t, nil)
	_, err := f.webhook.Pin(t.Context(), pod("registry.example.com/team/missing:v9"))
	var ref *RefusalError
	if !errors.As(err, &ref) {
		t.Fatalf("err = %v, want a RefusalError", err)
	}
	if want := "registry.example.com/team/missing:v9 is not in Sindri"; ref.Error() != want {
		t.Errorf("message = %q, want %q", ref.Error(), want)
	}
}

func TestPin_FailsClosedWhenSindriMisbehaves(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fixture)
	}{
		{"ServerError", func(f *fixture) { f.sindri.status = http.StatusInternalServerError }},
		{"Unauthorized", func(f *fixture) { f.sindri.status = http.StatusUnauthorized }},
		{"Unreachable", func(f *fixture) { f.server.Close() }},
		{"MissingDigestHeader", func(f *fixture) {
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		}},
		{"EmptyToken", func(f *fixture) { _ = os.WriteFile(f.token, []byte(" \n"), 0o600) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			tc.setup(f)
			patch, err := f.webhook.Pin(t.Context(), pod("registry.example.com/team/app:v1"))
			if err == nil || patch != nil {
				t.Fatalf("Pin = %v, %v; want an error and no patch", patch, err)
			}
			var ref *RefusalError
			if errors.As(err, &ref) {
				t.Errorf("an upstream failure must not read as a refusal: %v", err)
			}
		})
	}
}

func TestPin_ReReadsTheTokenFile(t *testing.T) {
	f := newFixture(t, nil)
	for _, tok := range []string{"first", "second"} {
		if err := os.WriteFile(f.token, []byte(tok), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.webhook.Pin(t.Context(), pod("registry.example.com/team/app:v1")); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.Header.Set("Authorization", f.sindri.auths[len(f.sindri.auths)-1])
		if _, pass, _ := req.BasicAuth(); pass != tok {
			t.Errorf("password = %q, want %q", pass, tok)
		}
	}
}

func TestPin_AsksOnceForADuplicateImage(t *testing.T) {
	f := newFixture(t, nil)
	p := pod("registry.example.com/team/app:v1", "registry.example.com/team/app:v1")
	got, err := f.webhook.Pin(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || len(f.sindri.heads) != 1 {
		t.Errorf("patches = %d, HEADs = %d; want 2 and 1", len(got), len(f.sindri.heads))
	}
}

func TestDecide(t *testing.T) {
	const sindri = "registry.example.com/team/app"
	tests := []struct {
		name    string
		pod     *corev1.Pod
		env     string
		setup   func(*fixture)
		allowed bool
		want    []string // substrings of the message
		asked   int
		wantErr bool
	}{
		{
			name: "ApprovedDigestIsAllowed", pod: pod(sindri + "@" + digestA), env: "prod",
			allowed: true, asked: 1,
		},
		{
			name: "DeniedDigestSaysWhy", pod: pod(sindri + "@" + digestB), env: "prod",
			want: []string{sindri + "@" + digestB + ": " + digestB + " is not approved for prod"}, asked: 1,
		},
		{
			name: "UnknownEnvironmentHasItsOwnSentence", pod: pod(sindri + "@" + digestA), env: "qa",
			setup: func(f *fixture) {
				f.sindri.decisions[digestA] = decisionBody{"denied", "unknown_environment"}
			},
			want: []string{digestA + " is not approved for qa: there is no such environment"}, asked: 1,
		},
		{
			name: "ForeignImageIsDenied", pod: pod("docker.io/library/nginx@" + digestA), env: "prod",
			want: []string{"docker.io/library/nginx@" + digestA + " is not from Sindri; namespace shop accepts only images from registry.example.com"},
		},
		{
			name: "UnpinnedSindriImageIsDenied", pod: pod(sindri + ":v1"), env: "prod",
			want: []string{sindri + ":v1 is not pinned to a digest"},
		},
		{
			name: "EveryRefusalIsListed",
			pod:  pod(sindri+"@"+digestB, "docker.io/library/nginx:1", sindri+":v1", sindri+"@"+digestA),
			env:  "prod",
			want: []string{digestB + " is not approved for prod", "nginx:1 is not from Sindri", sindri + ":v1 is not pinned"}, asked: 2,
		},
		{
			name: "DuplicateImageIsAskedOnce", pod: pod(sindri+"@"+digestA, sindri+"@"+digestA), env: "prod",
			allowed: true, asked: 1,
		},
		{
			name: "SindriDownFailsClosed", pod: pod(sindri + "@" + digestA), env: "prod",
			setup:   func(f *fixture) { f.sindri.status = http.StatusBadGateway },
			wantErr: true, want: []string{"Sindri"},
		},
		{
			name: "EmptyTokenFailsClosed", pod: pod(sindri + "@" + digestA), env: "prod",
			setup:   func(f *fixture) { _ = os.WriteFile(f.token, nil, 0o600) },
			wantErr: true, want: []string{"token"},
		},
		{
			name: "UnreadableAnswerFailsClosed", pod: pod(sindri + "@" + digestA), env: "prod",
			setup: func(f *fixture) {
				f.sindri.decisions[digestA] = decisionBody{"maybe", "approved"}
			},
			wantErr: true, want: []string{"Sindri"}, asked: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			if tc.setup != nil {
				tc.setup(f)
			}
			allowed, msg, err := f.webhook.Decide(t.Context(), tc.pod, "shop", tc.env)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if allowed != tc.allowed {
				t.Errorf("allowed = %v, want %v (message %q)", allowed, tc.allowed, msg)
			}
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message %q lacks %q", msg, w)
				}
			}
			if len(f.sindri.queries) != tc.asked {
				t.Errorf("decision queries = %d, want %d", len(f.sindri.queries), tc.asked)
			}
		})
	}
}

func TestDecide_QueryCarriesWhereTheQuestionCameFrom(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*corev1.Pod)
		workload string
	}{
		{"ControllerOwner", func(p *corev1.Pod) {
			yes := true
			p.OwnerReferences = []metav1.OwnerReference{
				{Kind: "ConfigMap", Name: "ignored"},
				{Kind: "ReplicaSet", Name: "web-7d9", Controller: &yes},
			}
		}, "ReplicaSet/web-7d9"},
		{"BarePodName", func(*corev1.Pod) {}, "Pod/web-1"},
		{"BarePodGenerateName", func(p *corev1.Pod) { p.Name = ""; p.GenerateName = "web-" }, "Pod/web-"},
		{"InvalidCharactersDropped", func(p *corev1.Pod) { p.Name = "we b$1" }, "Pod/web1"},
		{"TruncatedTo253", func(p *corev1.Pod) { p.Name = strings.Repeat("a", 400) }, "Pod/" + strings.Repeat("a", 249)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			p := pod("registry.example.com/team/app@" + digestA)
			tc.mutate(p)
			if _, _, err := f.webhook.Decide(t.Context(), p, "shop", "prod"); err != nil {
				t.Fatal(err)
			}
			q := f.sindri.queries[0]
			if q.Get("digest") != digestA || q.Get("environment") != "prod" ||
				q.Get("cluster") != "prod-eu" || q.Get("namespace") != "shop" || q.Get("workload") != tc.workload {
				t.Errorf("query = %v, want workload %q", q, tc.workload)
			}
			if f.sindri.auths[0] != "Bearer s3cret" {
				t.Errorf("Authorization = %q, want a bearer token", f.sindri.auths[0])
			}
		})
	}
}

func TestDecide_ReReadsTheTokenFile(t *testing.T) {
	f := newFixture(t, nil)
	if err := os.WriteFile(f.token, []byte("rotated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.webhook.Decide(t.Context(), pod("registry.example.com/team/app@"+digestA), "shop", "prod"); err != nil {
		t.Fatal(err)
	}
	if f.sindri.auths[0] != "Bearer rotated" {
		t.Errorf("Authorization = %q, want the rotated token", f.sindri.auths[0])
	}
}

func TestRefusalSentence(t *testing.T) {
	tests := []struct {
		name                          string
		digest, env, decision, reason string
		want                          string
	}{
		{"Approved", "sha256:x", "prod", "approved", "approved", "sha256:x is approved for prod"},
		{"NotApproved", "sha256:x", "prod", "denied", "not_approved", "sha256:x is not approved for prod"},
		{"UnknownEnvironment", "sha256:x", "qa", "denied", "unknown_environment", "sha256:x is not approved for qa: there is no such environment"},
		{"UnknownReasonStillDenied", "sha256:x", "prod", "denied", "novel", "sha256:x is not approved for prod"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RefusalSentence(tc.digest, tc.env, tc.decision, tc.reason); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMetrics_CountReviews(t *testing.T) {
	m := NewMetrics(prometheus.NewRegistry())
	m.review("validate", resultDenied, 0)
	m.review("validate", resultDenied, 0)
	m.upstreamError("sindri")
	if got := testutil.ToFloat64(m.reviews.WithLabelValues("validate", "denied")); got != 2 {
		t.Errorf("denied reviews = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.upstreamErrors.WithLabelValues("sindri")); got != 1 {
		t.Errorf("sindri errors = %v, want 1", got)
	}
}

func volumePod(refs ...string) *corev1.Pod {
	p := pod()
	for _, r := range refs {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: r}}})
	}
	return p
}

func TestPin_PinsImageVolumes(t *testing.T) {
	f := newFixture(t, nil)
	got, err := f.webhook.Pin(t.Context(), volumePod("docker.io/library/x:1", "registry.example.com/team/app:v1"))
	if err != nil {
		t.Fatal(err)
	}
	want := JSONPatchOp{Op: "replace", Path: "/spec/volumes/1/image/reference", Value: "registry.example.com/team/app@" + digestA}
	if len(got) != 1 || got[0] != want {
		t.Errorf("patch = %+v, want %+v", got, want)
	}
}

func TestDecide_CoversImageVolumes(t *testing.T) {
	tests := []struct {
		name    string
		pod     *corev1.Pod
		allowed bool
		want    string
	}{
		{"ForeignVolumeRefused", volumePod("docker.io/library/x@" + digestA), false, "is not from Sindri"},
		{"UnapprovedVolumeRefused", volumePod("registry.example.com/team/app@" + digestB), false, "is not approved for prod"},
		{"ApprovedVolumeAllowed", volumePod("registry.example.com/team/app@" + digestA), true, ""},
		{"EmptyReferenceRefused", volumePod(""), false, "empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			allowed, msg, _ := f.webhook.Decide(t.Context(), tc.pod, "shop", "prod")
			if allowed != tc.allowed || !strings.Contains(msg, tc.want) {
				t.Errorf("allowed=%v msg=%q", allowed, msg)
			}
		})
	}
	f := newFixture(t, nil)
	if _, err := f.webhook.Pin(t.Context(), volumePod("")); err == nil {
		t.Error("Pin must refuse an empty reference")
	}
}

func TestDecide_AnswerForAnotherQuestionFailsClosed(t *testing.T) {
	for name, body := range map[string]string{
		"OtherDigest":      `{"digest":"` + digestB + `","environment":"prod","decision":"approved","reason":"approved"}`,
		"OtherEnvironment": `{"digest":"` + digestA + `","environment":"dev","decision":"approved","reason":"approved"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
			allowed, _, err := f.webhook.Decide(t.Context(), pod("registry.example.com/team/app@"+digestA), "shop", "prod")
			if allowed || err == nil {
				t.Errorf("allowed=%v err=%v, want a denial with an error", allowed, err)
			}
		})
	}
}

func TestDecide_SentenceUsesTheRequestedDigest(t *testing.T) {
	f := newFixture(t, nil)
	_, msg, _ := f.webhook.Decide(t.Context(), pod("registry.example.com/team/app@"+digestB), "shop", "prod")
	if !strings.HasSuffix(msg, digestB+" is not approved for prod") {
		t.Errorf("msg = %q", msg)
	}
}

func TestDecide_StopsAtTheFirstUpstreamFailure(t *testing.T) {
	f := newFixture(t, nil)
	f.sindri.status = http.StatusBadGateway
	f.webhook.Decide(t.Context(), pod("registry.example.com/team/app@"+digestA, "registry.example.com/team/app@"+digestB), "shop", "prod")
	if len(f.sindri.auths) != 1 {
		t.Errorf("requests = %d, want 1", len(f.sindri.auths))
	}
}

func TestPin_DoesNotFollowRedirects(t *testing.T) {
	f := newFixture(t, nil)
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	if _, err := f.webhook.Pin(t.Context(), pod("registry.example.com/team/app:v1")); err == nil {
		t.Error("a redirect must fail closed")
	}
}
