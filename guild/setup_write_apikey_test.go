package main

import (
	"os"
	"path/filepath"
	"strings"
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

// TestSetupWriteWarnsWhenKeyVarUnset: recording $VAR does not need
// the variable in this shell — the daemon reads it from the service's
// environment at boot, and that environment may differ. But silence
// would hide a variable the service lacks too, so write warns.
func TestSetupWriteWarnsWhenKeyVarUnset(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.apiKeyEnv = "GUILD_TEST_NEVER_SET"
	}))
	var warned bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "GUILD_TEST_NEVER_SET") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("an unset key variable drew no warning: %v",
			res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.APIKey != "$GUILD_TEST_NEVER_SET" {
		t.Fatalf("api_key = %q, want it recorded as the $-form", cfg.APIKey)
	}

	// The variable set in this shell: no warning.
	t.Setenv("GUILD_TEST_KEY_HERE", "sk-here")
	res = mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.apiKeyEnv = "GUILD_TEST_KEY_HERE"
	}))
	for _, w := range res.Warnings {
		if strings.Contains(w, "GUILD_TEST_KEY_HERE") {
			t.Fatalf("a set key variable drew a warning: %q", w)
		}
	}
}

// TestRepointRecordsAPIKeyEnv: attach's no-model run carries
// --engine-api-key-env through the re-point. The flag is an act of
// setting, on the re-point path as on the write path — the re-point
// used to drop it silently.
func TestRepointRecordsAPIKeyEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://old:8000",
  "models": [
    {"id": "m1", "url": "http://own:8500",
     "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := repointEngineURL(
		cfgPath, "http://new:9000", "GUILD_TEST_REPOINT_KEY",
	); err != nil {
		t.Fatalf("repoint: %v", err)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.APIKey != "$GUILD_TEST_REPOINT_KEY" {
		t.Fatalf("api_key after re-point = %q, want the $-form",
			cfg.APIKey)
	}
}
