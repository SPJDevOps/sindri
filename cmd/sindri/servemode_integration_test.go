//go:build integration

package main

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/config"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/queue"
	"github.com/spj/sindri/internal/testsupport"
	"github.com/spj/sindri/internal/version"
)

func withMode(mode serveMode) func(*serveHooks) {
	return func(h *serveHooks) {
		fastWorker(h)
		h.build.Mode = mode
		h.build.HeartbeatEvery = 50 * time.Millisecond
	}
}

type instanceRow struct {
	ID, Mode, Version, ConfigHash string
	Stopped                       bool
}

func instances(t *testing.T, url string) []instanceRow {
	t.Helper()
	database, err := db.Open(t.Context(), testsupport.DBOptions(url))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer database.Close()
	rows, err := database.Pool().Query(t.Context(),
		`SELECT id, mode, version, config_hash, stopped_at IS NOT NULL FROM instances ORDER BY started_at`)
	if err != nil {
		t.Fatalf("querying instances: %v", err)
	}
	defer rows.Close()
	var out []instanceRow
	for rows.Next() {
		var r instanceRow
		if err := rows.Scan(&r.ID, &r.Mode, &r.Version, &r.ConfigHash, &r.Stopped); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// edit rewrites the config file's text and signals a reload.
func (s *stack) edit(old, replacement string) {
	s.t.Helper()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		s.t.Fatal(err)
	}
	if !strings.Contains(string(raw), old) {
		s.t.Fatalf("%q is not in the config file", old)
	}
	if err := os.WriteFile(s.path, []byte(strings.Replace(string(raw), old, replacement, 1)), 0o600); err != nil {
		s.t.Fatal(err)
	}
	s.reload <- os.Interrupt
}

func fingerprintKey(t *testing.T, url string) []byte {
	t.Helper()
	database, err := db.Open(t.Context(), testsupport.DBOptions(url))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	key, err := database.Queries().GetFingerprintKey(t.Context())
	if err != nil {
		t.Fatalf("reading the fingerprint key: %v", err)
	}
	return key
}

func TestServe_WorkerOnlyWithWorkerDisabledRefusesToStart(t *testing.T) {
	path := t.TempDir() + "/sindri.yaml"
	body := "listen: 127.0.0.1:0\nstorage: " + t.TempDir() + "\ndatabase: " + testsupport.DatabaseURL(t) + "\nworker: false\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err := serve(t.Context(), path, serveHooks{build: buildOptions{Mode: serveWorker}})
	if err == nil || !strings.Contains(err.Error(), "worker.enabled") {
		t.Fatalf("serve = %v, want a refusal naming worker.enabled", err)
	}
}

func TestServe_WorkerOnlyServesOnlyHealthAndMetrics(t *testing.T) {
	s := startServe(t, testsupport.DatabaseURL(t), "", withMode(serveWorker))
	for path, want := range map[string]int{
		"/healthz":                http.StatusOK,
		"/readyz":                 http.StatusOK,
		"/metrics":                http.StatusOK,
		"/v2/":                    http.StatusNotFound,
		"/api/v1/gc":              http.StatusNotFound,
		"/api/v1/repositories":    http.StatusNotFound,
		"/pypi/simple/":           http.StatusNotFound,
		"/npm/x":                  http.StatusNotFound,
		"/huggingface/api/models": http.StatusNotFound,
		"/ui/":                    http.StatusNotFound,
	} {
		if r := s.request(http.MethodGet, path, nil, bearer(bootstrapToken)); r.status != want {
			t.Errorf("GET %s = %d, want %d", path, r.status, want)
		}
	}
}

func TestServe_WorkerOnlyDrainsJobsAnAPIOnlyServerQueued(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	api := startServe(t, url, "", withMode(serveAPI))
	id := api.startGC()
	time.Sleep(300 * time.Millisecond)
	if j := api.job(id); j.State != queue.StateQueued {
		t.Fatalf("job = %+v; an API-only server must leave it queued", j)
	}

	startServe(t, url, "", withMode(serveWorker))
	eventually(t, "the worker-only process to finish the job", func() bool { return api.job(id).Done() })
	if j := api.job(id); j.State != queue.StateSucceeded {
		t.Fatalf("job = %+v", j)
	}
}

func TestServe_APIOnlyLeavesJobsQueuedDespiteWorkerEnabled(t *testing.T) {
	s := startServe(t, testsupport.DatabaseURL(t), "worker: true\n", withMode(serveAPI))
	id := s.startGC()
	time.Sleep(500 * time.Millisecond)
	if j := s.job(id); j.State != queue.StateQueued {
		t.Fatalf("job = %+v; --api-only must run no worker lanes", j)
	}
}

func TestServe_WorkerOnlySkipsReconcileButAppliesReloadableSettings(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	const desired = "\n# --- desired\nrepos:\n  docker: { protocol: oci }\n"
	// A control on a separate database proves the file does reconcile in the
	// default mode.
	if names := startServe(t, testsupport.DatabaseURL(t), desired, withMode(serveBoth)).repoNames(); len(names) != 1 {
		t.Fatalf("control: repositories = %v, want the declared one", names)
	}

	worker := startServe(t, url, desired, withMode(serveWorker))
	var before string
	eventually(t, "the worker's instance row", func() bool {
		rows := instances(t, url)
		if len(rows) == 1 && rows[0].Mode == "worker" {
			before = rows[0].ConfigHash
			return true
		}
		return false
	})

	// A reloadable setting changes, and the new repository is declared. Once
	// the hash moves the reload was handled, so the missing repositories are
	// not a missed signal.
	worker.edit("\n# --- desired\n", "\ncredentials:\n  extra: { token: t1 }\n# --- desired\n")
	worker.rewrite("repos:\n  docker: { protocol: oci }\n  other: { protocol: pypi }\n")
	eventually(t, "the worker to apply the reloadable setting", func() bool {
		rows := instances(t, url)
		return len(rows) == 1 && rows[0].ConfigHash != before
	})

	database, err := db.Open(t.Context(), testsupport.DBOptions(url))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	var n int
	if err := database.Pool().QueryRow(t.Context(), `SELECT count(*) FROM repositories`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("worker-only created %d repositories; it must not reconcile", n)
	}
}

func TestServe_ReloadHashReportsOnlyWhatIsApplied(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	s := startServe(t, url, "", withMode(serveAPI))
	var before string
	eventually(t, "the instance row", func() bool {
		rows := instances(t, url)
		if len(rows) == 1 {
			before = rows[0].ConfigHash
			return true
		}
		return false
	})

	// log.level takes effect only on restart; credentials reload. The file
	// changes both, and the hash must move for the credentials alone.
	s.edit("log: warn", "log: error\ncredentials:\n  extra: { token: t1 }")
	var after string
	eventually(t, "the reloadable change to reach the hash", func() bool {
		rows := instances(t, url)
		if len(rows) == 1 && rows[0].ConfigHash != before {
			after = rows[0].ConfigHash
			return true
		}
		return false
	})

	key := fingerprintKey(t, url)
	next, _, err := loadServeConfig(s.path)
	if err != nil {
		t.Fatal(err)
	}
	// The booted configuration is the file without the credentials, so the
	// applied one is that with the credentials and the boot's log section.
	booted := *next
	booted.Credentials = nil
	booted.Log = config.Log{Level: "warn", Format: next.Log.Format}
	applied, err := config.Fingerprint(appliedConfig(&booted, next), key)
	if err != nil {
		t.Fatal(err)
	}
	asWritten, err := config.Fingerprint(next, key)
	if err != nil {
		t.Fatal(err)
	}
	if after != applied {
		t.Fatalf("reported hash %s is not the applied configuration's %s", after, applied)
	}
	if after == asWritten {
		t.Fatal("the hash covers log.level, which only a restart applies")
	}
}

func TestServe_HeartbeatRecordsModeVersionAndConfigHash(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	s := startServe(t, url, "", withMode(serveAPI))
	cfg, _, err := loadServeConfig(s.path)
	if err != nil {
		t.Fatal(err)
	}
	var got []instanceRow
	eventually(t, "the instance row", func() bool { got = instances(t, url); return len(got) == 1 })
	want, err := config.Fingerprint(cfg, fingerprintKey(t, url))
	if err != nil {
		t.Fatal(err)
	}
	r := got[0]
	if r.Mode != "api" || r.Version != version.Version || r.ConfigHash != want || r.Stopped {
		t.Fatalf("row = %+v, want mode api, version %q, config hash %s, not stopped", r, version.Version, want)
	}
	if !strings.Contains(r.ID, "/") {
		t.Errorf("id %q does not look like host/pid/suffix", r.ID)
	}

	// A reload that changes the configuration changes the reported hash.
	s.rewrite("\nlifecycle:\n  stages: [dev]\n")
	eventually(t, "the new config hash", func() bool {
		rows := instances(t, url)
		return len(rows) == 1 && rows[0].ConfigHash != want
	})
}

func TestServe_CleanStopMarksTheInstanceStopped(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	s := startServe(t, url, "", withMode(serveBoth))
	eventually(t, "the instance row", func() bool { return len(instances(t, url)) == 1 })
	if rows := instances(t, url); rows[0].Stopped {
		t.Fatalf("row = %+v, running instance is marked stopped", rows[0])
	}
	s.stop()
	if rows := instances(t, url); len(rows) != 1 || !rows[0].Stopped {
		t.Fatalf("rows after a clean stop = %+v, want one marked stopped", rows)
	}
}

func TestServe_HeartbeatRecordsWorkerMode(t *testing.T) {
	url := testsupport.DatabaseURL(t)
	startServe(t, url, "", withMode(serveWorker))
	eventually(t, "a row with mode worker", func() bool {
		rows := instances(t, url)
		return len(rows) == 1 && rows[0].Mode == "worker"
	})
}
