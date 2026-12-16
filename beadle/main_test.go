package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadToken pins the beadle's tokens-file contract: the same
// JSON object the guildhall reads, from which this node picks its
// own entry. Missing nodes and empty secrets are rejected — a
// beadle that would auth-fail forever on a bad file should fail at
// startup instead.
func TestLoadToken(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(valid, []byte(`{"n_1": "ntok_a", "n_2": "ntok_b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadToken(valid, "n_2")
	if err != nil {
		t.Fatalf("valid file: %v", err)
	}
	if got != "ntok_b" {
		t.Errorf("got token %q, want ntok_b", got)
	}

	for name, tc := range map[string]struct {
		body   string
		nodeID string
	}{
		"no entry for this node": {`{"n_1": "ntok_a"}`, "n_other"},
		"empty token value":      {`{"n_1": ""}`, "n_1"},
		"empty node id":          {`{"n_1": "ntok_a"}`, ""},
		"not an object":          {`["n_1", "ntok_a"]`, "n_1"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "bad.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadToken(path, tc.nodeID); err == nil {
				t.Error("want error, got nil")
			}
		})
	}

	if _, err := loadToken(filepath.Join(dir, "missing.json"), "n_1"); err == nil {
		t.Error("missing file: want error, got nil")
	}
}
