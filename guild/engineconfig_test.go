package main

import (
	"os"
	"path/filepath"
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
