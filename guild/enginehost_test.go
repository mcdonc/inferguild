package main

// The engine url's host check (#458): the config load accepts any
// host, local or remote — the member points the daemon at an engine
// wherever it runs. The only refusal left is a url that names no
// host at all.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hostConfig(url string) string {
	return `{"identity":"mock-engine b0","url":"` + url + `",` +
		`"models":[{"id":"m","container":"gguf",` +
		`"path":"/srv/models/m","quant":"q4_0","context":8192}]}`
}

func writeHostConfig(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestEngineHostAnyHostAllowed(t *testing.T) {
	dir := t.TempDir()

	// Any member points at any engine: a public address, a
	// hostname, a scheme-less port, the local ones. The load takes
	// every one.
	for _, u := range []string{
		"https://api.example.com/v1",
		"http://92.252.100.5:8000/v1",
		"http://gpu.friend.example/v1",
		"127.0.0.1:8098",
		"http://127.0.0.1:8098",
	} {
		path := writeHostConfig(t, dir, "any.json", hostConfig(u))
		if _, err := loadEngineConfig(path); err != nil {
			t.Errorf("an honest engine url refused: %v", err)
		}
	}
}

func TestEngineHostNoHostRefusal(t *testing.T) {
	dir := t.TempDir()

	// A url that names no host refuses, with the honest error.
	path := writeHostConfig(t, dir, "nohost.json", hostConfig("http://"))
	if _, err := loadEngineConfig(path); err == nil ||
		!strings.Contains(err.Error(), "names no host") {
		t.Fatalf("a hostless url loaded clean: %v", err)
	}

	// A url the parser cannot read refuses the same way.
	path = writeHostConfig(t, dir, "broken.json", hostConfig("http://[::1"))
	if _, err := loadEngineConfig(path); err == nil ||
		!strings.Contains(err.Error(), "names no host") {
		t.Fatalf("a broken url loaded clean: %v", err)
	}

	// A per-model url that names no host refuses the same way.
	perModel := `{"identity":"mock-engine b0","url":"http://127.0.0.1:8098",` +
		`"models":[{"id":"m","container":"gguf","path":"/srv/m",` +
		`"quant":"q4_0","context":8192,"url":"http://"}]}`
	path = writeHostConfig(t, dir, "permodel.json", perModel)
	if _, err := loadEngineConfig(path); err == nil ||
		!strings.Contains(err.Error(), "names no host") {
		t.Fatalf("a hostless per-model url loaded clean: %v", err)
	}
}
