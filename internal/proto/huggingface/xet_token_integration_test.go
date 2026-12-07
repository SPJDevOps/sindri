//go:build integration

package huggingface

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

const xetWritePath = "/api/models/acme/widget/xet-write-token/main"

func TestHFXetToken_WriteTokenResponseAgreesWithItsHeaders(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	r := f.do(writerToken, http.MethodGet, "/huggingface/"+hostedRepo+xetWritePath, nil)
	if r.status != http.StatusOK {
		t.Fatalf("xet-write-token = %d %s, want 200", r.status, r.body)
	}
	var body struct {
		AccessToken string `json:"accessToken"`
		Exp         int64  `json:"exp"`
		CasURL      string `json:"casUrl"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatalf("decoding %s: %v", r.body, err)
	}
	if body.AccessToken == "" || body.CasURL != f.ts.URL+"/huggingface/"+hostedRepo+"/cas" {
		t.Fatalf("body = %+v", body)
	}
	if got := r.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := r.header.Get("X-Xet-Access-Token"); got != body.AccessToken {
		t.Errorf("X-Xet-Access-Token disagrees with the body")
	}
	if got := r.header.Get("X-Xet-Token-Expiration"); got != strconv.FormatInt(body.Exp, 10) {
		t.Errorf("X-Xet-Token-Expiration = %q, body exp %d", got, body.Exp)
	}
	if got := r.header.Get("X-Xet-Cas-Url"); got != body.CasURL {
		t.Errorf("X-Xet-Cas-Url = %q, want %q", got, body.CasURL)
	}
	g, err := newKeyring(f.reg, f.now).verifyXetToken(t.Context(), hostedRepo, body.AccessToken)
	if err != nil || g.actor != "token:writer" {
		t.Errorf("token verifies as %q, %v; want token:writer", g.actor, err)
	}
	if _, err := newKeyring(f.reg, f.now).verifyXetToken(t.Context(), otherRepo, body.AccessToken); err == nil {
		t.Errorf("token verifies for another repository")
	}
}

func TestHFXetToken_WriteTokenAuthorizesEveryCall(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	tests := []struct {
		name, repo, token, method string
		want                      int
	}{
		{"ReadOnlyCallerIsForbidden", hostedRepo, readerToken, http.MethodGet, http.StatusForbidden},
		{"NonMemberSeesNoRepository", hostedRepo, outsiderToken, http.MethodGet, http.StatusNotFound},
		{"ProxyRepositoryIsRefused", proxyRepo, adminToken, http.MethodGet, http.StatusMethodNotAllowed},
		{"VirtualRepositoryIsRefused", virtualRepo, adminToken, http.MethodGet, http.StatusMethodNotAllowed},
		{"OtherMethodsAreRefused", hostedRepo, writerToken, http.MethodPost, http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := f.do(tc.token, tc.method, "/huggingface/"+tc.repo+xetWritePath, nil)
			if r.status != tc.want {
				t.Fatalf("= %d %s, want %d", r.status, r.body, tc.want)
			}
			if r.header.Get("X-Xet-Access-Token") != "" {
				t.Errorf("a refused call carried a token")
			}
		})
	}
}

func TestHFXetToken_ReadTokenIsNotServed(t *testing.T) {
	f := newFixture(t, fixtureOptions{enableXet: true})
	f.createID(writerToken, hostedRepo, "acme/widget")
	r := f.do(writerToken, http.MethodGet, "/huggingface/"+hostedRepo+"/api/models/acme/widget/xet-read-token/main", nil)
	if r.status != http.StatusMethodNotAllowed || r.header.Get("X-Xet-Access-Token") != "" {
		t.Fatalf("xet-read-token = %d %s, want 405 and no token", r.status, r.body)
	}
	if r := f.do(outsiderToken, http.MethodGet, "/huggingface/"+hostedRepo+"/api/models/acme/widget/xet-read-token/main", nil); r.status != http.StatusNotFound {
		t.Errorf("xet-read-token by a non-member = %d, want 404", r.status)
	}
}

func TestHFXetToken_WithXetDisabledTheAnswerIsTheOldOne(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.createID(writerToken, hostedRepo, "acme/widget")
	r := f.do(writerToken, http.MethodGet, "/huggingface/"+hostedRepo+xetWritePath, nil)
	if r.status != http.StatusMethodNotAllowed || r.header.Get("X-Xet-Access-Token") != "" {
		t.Fatalf("xet-write-token = %d %s, want 405", r.status, r.body)
	}
}
