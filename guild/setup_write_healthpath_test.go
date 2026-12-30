package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSetupWriteHealthPath pins #505's write half: --health-path
// lands on the config, a run stating a different path warns about
// the change, and an empty flag keeps the standing value.
func TestSetupWriteHealthPath(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")

	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.healthPath = "/healthz"
	}))
	cfg := bootCheck(t, cfgPath)
	if cfg.HealthPath != "/healthz" {
		t.Fatalf("health_path = %q, want /healthz", cfg.HealthPath)
	}

	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.healthPath = "/health"
	}))
	var warned bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "health path changed: /healthz -> /health") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("a changed health path did not warn: %+v", res.Warnings)
	}

	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir // healthPath empty: the standing value stays
	}))
	cfg = bootCheck(t, cfgPath)
	if cfg.HealthPath != "/health" {
		t.Fatalf("health_path = %q, want the standing /health kept", cfg.HealthPath)
	}
}
