package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestLoadTokens pins the tokens-file contract: valid JSON parses,
// and an empty node id or token value is rejected — an empty secret
// would authenticate a node that sends nothing.
func TestLoadTokens(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(valid, []byte(`{"n_1": "ntok_a", "n_2": "ntok_b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadTokens(valid)
	if err != nil {
		t.Fatalf("valid file: %v", err)
	}
	want := map[string]string{"n_1": "ntok_a", "n_2": "ntok_b"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	for name, body := range map[string]string{
		"empty token value": `{"n_1": ""}`,
		"empty node id":     `{"": "ntok_a"}`,
		"not an object":     `["n_1", "ntok_a"]`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "bad.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadTokens(path); err == nil {
				t.Error("want error, got nil")
			}
		})
	}
}
