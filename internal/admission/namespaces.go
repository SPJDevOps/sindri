package admission

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Paths of the in-cluster service account credentials.
const (
	ServiceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // G101: a file path, not a credential
	ServiceAccountCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// namespaceName is a DNS label, which is all a namespace may be.
var namespaceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// InClusterNamespaces reads namespace labels with one REST call each and no
// cache, so relabelling a namespace takes effect at once. It is not a
// Kubernetes client: it needs only GET on namespaces.
type InClusterNamespaces struct {
	client    *http.Client
	tokenPath string
	host      string
}

// NewInClusterNamespaces builds a reader for the API server at host
// (host:port, from KUBERNETES_SERVICE_HOST and _PORT in production).
func NewInClusterNamespaces(tokenPath, caPath, host string) (*InClusterNamespaces, error) {
	if host == "" {
		return nil, errors.New("the Kubernetes API host is not set; is the webhook running in a cluster")
	}
	ca, err := os.ReadFile(caPath) //nolint:gosec // G304: the path is operator configuration
	if err != nil {
		return nil, fmt.Errorf("reading the cluster CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("the cluster CA certificate at %s holds no certificate", caPath)
	}
	return &InClusterNamespaces{
		client: &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
		tokenPath: tokenPath,
		host:      host,
	}, nil
}

// Labels returns the labels of the namespace. Any failure is an error.
func (n *InClusterNamespaces) Labels(ctx context.Context, namespace string) (map[string]string, error) {
	if !namespaceName.MatchString(namespace) {
		return nil, fmt.Errorf("%q is not a namespace name", namespace)
	}
	tok, err := os.ReadFile(n.tokenPath) //nolint:gosec // G703: the path is operator configuration, not request input
	if err != nil {
		return nil, fmt.Errorf("reading the service account token: %w", err)
	}
	u := url.URL{Scheme: "https", Host: n.host, Path: "/api/v1/namespaces/" + namespace}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building the namespace request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Accept", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reading namespace %s: %w", namespace, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the Kubernetes API answered %d for namespace %s", resp.StatusCode, namespace)
	}
	var body struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding namespace %s: %w", namespace, err)
	}
	return body.Metadata.Labels, nil
}
