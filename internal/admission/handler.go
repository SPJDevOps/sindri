package admission

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const maxReviewBytes = 4 << 20

// Handler serves POST /mutate, POST /validate and GET /healthz.
func (w *Webhook) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mutate", w.review("mutate", w.mutate))
	mux.HandleFunc("POST /validate", w.review("validate", w.validate))
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(rw, "ok\n")
	})
	return mux
}

// unauthenticatedMessage is what a refused caller reads. It says what is
// needed and not which names are accepted.
const unauthenticatedMessage = "this webhook accepts only callers with a client certificate from its configured CA"

// verdict is what one webhook decided about one request.
type verdict struct {
	allowed bool
	message string
	patch   []JSONPatchOp
	result  string
}

func (w *Webhook) review(name string, decide func(*http.Request, *admissionv1.AdmissionRequest, *corev1.Pod, imageSkips) verdict) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		start := time.Now()
		if auth := w.opts.Authenticate; auth != nil {
			if err := auth(r); err != nil {
				// Not an AdmissionReview answer: a non-200 makes the API server
				// apply the webhook's failurePolicy, and nothing reaches Sindri.
				w.opts.Metrics.review(name, resultUnauthenticated, time.Since(start))
				w.opts.Logger.WarnContext(r.Context(), "admission caller refused", "webhook", name,
					"remote", r.RemoteAddr, "reason", err.Error())
				http.Error(rw, unauthenticatedMessage, http.StatusForbidden)
				return
			}
		}
		var in admissionv1.AdmissionReview
		body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, maxReviewBytes))
		if err == nil {
			err = json.Unmarshal(body, &in)
		}
		if err != nil || in.Request == nil {
			http.Error(rw, "the body is not an AdmissionReview with a request", http.StatusBadRequest)
			return
		}
		req := in.Request
		v := w.decodeAndDecide(r, req, decide)
		w.opts.Metrics.review(name, v.result, time.Since(start))
		w.opts.Logger.InfoContext(r.Context(), "admission review", "webhook", name, "uid", string(req.UID),
			"namespace", req.Namespace, "result", v.result)

		resp := &admissionv1.AdmissionResponse{UID: req.UID, Allowed: v.allowed}
		if !v.allowed {
			resp.Result = &metav1.Status{Status: metav1.StatusFailure, Code: http.StatusForbidden,
				Reason: metav1.StatusReasonForbidden, Message: v.message}
		}
		if len(v.patch) > 0 {
			patch, err := json.Marshal(v.patch)
			if err != nil {
				http.Error(rw, "the patch could not be encoded", http.StatusInternalServerError)
				return
			}
			pt := admissionv1.PatchTypeJSONPatch
			resp.Patch, resp.PatchType = patch, &pt
		}
		out := admissionv1.AdmissionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
			Response: resp,
		}
		rw.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(rw).Encode(out); err != nil {
			w.opts.Logger.WarnContext(r.Context(), "writing admission response failed", "uid", string(req.UID), "error", err)
		}
	}
}

// decodeAndDecide turns the request object into a Pod, failing closed when it
// is not one.
func (w *Webhook) decodeAndDecide(r *http.Request, req *admissionv1.AdmissionRequest,
	decide func(*http.Request, *admissionv1.AdmissionRequest, *corev1.Pod, imageSkips) verdict) verdict {
	if req.Kind.Kind != "Pod" {
		return verdict{message: fmt.Sprintf("this webhook reviews only pods, not %s", req.Kind.Kind), result: resultDenied}
	}
	var skip imageSkips
	var pod corev1.Pod
	if err := json.Unmarshal(req.Object.Raw, &pod); err != nil {
		return verdict{message: "the pod in the admission request could not be read", result: resultError}
	}
	isEphemeral := req.SubResource == "ephemeralcontainers"
	if isEphemeral {
		// Regular containers and volumes were decided when the pod was
		// created; only what this update adds is in question.
		pod.Spec.Containers, pod.Spec.InitContainers, pod.Spec.Volumes = nil, nil, nil
	}
	if isEphemeral || (req.SubResource == "" && req.Operation == admissionv1.Update) {
		// An update can swap an image on a running pod (`kubectl set image`),
		// so every image that differs from the old pod's is in question. The
		// others were decided when they were set and stay out of it, so an
		// update to labels needs no call to Sindri, and a debug container
		// added later does not re-decide the ones already there.
		var old corev1.Pod
		if len(req.OldObject.Raw) == 0 || json.Unmarshal(req.OldObject.Raw, &old) != nil {
			return verdict{message: "the previous version of the pod in the admission request could not be read", result: resultError}
		}
		skip = unchangedImages(&pod, &old)
	}
	return decide(r, req, &pod, skip)
}

// failure maps an error from Pin or Decide to a verdict that denies.
func (w *Webhook) failure(r *http.Request, req *admissionv1.AdmissionRequest, err error) verdict {
	var ref *RefusalError
	if errors.As(err, &ref) {
		return verdict{message: ref.Message, result: resultDenied}
	}
	msg := err.Error()
	var up *upstreamError
	if errors.As(err, &up) {
		w.opts.Metrics.upstreamError(up.Target)
		msg = up.Message
		w.opts.Logger.WarnContext(r.Context(), "upstream failure", "uid", string(req.UID), "target", up.Target, "error", up.Err)
	}
	return verdict{message: msg, result: resultError}
}

func (w *Webhook) mutate(r *http.Request, req *admissionv1.AdmissionRequest, pod *corev1.Pod, skip imageSkips) verdict {
	patch, err := w.pin(r.Context(), pod, skip)
	if err != nil {
		return w.failure(r, req, err)
	}
	return verdict{allowed: true, patch: patch, result: resultAllowed}
}

func (w *Webhook) validate(r *http.Request, req *admissionv1.AdmissionRequest, pod *corev1.Pod, skip imageSkips) verdict {
	namespace := req.Namespace
	if namespace == "" {
		namespace = pod.Namespace
	}
	labels, err := w.opts.Namespaces.Labels(r.Context(), namespace)
	if err != nil {
		w.opts.Metrics.upstreamError("kubernetes")
		w.opts.Logger.WarnContext(r.Context(), "namespace lookup failed", "uid", string(req.UID), "namespace", namespace, "error", err)
		return verdict{message: fmt.Sprintf("the labels of namespace %s could not be read", namespace), result: resultError}
	}
	environment := labels[w.opts.EnvironmentLabel]
	if environment == "" {
		return verdict{allowed: true, result: resultAllowed}
	}
	allowed, msg, err := w.decide(r.Context(), pod, namespace, environment, skip)
	if err != nil {
		v := w.failure(r, req, err)
		v.message = msg
		return v
	}
	if !allowed {
		return verdict{message: msg, result: resultDenied}
	}
	return verdict{allowed: true, result: resultAllowed}
}

// imageSkips holds the JSON pointers of image fields that are not in question.
type imageSkips map[string]bool

// unchangedImages finds every image of pod that is the same as the one at the
// same index and field of old.
func unchangedImages(pod, old *corev1.Pod) imageSkips {
	oldByPath := map[string]string{}
	for _, pi := range podImages(old, nil) {
		oldByPath[pi.path] = pi.image
	}
	skip := imageSkips{}
	for _, pi := range podImages(pod, nil) {
		if prev, ok := oldByPath[pi.path]; ok && prev == pi.image {
			skip[pi.path] = true
		}
	}
	return skip
}
