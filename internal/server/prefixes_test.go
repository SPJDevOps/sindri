package server

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

func TestPublicPrefixes_EveryMountIsAPublicPrefixAndEveryPrefixIsMounted(t *testing.T) {
	s := &Server{}
	var mounted []string
	for prefix := range s.mounts() {
		mounted = append(mounted, prefix)
	}
	slices.Sort(mounted)
	public := slices.Sorted(slices.Values(PublicPrefixes()))
	if !slices.Equal(mounted, public) {
		t.Fatalf("mounts() serves %v but PublicPrefixes() is %v; add the new prefix to both", mounted, public)
	}
}

// chartPrefixes reads the Prefix paths the Helm chart's Ingress publishes from
// its `range list "..."` line.
func chartPrefixes(t *testing.T) []string {
	t.Helper()
	path := filepath.Join("..", "..", "charts", "sindri", "templates", "ingress.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	line := regexp.MustCompile(`range list((?:\s+"[^"]+")+)\s*\}\}`).FindSubmatch(raw)
	if line == nil {
		t.Fatalf("%s: no `range list \"...\"` of Prefix paths found; update this test with the template", path)
	}
	var got []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(line[1], -1) {
		got = append(got, string(m[1]))
	}
	return got
}

func TestIngress_PublishesExactlyTheServersPublicPrefixes(t *testing.T) {
	chart := slices.Sorted(slices.Values(chartPrefixes(t)))
	public := slices.Sorted(slices.Values(PublicPrefixes()))
	if !slices.Equal(chart, public) {
		t.Fatalf("charts/sindri/templates/ingress.yaml publishes %v, but the server serves %v; keep the Ingress list in step with PublicPrefixes()", chart, public)
	}
}

func TestIngress_NeverPublishesTheOperationalEndpoints(t *testing.T) {
	// A Prefix of "/" would publish everything, the operational endpoints too.
	for _, p := range chartPrefixes(t) {
		if slices.Contains([]string{"/", "/healthz", "/readyz", "/metrics"}, p) {
			t.Errorf("the Ingress publishes %q as a Prefix, which exposes unauthenticated operational endpoints (ADR 28)", p)
		}
	}
}
