package creds_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/creds"
)

func TestCredsFaults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads through 0000 modes")
	}
	// The identity file cannot even be stat'ed: a locked parent.
	parent := t.TempDir()
	path := filepath.Join(parent, "node.json")
	if err := os.WriteFile(path, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	if _, err := creds.Open(path); err == nil ||
		!strings.Contains(err.Error(), "creds") {
		t.Fatalf("locked parent: %v", err)
	}

	// Save cannot write: the file sits in a locked directory.
	dir := t.TempDir()
	f, err := creds.Open(filepath.Join(dir, "node.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Save("n_x", "ntok"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if err := f.Save("n_y", "ntok"); err == nil {
		t.Fatal("locked dir save passed")
	}

	// SaveNew with empty halves.
	if err := creds.SaveNew(filepath.Join(dir, "a.json"), "",
		"ntok"); err == nil {
		t.Fatal("empty id save passed")
	}
	if err := creds.SaveNew(filepath.Join(dir, "a.json"),
		"n_x", ""); err == nil {
		t.Fatal("empty token save passed")
	}
	// SaveNew cannot write.
	if err := creds.SaveNew(filepath.Join(dir, "b.json"),
		"n_x", "ntok"); err == nil {
		t.Fatal("locked dir SaveNew passed")
	}

	// Clear cannot remove: the identity's directory is locked.
	dir2 := t.TempDir()
	gone := filepath.Join(dir2, "node.json")
	f4, err := creds.Open(gone)
	if err != nil {
		t.Fatal(err)
	}
	if err := f4.Save("n_z", "ntok"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir2, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir2, 0700) })
	if err := f4.Clear(); err == nil {
		t.Fatal("locked dir clear passed")
	}
}
