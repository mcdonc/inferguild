package main

// The tripwire's local-address rule (#123): an engine url whose
// host is not a local address refuses the config load, with the
// honest error. Loopback and LAN engines are untouched, and the
// founder's overlay excepts named remote hosts.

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

func TestEngineHostRefusal(t *testing.T) {
	dir := t.TempDir()

	// The member pasted a remote endpoint — a subscription, a
	// relay, any engine on someone else's machine: the load
	// refuses, and the words say why.
	for _, u := range []string{
		"https://api.openai.com/v1",
		"http://92.252.100.5:8000/v1",
		"http://gpu.friend.example/v1",
	} {
		path := writeHostConfig(t, dir, "remote.json", hostConfig(u))
		_, err := loadEngineConfig(path, "")
		if err == nil {
			t.Fatalf("a remote engine host loaded clean: %s", u)
		}
		if !strings.Contains(err.Error(), "not a local address") {
			t.Errorf("the refusal does not say local: %v", err)
		}
	}

	// The per-model url is checked beside the shared one.
	path := writeHostConfig(t, dir, "permodel.json",
		`{"identity":"mock-engine b0","url":"http://127.0.0.1:8098",`+
			`"models":[{"id":"m","container":"gguf","path":"/srv/m",`+
			`"quant":"q4_0","context":8192,`+
			`"url":"http://api.openai.com/openai/v1"}]}`)
	if _, err := loadEngineConfig(path, ""); err == nil {
		t.Fatal("a remote per-model host loaded clean")
	}

	// The member's own engine — loopback or LAN — is untouched.
	for _, u := range []string{
		"http://127.0.0.1:8098",
		"http://192.168.1.10:8000",
		"http://10.0.0.5:8000",
		"http://localhost:8080",
	} {
		path := writeHostConfig(t, dir, "own.json", hostConfig(u))
		if _, err := loadEngineConfig(path, ""); err != nil {
			t.Errorf("an honest engine url refused: %v", err)
		}
	}
}

func TestEngineHostOverlayExceptions(t *testing.T) {
	overlay := filepath.Join(t.TempDir(), "hosts.json")
	if err := os.WriteFile(overlay, []byte(
		`{"engine_host_exceptions": ["10.1.2.3"]}`,
	), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	// The excepted host loads.
	path := writeHostConfig(t, dir, "excepted.json",
		hostConfig("http://10.1.2.3:8000/v1"))
	if _, err := loadEngineConfig(path, overlay); err != nil {
		t.Fatalf("the founder's exception did not allow: %v", err)
	}

	// Every other remote host still refuses — an exception is one
	// host's word, not a pass for its neighbors.
	path = writeHostConfig(t, dir, "remote.json",
		hostConfig("http://92.252.100.5:8000/v1"))
	if _, err := loadEngineConfig(path, overlay); err == nil {
		t.Fatal("an unexcepted remote host loaded clean")
	}

	// A bad overlay fails the config load loudly, with the file's
	// own complaint.
	bad := writeHostConfig(t, dir, "bad.json",
		hostConfig("http://10.1.2.3:8000/v1"))
	overlay = filepath.Join(t.TempDir(), "broken.json")
	if err := os.WriteFile(overlay, []byte(`{"nope": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEngineConfig(bad, overlay); err == nil {
		t.Fatal("a broken overlay loaded clean")
	}
}
