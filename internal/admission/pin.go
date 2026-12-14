package admission

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"

	"github.com/spj/sindri/internal/model"
)

// JSONPatchOp is one RFC 6902 operation. Only image replacements are made.
type JSONPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

const manifestAccept = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.docker.distribution.manifest.v2+json"

// podImage is one image field of a pod and the JSON pointer that reaches it.
type podImage struct {
	path  string
	image string
}

// podImages lists the image fields of pod, leaving out the paths in skip.
func podImages(pod *corev1.Pod, skip imageSkips) []podImage {
	var out []podImage
	for i, c := range pod.Spec.Containers {
		out = append(out, podImage{"/spec/containers/" + strconv.Itoa(i) + "/image", c.Image})
	}
	for i, c := range pod.Spec.InitContainers {
		out = append(out, podImage{"/spec/initContainers/" + strconv.Itoa(i) + "/image", c.Image})
	}
	for i, c := range pod.Spec.EphemeralContainers {
		out = append(out, podImage{"/spec/ephemeralContainers/" + strconv.Itoa(i) + "/image", c.Image})
	}
	for i, v := range pod.Spec.Volumes {
		if v.Image != nil {
			out = append(out, podImage{"/spec/volumes/" + strconv.Itoa(i) + "/image/reference", v.Image.Reference})
		}
	}
	return slices.DeleteFunc(out, func(pi podImage) bool { return skip[pi.path] })
}

// Pin returns the patch that replaces each Sindri image's tag with the digest
// Sindri serves for it. Images that are foreign or already pinned are left
// alone; validation refuses the foreign ones. A tag Sindri does not have is a
// *RefusalError; anything else that goes wrong is an error and no patch.
func (w *Webhook) Pin(ctx context.Context, pod *corev1.Pod) ([]JSONPatchOp, error) {
	return w.pin(ctx, pod, nil)
}

func (w *Webhook) pin(ctx context.Context, pod *corev1.Pod, skip imageSkips) ([]JSONPatchOp, error) {
	var ops []JSONPatchOp
	resolved := map[string]string{}
	token := ""
	for _, pi := range podImages(pod, skip) {
		img := w.classify(pi.image)
		if img.invalid {
			return nil, invalidImage(pi.image)
		}
		if !img.sindri || img.digest != "" {
			continue
		}
		pinned, ok := resolved[pi.image]
		if !ok {
			if token == "" {
				var err error
				if token, err = w.readToken(); err != nil {
					return nil, err
				}
			}
			d, err := w.headManifest(ctx, token, img)
			if err != nil {
				return nil, err
			}
			pinned = img.host + "/" + img.path + "@" + d
			resolved[pi.image] = pinned
		}
		ops = append(ops, JSONPatchOp{Op: "replace", Path: pi.path, Value: pinned})
	}
	return ops, nil
}

// headManifest asks Sindri which digest a tag points at.
func (w *Webhook) headManifest(ctx context.Context, token string, img image) (string, error) {
	u := w.opts.SindriURL.JoinPath("v2", img.path, "manifests", img.tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return "", sindriError(fmt.Sprintf("the request to pin %s could not be built", img.raw), err)
	}
	req.SetBasicAuth(admissionUser, token)
	req.Header.Set("Accept", manifestAccept)
	resp, err := w.opts.HTTPClient.Do(req)
	if err != nil {
		return "", sindriError(fmt.Sprintf("Sindri could not be reached to pin %s", img.raw), err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", &RefusalError{Message: fmt.Sprintf("%s is not in Sindri", img.raw)}
	default:
		return "", sindriError(fmt.Sprintf("Sindri answered %d when asked to pin %s", resp.StatusCode, img.raw), nil)
	}
	d, err := model.ParseDigest(resp.Header.Get("Docker-Content-Digest"))
	if err != nil {
		return "", sindriError(fmt.Sprintf("Sindri did not say which digest %s is", img.raw), err)
	}
	return d.String(), nil
}
