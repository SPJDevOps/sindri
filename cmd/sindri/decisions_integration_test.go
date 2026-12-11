//go:build integration

package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/testsupport"
)

func TestServe_DecisionsAreRecordedAndRetentionPrunesThem(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	s := startServe(t, url, "worker:\n  retention:\n    interval: 1s\n    decisions: 1h\n", fastWorker)

	digest := "sha256:" + strings.Repeat("0", 64)
	r := s.request(http.MethodGet, "/api/v1/decisions?digest="+digest+"&environment=prod&cluster=kind-1&namespace=ns&workload=web", nil, bearer(bootstrapToken))
	if r.status != http.StatusOK {
		t.Fatalf("decisions: %d %s", r.status, r.body)
	}

	database, err := db.Open(t.Context(), testsupport.DBOptions(url))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer database.Close()
	count := func(ctx context.Context, where string) int {
		var n int
		if err := database.Pool().QueryRow(ctx, "SELECT count(*) FROM admission_decisions WHERE "+where).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	waitFor(t, "the decision to be written", func() bool {
		return count(t.Context(), "cluster = 'kind-1' AND namespace = 'ns' AND workload = 'web' AND subject <> ''") == 1
	})

	// An old row, which the purge job (every second here) must remove while
	// keeping the fresh one.
	if _, err := database.Pool().Exec(t.Context(),
		`INSERT INTO admission_decisions (at, digest, environment, decision, reason, subject)
		 VALUES (now() - interval '2 hours', $1, 'prod', 'denied', 'not_approved', 'old')`, digest); err != nil {
		t.Fatalf("insert: %v", err)
	}
	waitFor(t, "retention to delete the old decision", func() bool { return count(t.Context(), "subject = 'old'") == 0 })
	if n := count(t.Context(), "cluster = 'kind-1'"); n != 1 {
		t.Fatalf("fresh decisions left = %d, want 1", n)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
