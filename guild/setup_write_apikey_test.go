package main

import (
	"path/filepath"
	"testing"
)

// TestSetupWriteRecordsAPIKeyEnv pins #153's installer half: the
// --engine-api-key-env flag records the config's api_key as the
// variable's $-form, so the secret stays in the engine's launcher
// and never in the file. The daemon resolves it at boot.
func TestSetupWriteRecordsAPIKeyEnv(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.apiKeyEnv = "LLAMA_KEY"
	}))
	cfg := bootCheck(t, cfgPath)
	if cfg.APIKey != "$LLAMA_KEY" {
		t.Fatalf("api_key = %q, want %q", cfg.APIKey, "$LLAMA_KEY")
	}

	// A later write that names no key leaves the standing one in
	// place: the flag is an act of setting, not of clearing.
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
	}))
	cfg = bootCheck(t, cfgPath)
	if cfg.APIKey != "$LLAMA_KEY" {
		t.Fatalf("api_key after a keyless write = %q, want it kept", cfg.APIKey)
	}
}
