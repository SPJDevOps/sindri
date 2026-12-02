package remote

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/spj/sindri/internal/registry"
)

// TestClassifyOCI_RefusalByRequestShape pins how SIN-55 reads a 403 from an OCI
// upstream: a request that reached the answer carrying a bearer token, with no
// credentials configured, reads as a hidden name; a request whose Authorization
// header was dropped on the way (a redirect off the upstream's origin) is a
// denial, and so is any refusal when credentials are configured.
func TestClassifyOCI_RefusalByRequestShape(t *testing.T) {
	t.Parallel()
	const key = "host|image"

	tests := []struct {
		name       string
		credsRef   string
		cacheToken bool
		redirect   bool // the upstream redirects to another origin that refuses
		want       error
	}{
		{name: "ACachedBearerTokenCountsAsABearerRequest", cacheToken: true, want: ErrUpstreamHidden},
		{name: "ARedirectOffOriginDropsTheTokenAndIsDenied", cacheToken: true, redirect: true, want: ErrUpstreamDenied},
		{name: "ARedirectOffOriginWithoutAnyTokenIsDenied", redirect: true, want: ErrUpstreamDenied},
		{name: "ACachedBearerTokenWithCredentialsConfiguredIsDenied", cacheToken: true, credsRef: "mirror", want: ErrUpstreamDenied},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
			offsite := httptest.NewServer(http.HandlerFunc(refuse))
			t.Cleanup(offsite.Close)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.redirect {
					http.Redirect(w, r, offsite.URL+"/v2/x", http.StatusFound)
					return
				}
				refuse(w, r)
			}))
			t.Cleanup(upstream.Close)

			c := New(Options{
				Registry:    &registry.Registry{},
				Credentials: StaticCredentials{"mirror": {Username: "u", Password: "p"}},
				HTTPClient:  ownTransport(upstream),
			})
			if tc.cacheToken {
				c.tokenCache[key] = cachedToken{token: "cached-tok", expiresAt: time.Now().Add(time.Hour)}
			}
			remote := registry.Remote{UpstreamURL: upstream.URL, CredentialsRef: tc.credsRef}
			resp, err := c.do(t.Context(), upstreamRequest{
				method: http.MethodGet, url: upstream.URL + "/v2/x", remote: remote, tokenKey: key,
			})
			if err != nil {
				t.Fatalf("do: %v", err)
			}
			_ = resp.Body.Close()

			got := c.classifyOCI(t.Context(), "hub", remote, resp)
			if !errors.Is(got, tc.want) {
				t.Fatalf("classifyOCI = %v, want %v", got, tc.want)
			}
			if errors.Is(tc.want, ErrUpstreamDenied) && errors.Is(got, ErrUpstreamHidden) {
				t.Fatalf("classifyOCI = %v, a denial must not read as hidden", got)
			}
		})
	}
}
