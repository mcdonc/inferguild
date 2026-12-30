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
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
)

func TestInterpolateAPIKey(t *testing.T) {
	t.Setenv("GUILD_TEST_KEY_SET", "sk-real")
	t.Setenv("GUILD_TEST_KEY_EMPTY", "")
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
		errHas  string
	}{
		{"empty is no credential", "", "", false, ""},
		{"literal key passes through", "sk-literal", "sk-literal", false, ""},
		{"variable is interpolated", "$GUILD_TEST_KEY_SET", "sk-real", false, ""},
		{"unset variable refuses", "$GUILD_TEST_KEY_UNSET", "", true,
			"which is unset"},
		{"empty variable refuses", "$GUILD_TEST_KEY_EMPTY", "", true,
			"which is set but empty"},
		{"bare dollar refuses", "$", "", true, "names no variable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := interpolateAPIKey(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("interpolateAPIKey(%q) = %q, want a refusal",
						tc.raw, got)
				}
				if tc.errHas != "" &&
					!strings.Contains(err.Error(), tc.errHas) {
					t.Errorf("interpolateAPIKey(%q) err = %q, want it to "+
						"contain %q", tc.raw, err, tc.errHas)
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
			// Distinct urls: auth is a property of the engine
			// process, and one url carries one key.
			{ID: "inherits-top", URL: "http://a:8000"},
			{ID: "own-literal", APIKey: "sk-own",
				URL: "http://b:8000"}, // own literal
			{ID: "own-variable", APIKey: "$GUILD_TEST_OWN",
				URL: "http://c:8000"},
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
			{ID: "inherits-top-file", URL: "http://a:8000"},
			{ID: "own-file", APIKeyFile: own, URL: "http://b:8000"},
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
			{ID: "own-key-wins", APIKey: "sk-own-lit",
				APIKeyFile: ownFile, URL: "http://a:8000"},
			{ID: "own-file-wins", APIKeyFile: ownFile,
				URL: "http://b:8000"},
			{ID: "inherits-top", URL: "http://c:8000"},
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

// TestResolveAPIKeysEmptyFileDoesNotFallThrough pins the explicit-source
// rule: a set api_key_file is a choice of source, so an empty (or
// blank) file yields an empty key even when a top-level key stands.
// Falling through would send the wrong credential, and the wrong
// credential is a confusing 401, not an honest empty.
func TestResolveAPIKeysEmptyFileDoesNotFallThrough(t *testing.T) {
	t.Setenv("GUILD_TEST_TOP_FALL", "sk-top")
	dir := t.TempDir()
	empty := writeKeyFile(t, dir, "empty.key", "")
	blank := writeKeyFile(t, dir, "blank.key", "  \n")
	f := engineFile{
		APIKey: "$GUILD_TEST_TOP_FALL",
		Models: []engine.ModelSpec{
			{ID: "empty-file", APIKeyFile: empty, URL: "http://a:8000"},
			{ID: "blank-file", APIKeyFile: blank, URL: "http://b:8000"},
		},
	}
	got, err := f.resolveAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.APIKey != "" {
			t.Errorf("model %q APIKey = %q, want empty: a set "+
				"api_key_file is an explicit source, it does not "+
				"fall through to the top-level key",
				m.ID, m.APIKey)
		}
	}
}

// TestResolveAPIKeysConflictingKeysOnOneURLRefuse: auth is a property
// of the engine process — one url, one key. Two models on one url with
// different keys contradict that, and the endpoint probe sends one
// credential per url, so the config refuses at load instead of the
// probe silently picking whichever model the config lists first.
func TestResolveAPIKeysConflictingKeysOnOneURLRefuse(t *testing.T) {
	t.Setenv("GUILD_TEST_A", "sk-a")
	t.Setenv("GUILD_TEST_B", "sk-b")
	f := engineFile{
		URL: "http://shared:8000",
		Models: []engine.ModelSpec{
			{ID: "first", APIKey: "$GUILD_TEST_A"},
			{ID: "second", APIKey: "$GUILD_TEST_B"},
		},
	}
	_, err := f.resolveAPIKeys()
	if err == nil {
		t.Fatal("conflicting keys on one url were not refused")
	}
	if !strings.Contains(err.Error(), "one url, one key") {
		t.Errorf("error = %q, want it to name the one-url-one-key rule",
			err)
	}
}

// TestResolveAPIKeysSharedKeyOnOneURL: the same key on two models of
// one engine is coherent — one process, one credential — and resolves.
func TestResolveAPIKeysSharedKeyOnOneURL(t *testing.T) {
	t.Setenv("GUILD_TEST_SHARED", "sk-shared")
	f := engineFile{
		APIKey: "$GUILD_TEST_SHARED",
		Models: []engine.ModelSpec{
			{ID: "first", URL: "http://a:8000"},
			{ID: "second", URL: "http://b:8000"},
			{ID: "third", APIKey: "$GUILD_TEST_SHARED",
				URL: "http://a:8000"}, // same engine as first
		},
	}
	got, err := f.resolveAPIKeys()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.APIKey != "sk-shared" {
			t.Errorf("model %q APIKey = %q, want %q",
				m.ID, m.APIKey, "sk-shared")
		}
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
