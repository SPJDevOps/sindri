// Package admission is the Kubernetes admission webhook that pins image tags to
// digests through Sindri and refuses pods whose digests Sindri has not approved
// for the namespace's environment (SIN-40).
//
// It is adapter-level: it talks to Sindri only over HTTP and imports no other
// Sindri package than model. Every failure to reach Sindri or the Kubernetes
// API denies the pod, because an admission controller that fails open is a
// bypass.
package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/distribution/reference"
)

// DefaultEnvironmentLabel names the namespace label that holds its environment.
const DefaultEnvironmentLabel = "sindri.dev/environment"

// upstreamTimeout bounds one whole call to Sindri.
const upstreamTimeout = 5 * time.Second

// admissionUser is the Basic-auth username for manifest lookups; the machine
// token is the password.
const admissionUser = "sindri-admission"

// NamespaceLabeler reads a namespace's labels.
type NamespaceLabeler interface {
	Labels(ctx context.Context, namespace string) (map[string]string, error)
}

// Options configures a Webhook.
type Options struct {
	// SindriURL is where the webhook reaches Sindri, usually the in-cluster Service.
	SindriURL *url.URL
	// Registries are the image hosts (host[:port]) that mean "this Sindri".
	// Empty means the host of SindriURL.
	Registries []string
	// TokenFile holds the machine token; it is re-read on every call.
	TokenFile string
	// Cluster is sent with each decision query so the log says where it came from.
	Cluster string
	// EnvironmentLabel is the namespace label naming its environment.
	EnvironmentLabel string
	// Authenticate decides whether the caller of /mutate and /validate may be
	// answered. It runs before the request body is read. Nil accepts every
	// caller. It is never called for /healthz.
	Authenticate func(*http.Request) error
	HTTPClient   *http.Client
	Namespaces   NamespaceLabeler
	Metrics      *Metrics
	Logger       *slog.Logger
}

// Webhook decides admission reviews.
type Webhook struct {
	opts       Options
	registries map[string]bool
	// listed is the registries in the order given, for messages.
	listed []string
}

// New validates the options and fills their defaults.
func New(opts Options) (*Webhook, error) {
	if opts.SindriURL == nil || opts.SindriURL.Host == "" {
		return nil, errors.New("the admission webhook needs the URL of Sindri")
	}
	if opts.TokenFile == "" {
		return nil, errors.New("the admission webhook needs a token file")
	}
	if opts.Namespaces == nil {
		return nil, errors.New("the admission webhook needs a way to read namespace labels")
	}
	if len(opts.Registries) == 0 {
		opts.Registries = []string{opts.SindriURL.Host}
	}
	if opts.EnvironmentLabel == "" {
		opts.EnvironmentLabel = DefaultEnvironmentLabel
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{
			Timeout: upstreamTimeout,
			// A redirect is a non-200 answer, and so a denial.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if opts.Metrics == nil {
		opts.Metrics = NewMetrics(nil)
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	w := &Webhook{opts: opts, registries: make(map[string]bool, len(opts.Registries)), listed: opts.Registries}
	for _, r := range opts.Registries {
		w.registries[strings.ToLower(r)] = true
	}
	return w, nil
}

// RefusalError is a deliberate refusal: Error is the sentence to show the user.
type RefusalError struct{ Message string }

func (e *RefusalError) Error() string { return e.Message }

// upstreamError is a failure to get an answer. Message is the sentence for the
// user; Err is the cause, which is logged and never shown.
type upstreamError struct {
	Target  string // "sindri" or "kubernetes"
	Message string
	Err     error
}

func (e *upstreamError) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

func (e *upstreamError) Unwrap() error { return e.Err }

func sindriError(message string, cause error) error {
	return &upstreamError{Target: "sindri", Message: message, Err: cause}
}

// readToken reads the machine token fresh, so a rotated Secret takes effect.
func (w *Webhook) readToken() (string, error) {
	b, err := os.ReadFile(w.opts.TokenFile)
	if err != nil {
		return "", sindriError("the Sindri token could not be read", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", sindriError("the Sindri token file is empty", nil)
	}
	return tok, nil
}

// image is one container image reference, classified.
type image struct {
	raw     string
	named   reference.Named
	sindri  bool
	digest  string // empty when unpinned
	tag     string
	host    string
	path    string
	invalid bool
}

func (w *Webhook) classify(raw string) image {
	img := image{raw: raw}
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		img.invalid = true
		return img
	}
	img.named = named
	img.host = reference.Domain(named)
	img.path = reference.Path(named)
	img.sindri = w.registries[strings.ToLower(img.host)]
	if d, ok := named.(reference.Digested); ok {
		img.digest = d.Digest().String()
	}
	if t, ok := reference.TagNameOnly(named).(reference.Tagged); ok {
		img.tag = t.Tag()
	}
	return img
}

func invalidImage(raw string) error {
	if raw == "" {
		return &RefusalError{Message: "an image reference is empty"}
	}
	return &RefusalError{Message: fmt.Sprintf("%s is not a valid image reference", raw)}
}
