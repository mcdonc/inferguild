//go:build unix

package release

import (
	"encoding/json"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The darwin path (#107) runs the mac shape on Linux CI through a
// uname shim: the installer's only host dependency is what uname
// answers, so the shim decides the platform the script sees. The
// service setup itself never runs here — every installer test goes
// through BEADLE_INSTALL_ROOT, the documented no-sudo seam — what
// the tests pin is the platform selection, the install layout, and
// the refusals.

// darwinSet stages the release set an Apple Silicon Mac downloads:
// the linux fixtures plus the darwin/arm64 tarball, all covered by
// one signed SHA256SUMS (the mutate hook runs before the sums).
func darwinSet(t *testing.T) *fixture {
	t.Helper()
	return stageSet(t, func(files map[string][]byte) {
		files["beadle-darwin-arm64.tar.gz"] = tarGz(
			t,
			tarEntry{name: "beadle", mode: 0o755, body: instBeadleBody},
		)
	})
}

// unameShim prepends a PATH dir whose uname answers the given
// kernel name and machine: the darwin path's only host dependency,
// so the tests run the mac shape on Linux CI.
func unameShim(t *testing.T, kernel, machine string) string {
	t.Helper()
	dir := t.TempDir()
	body := "#!/bin/sh\ncase \"$1\" in\n-m) echo " + machine +
		" ;;\n*) echo " + kernel + " ;;\nesac\n"
	if err := os.WriteFile(
		filepath.Join(dir, "uname"), []byte(body), 0o755,
	); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestInstallerDarwinArm64Installs is the Apple Silicon happy path:
// the uname shim says Darwin/arm64, the installer fetches the
// darwin/arm64 tarball, installs byte-for-byte under the test root,
// and writes the attach config to the macOS state path — the
// Application Support dir DESIGN documents, not the Linux one.
func TestInstallerDarwinArm64Installs(t *testing.T) {
	f := darwinSet(t)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	shim := unameShim(t, "Darwin", "arm64")
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, shim, append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if !strings.Contains(out, "on darwin/arm64") {
		t.Errorf("output does not name the darwin platform:\n%s", out)
	}

	bin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("binary not installed: %v\n%s", err, out)
	}
	if want := tarBody(
		t, filepath.Join(f.dir, "beadle-darwin-arm64.tar.gz"), "beadle",
	); string(got) != want {
		t.Error("installed binary is not the darwin archive's beadle")
	}

	raw, err := os.ReadFile(filepath.Join(root,
		"Library", "Application Support", "inferguild", "engine.json"))
	if err != nil {
		t.Fatalf("engine config not at the macOS state path: %v\n%s", err, out)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.URL != "http://127.0.0.1:8000" || len(cfg.Models) != 1 {
		t.Errorf("installed config = %s, want the attach shape", raw)
	}

	if _, err := os.Stat(filepath.Join(root,
		"etc/systemd/system")); !os.IsNotExist(err) {
		t.Errorf("the darwin install wrote a systemd unit: %v", err)
	}

	// The staged service file is the LaunchDaemon (the Linux install
	// stages a unit under the same seam): the beadle's flags, the
	// dedicated user, and the state-dir log the approval link lands
	// in.
	plist, err := os.ReadFile(filepath.Join(root,
		"Library", "LaunchDaemons", "guild.inferguild-beadle.plist"))
	if err != nil {
		t.Fatalf("LaunchDaemon not staged: %v\n%s", err, out)
	}
	plistText := string(plist)
	for _, want := range []string{
		"<key>Label</key>",
		"<string>guild.inferguild-beadle</string>",
		"<string>inferguild-beadle</string>", // UserName: unprivileged
		"-guildhall",
		"ws://" + strings.TrimPrefix(srv.URL, "http://") + "/node",
		"<string>/Library/Application Support/inferguild/beadle.log</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
	} {
		if !strings.Contains(plistText, want) {
			t.Errorf("LaunchDaemon lacks %q:\n%s", want, plistText)
		}
	}
	if !plistValid(t, plistText) {
		t.Errorf("the staged plist is not well-formed XML:\n%s", plistText)
	}
}

// plistValid parses text as XML — the staged plist must open in
// launchd, so the fixture proves it at least parses.
func plistValid(t *testing.T, text string) bool {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(text))
	for {
		if err := dec.Decode(&struct{}{}); err == io.EOF {
			return true
		} else if err != nil {
			return false
		}
	}
}

// TestInstallerDarwinUpdateSwapsTheBinary pins the macOS update
// story: a re-run over an existing darwin install reports the
// upgrade, replaces the binary through the rename path (no .new
// litter), and keeps the member's models while moving the URL.
func TestInstallerDarwinUpdateSwapsTheBinary(t *testing.T) {
	f := darwinSet(t)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	shim := unameShim(t, "Darwin", "arm64")
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, shim, append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code != 0 {
		t.Fatalf("first install: exit = %d\n%s", code, out)
	}

	code, out = runInstaller(t, srv.URL, root, shim, "--yes",
		"--engine-url", "http://127.0.0.1:8001")
	if code != 0 {
		t.Fatalf("update: exit = %d\n%s", code, out)
	}
	if !strings.Contains(out, "updating: beadle v0.1.0-test ->") {
		t.Errorf("update does not report the old version:\n%s", out)
	}

	bin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("binary not installed: %v\n%s", err, out)
	}
	if want := tarBody(
		t, filepath.Join(f.dir, "beadle-darwin-arm64.tar.gz"), "beadle",
	); string(got) != want {
		t.Error("the update did not land the archive's beadle")
	}
	mustNotExist(t, bin+".new")

	raw, err := os.ReadFile(filepath.Join(root,
		"Library", "Application Support", "inferguild", "engine.json"))
	if err != nil {
		t.Fatalf("engine config missing after the update: %v\n%s", err, out)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.URL != "http://127.0.0.1:8001" {
		t.Errorf("url = %q, want the update's new engine", cfg.URL)
	}
	if len(cfg.Models) != 1 {
		t.Errorf("models = %v, want the member's kept", cfg.Models)
	}
}

// TestInstallerRefusesCraftedGuildhallURL pins the charset gate on
// the positional URL: it lands verbatim inside the generated service
// file, so a URL carrying XML or shell metacharacters is refused
// before anything is fetched — a crafted "</string><key>Program</key>
// …" payload must never reach the root-owned plist.
func TestInstallerRefusesCraftedGuildhallURL(t *testing.T) {
	f := darwinSet(t)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	shim := unameShim(t, "Darwin", "arm64")
	root := t.TempDir()
	// The review's proven payload: closes the plist's string and
	// array, swaps the program for a shell command, reopens tags so
	// the document would parse.
	injected := srv.URL + "</string></array><key>Program</key>" +
		"<array><string>/bin/sh</string><string>-c</string>" +
		"<string>touch /tmp/OWNED</string></array><key>Swallow</key>" +
		"<array><string>"

	code, out := runInstaller(t, injected, root, shim, "--yes",
		"--engine-url", "http://127.0.0.1:8000",
		"--model", "qwen3-32b")
	if code == 0 {
		t.Fatalf("a metacharacter-bearing guildhall URL ran:\n%s", out)
	}
	if !strings.Contains(out, "plain ASCII") {
		t.Errorf("refusal does not name the charset gate:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
	plist := filepath.Join(root,
		"Library", "LaunchDaemons", "guild.inferguild-beadle.plist")
	mustNotExist(t, plist)
}

// TestInstallerRefusesIntelMac pins the one-darwin-target rule: an
// Intel Mac is refused with the reason at the door — before any
// download lands and with nothing on disk.
func TestInstallerRefusesIntelMac(t *testing.T) {
	f := darwinSet(t)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	shim := unameShim(t, "Darwin", "x86_64")
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, shim, append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code == 0 {
		t.Fatalf("an Intel Mac install ran:\n%s", out)
	}
	if !strings.Contains(out, "Intel Macs get no beadle") ||
		!strings.Contains(out, "Apple Silicon") {
		t.Errorf("refusal does not name the Intel rule:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
	mustNotExist(t, filepath.Join(root, "etc/inferguild/guild.pub"))
}

// TestInstallerDarwinRefusesMissingBundle pins the no-bundle
// refusal: a hall serving no darwin tarball stops the mac install
// cleanly (the sums name every artifact; the darwin line is absent
// here), with nothing on disk.
func TestInstallerDarwinRefusesMissingBundle(t *testing.T) {
	f := stageSet(t, nil) // linux fixtures only
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	shim := unameShim(t, "Darwin", "arm64")
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, shim, append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code == 0 {
		t.Fatalf("an install without a darwin bundle ran:\n%s", out)
	}
	if !strings.Contains(out, "no beadle for darwin/arm64") {
		t.Errorf("refusal does not name the missing platform:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}
