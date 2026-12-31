package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRemoveModelCorruptConfig: a config the file cannot parse is
// refused — the drop never guesses at a corrupt file, and the file
// is left as it was.
func TestRemoveModelCorruptConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	dropped, reason, err := removeModelFromEngineConfig(cfgPath, "m1", nil)
	if err == nil {
		t.Fatal("a corrupt config was not refused")
	}
	if dropped || reason != "" {
		t.Fatalf("drop = (%v, %q), want (false, \"\")", dropped, reason)
	}
}

// TestRemoveModelHealsLegacyConfig pins the delist write's migration
// (#566, the daemon twin of #563/#564's hall delist): a legacy config
// whose surviving model carries a retired lane field still delists —
// the drop strips the field, and the file it writes carries the
// stripped shape. Without this the hub's delist directive fails on a
// dead field, and the model re-proposes on the next restart.
func TestRemoveModelHealsLegacyConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	legacy := `{"identity":"eng","url":"http://127.0.0.1:8000","models":[` +
		`{"id":"m1","quant":"q4","context":8},` +
		`{"id":"m2","quant":"q4","context":8,"container":"rad","path":"/w"}` +
		`]}`
	if err := os.WriteFile(cfgPath, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	dropped, reason, err := removeModelFromEngineConfig(cfgPath, "m1", nil)
	if err != nil || !dropped {
		t.Fatalf("drop = (%v, %q, %v), want (true, \"\", nil)",
			dropped, reason, err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("rad")) ||
		bytes.Contains(raw, []byte("/w")) {
		t.Fatalf("the retired field survived the delist:\n%s", raw)
	}
	cfg, err := loadEngineConfig(cfgPath, nil)
	if err != nil {
		t.Fatalf("the healed config does not load: %v", err)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].ID != "m2" {
		t.Fatalf("healed = %+v, want one model m2", cfg.Models)
	}
	if cfg.Models[0].Container != "" || cfg.Models[0].Path != "" {
		t.Fatalf("the survivor kept its retired field: %+v", cfg.Models[0])
	}
}

// TestHealthPathLoadAndRefusals pins #505's file layer: a valid
// health_path loads and reaches the config, and the two shapes the
// probe cannot send — no leading slash, whitespace or a query —
// refuse at load. An absent health_path is the default and always
// loads (every other config test in the tree proves that half).
func TestHealthPathLoadAndRefusals(t *testing.T) {
	dir := t.TempDir()
	model := `"models":[{"id":"m","quant":"q4_0","context":8192}]`
	write := func(name, healthPath string) string {
		body := `{"identity":"mock-engine b0","url":"http://127.0.0.1:8081",` +
			`"health_path":` + healthPath + `,` + model + `}`
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cfg, err := loadEngineConfig(write("ok.json", `"/healthz"`), nil)
	if err != nil {
		t.Fatalf("valid health_path: %v", err)
	}
	if cfg.HealthPath != "/healthz" {
		t.Errorf("health_path = %q, want /healthz", cfg.HealthPath)
	}

	if _, err := loadEngineConfig(
		write("no-slash.json", `"healthz"`), nil,
	); err == nil ||
		!strings.Contains(err.Error(), "no leading slash") {
		t.Fatalf("err = %v, want the no-leading-slash refusal", err)
	}
	if _, err := loadEngineConfig(
		write("spaced.json", `"/health z"`), nil,
	); err == nil ||
		!strings.Contains(err.Error(), "bare path") {
		t.Fatalf("err = %v, want the bare-path refusal", err)
	}
	if _, err := loadEngineConfig(
		write("query.json", `"/health?x=1"`), nil,
	); err == nil ||
		!strings.Contains(err.Error(), "bare path") {
		t.Fatalf("err = %v, want the bare-path refusal", err)
	}
	if _, err := loadEngineConfig(
		write("control.json", `"/health\u0001"`), nil,
	); err == nil ||
		!strings.Contains(err.Error(), "bare path") {
		t.Fatalf("err = %v, want the bare-path refusal", err)
	}
}
