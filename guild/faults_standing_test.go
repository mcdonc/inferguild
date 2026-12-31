package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// standingNodeID's two refusals: a creds file that exists but does
// not parse, and a path that never held an identity.
func TestStandingNodeIDFaults(t *testing.T) {
	dir := t.TempDir()

	bad := filepath.Join(dir, "creds.json")
	if err := os.WriteFile(bad, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := standingNodeID(bad); got != "" {
		t.Errorf("corrupt creds: %q", got)
	}

	// An absent path opens empty, and Current finds no identity.
	if got := standingNodeID(filepath.Join(dir, "absent.json")); got != "" {
		t.Errorf("absent creds: %q", got)
	}
}

// A root that cannot be walked: WalkDir answers the error and the
// walk stops with what it had.
func TestWalkDirsUnwalkableRoot(t *testing.T) {
	dirs, truncated := walkDirs("/nonexistent-walk-root", 2, 10)
	if len(dirs) != 0 || truncated {
		t.Errorf("dirs = %v, truncated = %v", dirs, truncated)
	}
}

// A config whose pause drain is negative: the boot path's own
// validation refuses it before the write.
func TestRepointEngineURLRefusesBadDrain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "engine.json")
	cfg := `{"identity":"llama","url":"http://127.0.0.1:9099",` +
		`"models":[{"id":"m","container":"gguf","path":"/models",` +
		`"url":"http://127.0.0.1:9099"}],"pause_drain_s":-1}`
	if err := os.WriteFile(path, []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := repointEngineURL(path, "http://127.0.0.1:9099", "", "", 0)
	if err == nil || !strings.Contains(err.Error(), "pause_drain_s") {
		t.Errorf("bad drain: %v", err)
	}
}
