package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstallerMigratesPreRenameLayout pins the rename migration
// (#157) at the fixture-root level: a root pre-seeded with the old
// binary and old unit ends up with the new binary, the new unit,
// and the old unit gone. The fixture root skips the service
// plumbing by design; the block's file half still runs where the
// root itself holds the old artifacts (the darwin gate covers the
// user lookup, which a root cannot have — the binary and plist
// halves are what a root can pin).
func TestInstallerMigratesPreRenameLayout(t *testing.T) {
	f := darwinSet(t)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	shim := unameShim(t, "Darwin", "arm64")
	root := t.TempDir()

	// The old install's files, pre-rename layout.
	oldBin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	if err := os.MkdirAll(filepath.Dir(oldBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPlist := filepath.Join(root, "Library", "LaunchDaemons",
		"guild.inferguild-beadle.plist")
	if err := os.MkdirAll(filepath.Dir(oldPlist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPlist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, shim, append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}

	if _, err := os.Stat(oldBin); !os.IsNotExist(err) {
		t.Errorf("the old binary survived the migration")
	}
	if _, err := os.Stat(oldPlist); !os.IsNotExist(err) {
		t.Errorf("the old LaunchDaemon plist survived the migration")
	}
	if _, err := os.Stat(filepath.Join(root, "usr/local/bin/guild")); err != nil {
		t.Errorf("the new binary did not install: %v", err)
	}
	if !strings.Contains(out, "rename cleanup") {
		t.Errorf("the migration never narrated:\n%s", out)
	}
}
