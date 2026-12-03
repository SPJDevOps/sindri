package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func runRotate(t *testing.T, server string) (string, error) {
	t.Helper()
	t.Setenv("SINDRI_TOKEN", "secret")
	cmd := newHuggingFaceCmd()
	cmd.SetArgs([]string{"rotate-signing-key", "--server", server})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

func TestRotateSigningKeyCommand_PostsWithTheTokenAndReportsTheKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/huggingface/signing-key/rotate" || r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"key_id":"abc123","keys":2,"removed":0}`))
	}))
	t.Cleanup(srv.Close)
	out, err := runRotate(t, srv.URL)
	if err != nil || !strings.Contains(out, "signing key abc123 is current; 2 keys verify, 0 removed") {
		t.Fatalf("rotate-signing-key = %q, %v", out, err)
	}
}

func TestRotateSigningKeyCommand_ReportsARefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":"FORBIDDEN","message":"needs the admin role"}`))
	}))
	t.Cleanup(srv.Close)
	if _, err := runRotate(t, srv.URL); err == nil || !strings.Contains(err.Error(), "FORBIDDEN") {
		t.Fatalf("a refusal = %v, want the server's code", err)
	}
}

func TestRotateSigningKeyCommand_RevokePreviousAsksTheServerToRevoke(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"key_id":"k2","keys":1,"removed":2}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SINDRI_TOKEN", "secret")
	cmd := newHuggingFaceCmd()
	cmd.SetArgs([]string{"rotate-signing-key", "--revoke-previous", "--server", srv.URL})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.ExecuteContext(t.Context()); err != nil || query != "revoke_previous=true" {
		t.Fatalf("query %q, %v, want revoke_previous=true", query, err)
	}
}
