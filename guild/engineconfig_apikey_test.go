package main

// The credential resolution (#153): api_key lives in the engine
// config with the URL, resolves per model (the model's own api_key,
// then its api_key_file, then the top-level pair), and $VAR names an
// environment variable so the secret stays in the engine's launcher.
// api_key_file reads the key from a file, trimmed of whitespace. These
// tests pin the resolution, the precedence, and the refusal: an unset
// variable or an unreadable file is a boot refusal, not a silent empty
// credential that would surface later as a confusing 401.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
)

func TestInterpolateAPIKey(t *testing.T) {
	t.Setenv("GUILD_TEST_KEY_SET", "sk-real")
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{"empty is no credential", "", "", false},
		{"literal key passes through", "sk-literal", "sk-literal", false},
		{"variable is interpolated", "$GUILD_TEST_KEY_SET", "sk-real", false},
		{"unset variable refuses", "$GUILD_TEST_KEY_UNSET", "", true},
		{"bare dollar refuses", "$", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := interpolateAPIKey(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("interpolateAPIKey(%q) = %q, want a refusal",
						tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("interpolateAPIKey(%q): unexpected err %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("interpolateAPIKey(%q) = %q, want %q",
					tc.raw, got, tc.want)
			}
		})
	}
}

func TestResolveAPIKeysPerModelThenTopLevel(t *testing.T) {
	t.Setenv("GUILD_TEST_TOP", "sk-top")
	t.Setenv("GUILD_TEST_OWN", "sk-own-var")
	f := engineFile{
		APIKey: "$GUILD_TEST_TOP",
		Models: []engine.ModelSpec{
			{ID: "inherits-top"},                  // no own key
			{ID: "own-literal", APIKey: "sk-own"}, // own literal
			{ID: "own-variable", APIKey: "$GUILD_TEST_OWN"},
		},
	}
	got, err := f.resolveAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"inherits-top": "sk-top",
		"own-literal":  "sk-own",
		"own-variable": "sk-own-var",
	}
	for _, m := range got {
		if m.APIKey != want[m.ID] {
			t.Errorf("model %q APIKey = %q, want %q",
				m.ID, m.APIKey, want[m.ID])
		}
	}
}

func TestResolveAPIKeysUnsetRefusesAtLoad(t *testing.T) {
	f := engineFile{
		APIKey: "$GUILD_TEST_NEVER_SET",
		Models: []engine.ModelSpec{{ID: "a"}},
	}
	if _, err := f.resolveAPIKeys(); err == nil {
		t.Fatal("an unset api_key variable was not refused at load")
	}
}

func TestResolveAPIKeysNoCredential(t *testing.T) {
	f := engineFile{
		Models: []engine.ModelSpec{{ID: "a"}, {ID: "b", APIKey: ""}},
	}
	got, err := f.resolveAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.APIKey != "" {
			t.Errorf("model %q APIKey = %q, want empty for an open engine",
				m.ID, m.APIKey)
		}
	}
}

func TestResolveAPIKeysFromFile(t *testing.T) {
	dir := t.TempDir()
	top := writeKeyFile(t, dir, "top.key", "sk-top-file\n")
	own := writeKeyFile(t, dir, "own.key", "sk-own-file")
	f := engineFile{
		APIKeyFile: top,
		Models: []engine.ModelSpec{
			{ID: "inherits-top-file"},
			{ID: "own-file", APIKeyFile: own},
		},
	}
	got, err := f.resolveAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"inherits-top-file": "sk-top-file",
		"own-file":          "sk-own-file",
	}
	for _, m := range got {
		if m.APIKey != want[m.ID] {
			t.Errorf("model %q APIKey = %q, want %q",
				m.ID, m.APIKey, want[m.ID])
		}
	}
}

func TestResolveAPIKeyPrecedence(t *testing.T) {
	dir := t.TempDir()
	topFile := writeKeyFile(t, dir, "top.key", "sk-top-file")
	ownFile := writeKeyFile(t, dir, "own.key", "sk-own-file")
	f := engineFile{
		APIKey:     "sk-top-literal",
		APIKeyFile: topFile,
		Models: []engine.ModelSpec{
			{ID: "own-key-wins", APIKey: "sk-own-lit", APIKeyFile: ownFile},
			{ID: "own-file-wins", APIKeyFile: ownFile},
			{ID: "inherits-top"},
		},
	}
	got, err := f.resolveAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"own-key-wins":  "sk-own-lit",
		"own-file-wins": "sk-own-file",
		"inherits-top":  "sk-top-literal",
	}
	for _, m := range got {
		if m.APIKey != want[m.ID] {
			t.Errorf("model %q APIKey = %q, want %q",
				m.ID, m.APIKey, want[m.ID])
		}
	}
}

func TestResolveAPIKeysUnreadableFileRefuses(t *testing.T) {
	f := engineFile{
		APIKeyFile: filepath.Join(t.TempDir(), "missing.key"),
		Models:     []engine.ModelSpec{{ID: "a"}},
	}
	if _, err := f.resolveAPIKeys(); err == nil {
		t.Fatal("an unreadable api_key_file was not refused at load")
	}
}

func TestReadAPIKeyFileTrims(t *testing.T) {
	path := writeKeyFile(t, t.TempDir(), "k.key", "  sk-trimmed  \n")
	got, err := readAPIKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != "sk-trimmed" {
		t.Fatalf("readAPIKeyFile = %q, want %q", got, "sk-trimmed")
	}
}

func writeKeyFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
