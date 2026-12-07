//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/spj/sindri/internal/testsupport"
)

func TestServe_HuggingFaceXetWriteTokenIsMintedForAnAuthorizedWriter(t *testing.T) {
	addr := freeAddr(t)
	s := startServeOn(t, addr, testsupport.DatabaseURL(t), "",
		"publicUrl: http://"+addr+"\nrepos:\n  models: { protocol: huggingface }\n", nil)

	body, err := json.Marshal(map[string]string{"name": "widget", "organization": "acme"})
	if err != nil {
		t.Fatal(err)
	}
	create := func(r *http.Request) {
		bearer(bootstrapToken)(r)
		r.Header.Set("Content-Type", "application/json")
	}
	if r := s.request(http.MethodPost, "/huggingface/models/api/repos/create", bytes.NewReader(body), create); r.status != http.StatusOK {
		t.Fatalf("create repo = %d %s, want 200", r.status, r.body)
	}

	r := s.request(http.MethodGet, "/huggingface/models/api/models/acme/widget/xet-write-token/main", nil, bearer(bootstrapToken))
	if r.status != http.StatusOK {
		t.Fatalf("xet-write-token = %d %s, want 200", r.status, r.body)
	}
	if r.header.Get("X-Xet-Access-Token") == "" {
		t.Error("X-Xet-Access-Token is empty")
	}
	if want := "http://" + addr + "/huggingface/models/cas"; r.header.Get("X-Xet-Cas-Url") != want {
		t.Errorf("X-Xet-Cas-Url = %q, want %q", r.header.Get("X-Xet-Cas-Url"), want)
	}
	if exp, err := strconv.ParseInt(r.header.Get("X-Xet-Token-Expiration"), 10, 64); err != nil || exp <= 0 {
		t.Errorf("X-Xet-Token-Expiration = %q, want a unix time", r.header.Get("X-Xet-Token-Expiration"))
	}
	if r := s.request(http.MethodGet, "/huggingface/models/api/models/acme/widget/xet-write-token/main", nil, nil); r.status != http.StatusUnauthorized {
		t.Errorf("xet-write-token without a credential = %d, want 401", r.status)
	}
}
