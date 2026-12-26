package creds_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/creds"
)

func TestFileLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")

	f, err := creds.Open(path)
	if err != nil {
		t.Fatalf("Open (missing): %v", err)
	}
	if _, _, ok := f.Current(); ok {
		t.Fatal("a missing file yields an identity")
	}

	if err := f.Save("n_9f2c", "ntok_secret"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	nodeID, token, ok := f.Current()
	if !ok || nodeID != "n_9f2c" || token != "ntok_secret" {
		t.Fatalf(
			"Current = %q, %q, %v; want n_9f2c, ntok_secret, true",
			nodeID,
			token,
			ok,
		)
	}

	if err := f.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, _, ok := f.Current(); ok {
		t.Fatal("a cleared file yields an identity")
	}
	// Clear is idempotent — the goal is "no identity".
	if err := f.Clear(); err != nil {
		t.Fatalf("Clear (again): %v", err)
	}
}

func TestFileSavePerms(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "node.json")
	f, err := creds.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := f.Save("n_1", "ntok_a"); err != nil {
			t.Fatalf("Save %d: %v", i, err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("node.json permissions = %v; want 0600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "node.json" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("directory after saves = %v; want [node.json]", names)
	}
}

func TestOpenRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"malformed":     "{",
		"empty fields":  `{"node_id": "", "token": ""}`,
		"tokenless":     `{"node_id": "n_1"}`,
		"wrong shape":   `["n_1", "ntok_a"]`,
		"flat map":      `{"n_1": "ntok_a"}`,
		"empty token":   `{"node_id": "n_1", "token": ""}`,
		"empty node id": `{"node_id": "", "token": "ntok_a"}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := creds.Open(path); err == nil {
				t.Fatalf("Open accepted %s: %s", name, body)
			}
		})
	}
}

func TestSaveRejectsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	f, err := creds.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Save("n_1", "ntok_a"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := f.Save("n_1", ""); err == nil {
		t.Fatal("Save with an empty token succeeded")
	}
	if err := f.Save("", "ntok_b"); err == nil {
		t.Fatal("Save with an empty node id succeeded")
	}
	if nodeID, _, ok := f.Current(); !ok || nodeID != "n_1" {
		t.Fatalf(
			"Current after rejected saves = %q, %v; want n_1, true",
			nodeID,
			ok,
		)
	}
}
