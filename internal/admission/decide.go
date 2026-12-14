package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/spj/sindri/internal/model"
)

const maxContextLen = 253

// decisionAnswer is the part of GET /api/v1/decisions the webhook reads.
type decisionAnswer struct {
	Digest      string `json:"digest"`
	Environment string `json:"environment"`
	Decision    string `json:"decision"`
	Reason      string `json:"reason"`
}

// RefusalSentence is the one sentence that says what a decision means. It
// carries the same words as lifecycle.RefusalMessage, built from the fields of
// the API's answer because this package may not import lifecycle; a test in
// cmd/sindri holds the two together.
func RefusalSentence(digest, environment, decision, reason string) string {
	if reason == "" && decision == "approved" {
		reason = "approved"
	}
	switch reason {
	case "approved":
		return fmt.Sprintf("%s is approved for %s", digest, environment)
	case "unknown_environment":
		return fmt.Sprintf("%s is not approved for %s: there is no such environment", digest, environment)
	default:
		return fmt.Sprintf("%s is not approved for %s", digest, environment)
	}
}

// Decide says whether every image of the pod may run in the environment. The
// message of a refusal lists every refused image, so one apply shows all the
// problems. A non-nil error means Sindri could not answer; allowed is then
// false and message still says what failed.
func (w *Webhook) Decide(ctx context.Context, pod *corev1.Pod, namespace, environment string) (bool, string, error) {
	return w.decide(ctx, pod, namespace, environment, nil)
}

func (w *Webhook) decide(ctx context.Context, pod *corev1.Pod, namespace, environment string, skip imageSkips) (bool, string, error) {
	workload := workloadOf(pod)
	var refused []string
	token := ""
	seen := map[string]bool{}
	for _, pi := range podImages(pod, skip) {
		if seen[pi.image] {
			continue
		}
		seen[pi.image] = true
		img := w.classify(pi.image)
		switch {
		case img.invalid:
			refused = append(refused, invalidImage(pi.image).Error())
			continue
		case !img.sindri:
			refused = append(refused, fmt.Sprintf("%s is not from Sindri; namespace %s accepts only images from %s",
				pi.image, namespace, strings.Join(w.listed, ", ")))
			continue
		case img.digest == "":
			refused = append(refused, fmt.Sprintf("%s is not pinned to a digest", pi.image))
			continue
		}
		if token == "" {
			var err error
			if token, err = w.readToken(); err != nil {
				return false, sindriMessage(err), err
			}
		}
		ans, err := w.askDecision(ctx, token, img.digest, environment, namespace, workload)
		if err != nil {
			// Stop at the first failure: a hanging Sindri must not
			// multiply the timeout by the number of images.
			refused = append(refused, sindriMessage(err))
			return false, strings.Join(refused, "; "), err
		}
		if ans.Decision != "approved" {
			refused = append(refused, pi.image+": "+RefusalSentence(img.digest, environment, ans.Decision, ans.Reason))
		}
	}
	if len(refused) == 0 {
		return true, "", nil
	}
	return false, strings.Join(refused, "; "), nil
}

func sindriMessage(err error) string {
	var ue *upstreamError
	if errors.As(err, &ue) {
		return ue.Message
	}
	var ref *RefusalError
	if errors.As(err, &ref) {
		return ref.Message
	}
	return err.Error()
}

func (w *Webhook) askDecision(ctx context.Context, token, digest, environment, namespace, workload string) (decisionAnswer, error) {
	if _, err := model.ParseDigest(digest); err != nil {
		return decisionAnswer{}, &RefusalError{Message: fmt.Sprintf("%s is not a valid digest", digest)}
	}
	q := url.Values{}
	q.Set("digest", digest)
	q.Set("environment", environment)
	if w.opts.Cluster != "" {
		q.Set("cluster", w.opts.Cluster)
	}
	q.Set("namespace", namespace)
	q.Set("workload", workload)
	u := w.opts.SindriURL.JoinPath("api", "v1", "decisions")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return decisionAnswer{}, sindriError("the request to Sindri could not be built", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := w.opts.HTTPClient.Do(req)
	if err != nil {
		return decisionAnswer{}, sindriError(fmt.Sprintf("Sindri could not be reached to decide %s", digest), err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return decisionAnswer{}, sindriError(fmt.Sprintf("Sindri answered %d when asked to decide %s", resp.StatusCode, digest), nil)
	}
	var ans decisionAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ans); err != nil {
		return decisionAnswer{}, sindriError(fmt.Sprintf("Sindri's answer about %s could not be read", digest), err)
	}
	if ans.Digest != digest || ans.Environment != environment {
		return decisionAnswer{}, sindriError(fmt.Sprintf("Sindri answered a different question than the one asked about %s", digest), nil)
	}
	if ans.Decision != "approved" && ans.Decision != "denied" {
		return decisionAnswer{}, sindriError(fmt.Sprintf("Sindri's answer about %s was neither approved nor denied", digest), nil)
	}
	return ans, nil
}

// workloadOf names what created the pod: its controller as Kind/name, else
// Pod/name (or generateName). The result fits the decision API's charset.
func workloadOf(pod *corev1.Pod) string {
	w := ""
	for _, o := range pod.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			w = o.Kind + "/" + o.Name
			break
		}
	}
	if w == "" {
		name := pod.Name
		if name == "" {
			name = pod.GenerateName
		}
		w = "Pod"
		if name != "" {
			w += "/" + name
		}
	}
	var b strings.Builder
	for _, r := range w {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/", r)) {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > maxContextLen {
		out = out[:maxContextLen]
	}
	return out
}
