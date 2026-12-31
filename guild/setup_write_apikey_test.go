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

	// The variable set but empty: the warning says which.
	t.Setenv("GUILD_TEST_KEY_EMPTY", "")
	res = mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.apiKeyEnv = "GUILD_TEST_KEY_EMPTY"
	}))
	var warnedEmpty bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "set but empty") {
			warnedEmpty = true
		}
	}
	if !warnedEmpty {
		t.Fatalf("an empty key variable drew no warning: %v",
			res.Warnings)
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
		cfgPath, "http://new:9000", "GUILD_TEST_REPOINT_KEY", "", 0,
	); err != nil {
		t.Fatalf("repoint: %v", err)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.APIKey != "$GUILD_TEST_REPOINT_KEY" {
		t.Fatalf("api_key after re-point = %q, want the $-form",
			cfg.APIKey)
	}
}

// TestSetupWriteRefusesKeyConflictOnOneURL: the one-url-one-key rule
// holds at write, not only at boot. A standing config whose model
// carries its own key, then a write that names a different top-level
// key, puts two models on one url with two keys — the shape the daemon
// refuses at boot. write refuses it at intake, with the same reason.
func TestSetupWriteRefusesKeyConflictOnOneURL(t *testing.T) {
	t.Setenv("GUILD_TEST_NEWKEY", "sk-new")
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "old-model", "api_key": "sk-old",
     "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.id = "new-model"
		in.path = dir
		in.apiKeyEnv = "GUILD_TEST_NEWKEY"
	}))
	if err == nil || !strings.Contains(err.Error(), "one url, one key") {
		t.Fatalf("err = %v, want the one-url-one-key refusal", err)
	}
}

// TestSetupWriteKeyConflictNotMaskedByUnresolvableKey: the conflict
// check runs over the keys that resolve in this shell and is not
// skipped wholesale by an unrelated key that does not. Two
// resolvable conflicting keys on one url refuse the write even when
// a third model's key names an unset variable. This is the masking
// case the delta review caught: when the skip was all-or-nothing,
// the unresolvable third key skipped the whole check, the write
// exited 0 with no signal, and boot refused the identical config.
func TestSetupWriteKeyConflictNotMaskedByUnresolvableKey(t *testing.T) {
	t.Setenv("GUILD_TEST_NEWKEY", "sk-new")
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "old-model", "api_key": "sk-old",
     "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8},
    {"id": "mask-model", "api_key": "$GUILD_TEST_MASK_NEVER_SET",
     "container": "gguf", "path": "/w2",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.id = "new-model"
		in.path = dir
		in.apiKeyEnv = "GUILD_TEST_NEWKEY"
	}))
	if err == nil ||
		!strings.Contains(err.Error(), "one url, one key") {
		t.Fatalf("err = %v, want the one-url-one-key refusal, "+
			"not a silent skip", err)
	}
}

// TestSetupWriteKeyConflictSkippedWhenVarUnset: the conflict check
// compares only the keys that resolve in this shell. A new top-level
// key naming an unset variable cannot be compared against the
// standing key, so write does not refuse — it warns about the variable
// and leaves the conflict for boot, whose service environment may
// resolve it. This is the documented exception, pinned.
func TestSetupWriteKeyConflictSkippedWhenVarUnset(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "old-model", "api_key": "sk-old",
     "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.id = "new-model"
		in.path = dir
		in.apiKeyEnv = "GUILD_TEST_WRITE_NEVER_SET"
	}))
	if err != nil {
		t.Fatalf("writeConfig: %v", err)
	}
	var warned bool
	for _, w := range res.Warnings {
		if strings.Contains(w, "GUILD_TEST_WRITE_NEVER_SET") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("an unset key variable drew no warning: %v",
			res.Warnings)
	}
}

// TestSetupWriteRefusesHostlessURL: write runs the same boot-path
// checks the daemon runs, host check included. A model url that
// names no host is refused at intake, with boot's own reason, rather
// than written and only refused when the service restarts. The check
// is shared with loadEngineConfig, so the intake and boot refusals
// cannot drift apart.
func TestSetupWriteRefusesHostlessURL(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "llama.cpp b6322",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "hostless-model", "url": "/",
     "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := writeConfig(writeInputFor(state, cfgPath, func(in *writeInput) {
		in.id = "new-model"
		in.path = dir
	}))
	if err == nil || !strings.Contains(err.Error(), "names no host") {
		t.Fatalf("err = %v, want the no-host refusal", err)
	}
}
