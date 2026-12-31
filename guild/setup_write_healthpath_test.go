package main

import (
	"os"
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

	// The run's own typo refuses at intake, where the flag is
	// named — not at the boot path, where it would read as a
	// hand-edited file.
	_, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.healthPath = "healthz"
	}))
	if err == nil || !strings.Contains(err.Error(), "no leading slash") ||
		strings.Contains(err.Error(), "engine config") {
		t.Fatalf("err = %v, want the intake refusal naming the flag's value", err)
	}
}

// TestSetupWriteRefusesBadStandingHealthPath pins the boot path's
// half of #505's validation: a hand-edited config whose standing
// health_path the probe cannot send refuses any write, the way
// every other boot-path refusal does at intake.
func TestSetupWriteRefusesBadStandingHealthPath(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "health_path": "healthz",
  "models": [
    {"id": "old-model", "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.id = "new-model"
		in.path = dir
	}))
	if err == nil || !strings.Contains(err.Error(), "no leading slash") {
		t.Fatalf("err = %v, want the no-leading-slash refusal", err)
	}
}

// TestRepointHealthPath pins the re-point half of #505: a no-model
// attach run that states --health-path replaces the recorded value
// the way --engine-api-key-env does, and a changed value notes the
// change. An empty flag states nothing and keeps the standing value.
func TestRepointHealthPath(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.healthPath = "/healthz"
	}))

	note, err := repointEngineURL(
		cfgPath, "http://127.0.0.1:8000", "", "/health", 0,
	)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if !strings.Contains(note, "health path changed: /healthz -> /health") {
		t.Fatalf("repoint note = %q, want the change note", note)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.HealthPath != "/health" {
		t.Fatalf("health_path = %q, want /health", cfg.HealthPath)
	}

	note, err = repointEngineURL(cfgPath, "http://127.0.0.1:8000", "", "", 0)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if strings.Contains(note, "health path") {
		t.Fatalf("a no-op re-point noted %q", note)
	}
	cfg = bootCheck(t, cfgPath)
	if cfg.HealthPath != "/health" {
		t.Fatalf("health_path = %q, want the standing /health kept", cfg.HealthPath)
	}

	// A re-point stating a bad path refuses the same way the
	// write does, at intake.
	if _, err := repointEngineURL(
		cfgPath, "http://127.0.0.1:8000", "", "healthz", 0,
	); err == nil || !strings.Contains(err.Error(), "no leading slash") {
		t.Fatalf("err = %v, want the no-leading-slash refusal", err)
	}
}
