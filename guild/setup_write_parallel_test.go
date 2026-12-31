package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSetupWriteParallel pins #531's write half: --parallel lands
// on the config, a run stating a different number notes the
// change, and an absent flag keeps the standing value.
func TestSetupWriteParallel(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")

	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.parallel = 4
	}))
	var set bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "parallel set: 4") {
			set = true
		}
	}
	if !set {
		t.Fatalf("a fresh parallel did not note: %+v", res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.Parallel != 4 {
		t.Fatalf("parallel = %d, want 4", cfg.Parallel)
	}

	res = mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.parallel = 2
	}))
	var changed, restarts bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "parallel changed: 4 -> 2") {
			changed = true
		}
		if strings.Contains(w, "restart") {
			restarts = true
		}
	}
	if !changed {
		t.Fatalf("a changed parallel did not note: %+v", res.Warnings)
	}
	// The restart note rides the write path too — whichever verb
	// wrote the number, the gate follows at the next boot.
	if !restarts {
		t.Fatalf("a replaced parallel did not name the restart: %+v",
			res.Warnings)
	}

	// A re-run stating the standing number notes nothing.
	res = mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.parallel = 2
	}))
	for _, w := range res.Warnings {
		if strings.Contains(w, "parallel") {
			t.Fatalf("a no-op re-run noted %q", w)
		}
	}

	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir // parallel zero: the standing value stays
	}))
	cfg = bootCheck(t, cfgPath)
	if cfg.Parallel != 2 {
		t.Fatalf("parallel = %d, want the standing 2 kept", cfg.Parallel)
	}

	// The run's own typo refuses at intake, where the flag is
	// named — not at the boot path, where it would read as a
	// hand-edited file.
	_, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.parallel = -1
	}))
	if err == nil || !strings.Contains(err.Error(), "--parallel -1") ||
		strings.Contains(err.Error(), "engine config") {
		t.Fatalf("err = %v, want the intake refusal naming the flag's value", err)
	}
}

// TestRepointParallel pins the re-point half of #531: a no-model
// attach run that states --parallel replaces the recorded value,
// notes the change, and names the restart that applies it — the
// daemon reads engine.json at boot. An absent flag keeps the
// standing value, and a run that states no URL moves nothing else:
// the models and the shared URL keep their lanes.
func TestRepointParallel(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.parallel = 2
	}))

	note, err := repointEngineURL(cfgPath, "", "", "", 4)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if !strings.Contains(note, "parallel changed: 2 -> 4") {
		t.Fatalf("repoint note = %q, want the change note", note)
	}
	if !strings.Contains(note, "restart") {
		t.Fatalf("repoint note = %q, want the restart named", note)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.Parallel != 4 {
		t.Fatalf("parallel = %d, want 4", cfg.Parallel)
	}
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Fatalf("url = %q, want the standing one kept", cfg.URL)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("the parallel-only run moved the models: %+v", cfg.Models)
	}

	// An empty parallel states nothing and notes nothing.
	note, err = repointEngineURL(cfgPath, "", "", "", 0)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if strings.Contains(note, "parallel") {
		t.Fatalf("a no-op re-point noted %q", note)
	}
	cfg = bootCheck(t, cfgPath)
	if cfg.Parallel != 4 {
		t.Fatalf("parallel = %d, want the standing 4 kept", cfg.Parallel)
	}

	// A re-point stating a negative refuses the same way the
	// write does, at intake.
	if _, err := repointEngineURL(cfgPath, "", "", "", -1); err == nil ||
		!strings.Contains(err.Error(), "--parallel -1") {
		t.Fatalf("err = %v, want the negative refused at intake", err)
	}
}

// TestSetupWriteParallelCLI pins the CLI half of #531: --parallel
// rides a model write through `setup write`, and --parallel 0
// refuses at intake — a stated nothing is the member's typo, not
// an absent flag.
func TestSetupWriteParallelCLI(t *testing.T) {
	dir, _ := ggufDir(t, "mock-8b-q4")
	state := t.TempDir()
	code, _, errOut := execGuild(t, "setup", "write",
		"--id", "mock-8b-q4", "--container", "gguf",
		"--path", dir, "--quant", "q4_k_m", "--context", "32768",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "llama.cpp b6322",
		"--parallel", "4",
		"--state", state)
	if code != 0 {
		t.Fatalf("write: exit %d, stderr %s", code, errOut)
	}
	cfg, err := loadEngineConfig(filepath.Join(state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Parallel != 4 {
		t.Fatalf("parallel = %d, want 4", cfg.Parallel)
	}

	code, _, errOut = execGuild(t, "setup", "write",
		"--id", "mock-8b-q4", "--container", "gguf",
		"--path", dir, "--quant", "q4_k_m", "--context", "32768",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "llama.cpp b6322",
		"--parallel", "0",
		"--state", state)
	if code != 2 {
		t.Fatalf("write --parallel 0: exit %d, want 2, stderr %s",
			code, errOut)
	}
	if !strings.Contains(errOut, "less than one") {
		t.Fatalf("stderr = %q, want the less-than-one refusal", errOut)
	}
	// The refused run left the standing config alone.
	cfg, err = loadEngineConfig(filepath.Join(state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Parallel != 4 {
		t.Fatalf("parallel = %d, want the standing 4 kept", cfg.Parallel)
	}
}
