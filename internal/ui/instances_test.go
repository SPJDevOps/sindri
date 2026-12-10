package ui

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
)

var instancesAt = time.Date(2020, 3, 14, 15, 9, 26, 0, time.UTC)

func TestSystem_WarnsOnMixedVersions(t *testing.T) {
	cases := map[string]struct {
		mixed       bool
		wantVersion bool
		wantConfig  bool
	}{
		"the same version and configuration is quiet":    {mixed: false},
		"live replicas on two versions and configs warn": {mixed: true, wantVersion: true, wantConfig: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			v := buildInstances(goldenInstances(instancesAt, tc.mixed), nil)
			if v.VersionDrift != tc.wantVersion || v.ConfigDrift != tc.wantConfig {
				t.Errorf("drift = version %v config %v, want %v and %v", v.VersionDrift, v.ConfigDrift, tc.wantVersion, tc.wantConfig)
			}
			if tc.wantVersion && v.Versions != "1.12.0, 1.12.1" {
				t.Errorf("Versions = %q", v.Versions)
			}
		})
	}
}

func TestSystem_WarnsOnConfigDrift(t *testing.T) {
	rows := goldenInstances(instancesAt, false)
	rows[1].ConfigHash = "bbbbbbbbbbbb2222" // same version, other configuration
	v := buildInstances(rows, nil)
	if v.VersionDrift {
		t.Error("the same version everywhere is not version drift")
	}
	if !v.ConfigDrift {
		t.Error("two live configurations did not warn")
	}
}

// A replica that stopped or went quiet is not part of the drift: a rollout
// leaves old rows behind for a day.
func TestSystem_IgnoresStaleAndStoppedInstancesForDrift(t *testing.T) {
	v := buildInstances(goldenInstances(instancesAt, false), nil)
	states := map[string]string{}
	for _, r := range v.Rows {
		states[r.Host] = r.State
	}
	want := map[string]string{"node-a": "live", "node-b": "live", "node-c": "stale", "node-d": "stopped"}
	for host, st := range want {
		if states[host] != st {
			t.Errorf("%s is %q, want %q", host, states[host], st)
		}
	}
	if v.VersionDrift || v.ConfigDrift {
		t.Errorf("stale and stopped rows (other version and hash) caused drift: %+v", v)
	}
}

func TestSystem_ShowsWhichInstanceHoldsARunningJob(t *testing.T) {
	v := buildInstances(goldenInstances(instancesAt, false), goldenJobs(instancesAt))
	got := map[string][]int64{}
	for _, r := range v.Rows {
		for _, j := range r.Jobs {
			got[r.Host] = append(got[r.Host], j.ID)
		}
	}
	if len(got["node-a"]) != 1 || got["node-a"][0] != 41 || len(got["node-b"]) != 1 || got["node-b"][0] != 42 {
		t.Errorf("jobs by host = %v, want node-a:[41] node-b:[42]", got)
	}
}

func TestSystem_CountsRunningJobsHeldByAnUnknownOwner(t *testing.T) {
	jobs := append(goldenJobs(instancesAt), db.ListRunningJobOwnersRow{
		ID: 43, Kind: "gc", LeaseOwner: pgtype.Text{String: "old-host/worker", Valid: true}})
	if v := buildInstances(goldenInstances(instancesAt, false), jobs); v.Orphans != 1 {
		t.Errorf("Orphans = %d, want 1 (the two known owners are not counted)", v.Orphans)
	}
	if v := buildInstances(goldenInstances(instancesAt, false), goldenJobs(instancesAt)); v.Orphans != 0 {
		t.Errorf("Orphans = %d with every owner known", v.Orphans)
	}
}

func TestOwnerBelongsTo(t *testing.T) {
	cases := map[string]struct {
		owner, id string
		want      bool
	}{
		"the instance itself":         {"h/1/aa", "h/1/aa", true},
		"a scan lane":                 {"h/1/aa-scan", "h/1/aa", true},
		"a notify lane":               {"h/1/aa-notify", "h/1/aa", true},
		"another id sharing a prefix": {"h/1/aabb", "h/1/aa", false},
		"another process on the host": {"h/10/aa", "h/1/aa", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ownerBelongsTo(tc.owner, tc.id); got != tc.want {
				t.Errorf("ownerBelongsTo(%q, %q) = %v", tc.owner, tc.id, got)
			}
		})
	}
}
