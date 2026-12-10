package main

import (
	"io"
	"testing"

	"github.com/spj/sindri/internal/config"
)

func TestServe_FlagsAreMutuallyExclusive(t *testing.T) {
	cmd := newServeCmd()
	cmd.SetArgs([]string{"--api-only", "--worker-only"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err == nil {
		t.Fatal("--api-only with --worker-only was accepted")
	}
}

func TestEffectiveWorker_ModeAndConfigDecide(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		mode    serveMode
		want    bool
	}{
		{name: "BothWithWorkerEnabledRuns", enabled: true, mode: serveBoth, want: true},
		{name: "BothWithWorkerDisabledDoesNot", enabled: false, mode: serveBoth},
		{name: "APIOnlyOverridesWorkerEnabled", enabled: true, mode: serveAPI},
		{name: "WorkerOnlyRuns", enabled: true, mode: serveWorker, want: true},
		{name: "WorkerOnlyWithWorkerDisabledDoesNot", enabled: false, mode: serveWorker},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Worker: config.Worker{Enabled: tt.enabled}}
			if got := effectiveWorker(cfg, tt.mode); got != tt.want {
				t.Errorf("effectiveWorker = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckServeMode_WorkerOnlyNeedsTheWorker(t *testing.T) {
	disabled := &config.Config{}
	if err := checkServeMode(disabled, serveWorker); err == nil {
		t.Error("worker-only with worker.enabled false was accepted")
	}
	for _, m := range []serveMode{serveBoth, serveAPI} {
		if err := checkServeMode(disabled, m); err != nil {
			t.Errorf("mode %s with the worker disabled: %v", m, err)
		}
	}
}
