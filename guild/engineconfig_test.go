package main

import (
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
	dropped, reason, err := removeModelFromEngineConfig(cfgPath, "m1")
	if err == nil {
		t.Fatal("a corrupt config was not refused")
	}
	if dropped || reason != "" {
		t.Fatalf("drop = (%v, %q), want (false, \"\")", dropped, reason)
	}
}

// TestHealthPathLoadAndRefusals pins #505's file layer: a valid
// health_path loads and reaches the config, and the two shapes the
// probe cannot send — no leading slash, whitespace or a query —
// refuse at load. An absent health_path is the default and always
// loads (every other config test in the tree proves that half).
func TestHealthPathLoadAndRefusals(t *testing.T) {
	dir := t.TempDir()
	model := `"models":[{"id":"m","container":"gguf",` +
		`"path":"/srv/models/m","quant":"q4_0","context":8192}]`
	write := func(name, healthPath string) string {
		body := `{"identity":"mock-engine b0","url":"http://127.0.0.1:8081",` +
			`"health_path":` + healthPath + `,` + model + `}`
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cfg, err := loadEngineConfig(write("ok.json", `"/healthz"`))
	if err != nil {
		t.Fatalf("valid health_path: %v", err)
	}
	if cfg.HealthPath != "/healthz" {
		t.Errorf("health_path = %q, want /healthz", cfg.HealthPath)
	}

	if _, err := loadEngineConfig(
		write("no-slash.json", `"healthz"`),
	); err == nil ||
		!strings.Contains(err.Error(), "no leading slash") {
		t.Fatalf("err = %v, want the no-leading-slash refusal", err)
	}
	if _, err := loadEngineConfig(
		write("spaced.json", `"/health z"`),
	); err == nil ||
		!strings.Contains(err.Error(), "bare path") {
		t.Fatalf("err = %v, want the bare-path refusal", err)
	}
	if _, err := loadEngineConfig(
		write("query.json", `"/health?x=1"`),
	); err == nil ||
		!strings.Contains(err.Error(), "bare path") {
		t.Fatalf("err = %v, want the bare-path refusal", err)
	}
	if _, err := loadEngineConfig(
		write("control.json", `"/health\u0001"`),
	); err == nil ||
		!strings.Contains(err.Error(), "bare path") {
		t.Fatalf("err = %v, want the bare-path refusal", err)
	}
}
