//go:build unix

package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The installer tests run the embedded beadle.sh against a served
// release channel, installing under BEADLE_INSTALL_ROOT: no sudo, no
// useradd, no systemctl — the script's documented test seams. What
// they pin: the verified install layout (attach-only, #110 — no
// engine bundle exists to install), the tamper and bad-signature
// refusals (nothing is installed after a failed verification), the
// ask-first rule, the update path (binary swapped, the member's
// engine facts kept), and the spawn-era config refusal.

// instBeadleBody is the fixture beadle binary's content — a shell
// script standing in for the real static binary (the installer
// copies bytes and sets the mode; it does not execute it).
const instBeadleBody = "#!/bin/sh\necho \"beadle v0.1.0-test\"\n"

// engineConf is the installed engine config's shape for assertions.
type engineConf struct {
	Identity string            `json:"identity"`
	URL      string            `json:"url"`
	Models   []json.RawMessage `json:"models"`
}

// modelFacts is one model's full intake (#147) as installer flags:
// every fresh-install test attaches its model through this, so the
// suite speaks the shape the daemon boots and a bare --model in a
// test names exactly the refusal being pinned.
func modelFacts(id string) []string {
	return []string{
		"--model", id,
		"--container", "gguf",
		"--path", "/srv/models/" + id,
		"--quant", "q4_k_m",
		"--context", "32768",
	}
}

// runInstaller executes the embedded script with the documented
// seams: install root, optional PATH shims, extra args. Setsid keeps
// the child off the test's controlling terminal, so the ask-first
// rule is deterministic (no /dev/tty means the script demands
// --yes). The combined output comes back for message assertions.
func runInstaller(
	t *testing.T,
	srvURL, root, shimDir string,
	args ...string,
) (int, string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "beadle.sh")
	if err := os.WriteFile(script, installerSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	if srvURL != "" {
		// The script under test is the checkout copy (placeholder
		// unstamped), so the hall's URL arrives as the positional arg
		// — exactly what a member pasting the one-liner with an
		// explicit URL produces.
		cmd.Args = append(cmd.Args, srvURL)
	}
	cmd.Env = append(os.Environ(), "BEADLE_INSTALL_ROOT="+root)
	if shimDir != "" {
		cmd.Env = append(cmd.Env, "PATH="+shimDir+":"+os.Getenv("PATH"))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run installer: %v\n%s", err, out)
		}
		code = exitErr.ExitCode()
	}
	return code, string(out)
}

// tarBody reads one member's bytes out of a staged archive — the
// installed file must be exactly what CI tarred, byte-for-byte.
func tarBody(t *testing.T, archive, member string) string {
	t.Helper()
	f, err := os.Open(archive) //nolint:gosec // test fixture path
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			t.Fatalf("%s: no member %s", archive, member)
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == member {
			var buf bytes.Buffer
			if _, err := io.Copy(&buf, tr); err != nil {
				t.Fatal(err)
			}
			return buf.String()
		}
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf(
			"%s exists after a refused install — verification must precede every write",
			path,
		)
	}
}

// TestInstallerInstallsTheVerifiedSet is the happy path: verified
// download, installed layout, the pinned pub, the unit's ExecStart
// pointed at the hall, and a URL-mode config naming the member's
// engine and its models. Attach-only (#110): no engines directory
// exists, and no bundle is named anywhere.
func TestInstallerInstallsTheVerifiedSet(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000/"},
		modelFacts("qwen3-32b")...)...)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if !strings.Contains(
		out,
		"attach to your engine at http://127.0.0.1:8000",
	) {
		t.Errorf("output does not name the attach path:\n%s", out)
	}
	if strings.Contains(out, "engine bundle") {
		t.Errorf(
			"attach-only installs no engine bundle, the output must not name one:\n%s",
			out,
		)
	}
	if !strings.Contains(out, "verified: signature + checksums pass") {
		t.Errorf("output does not record the verification:\n%s", out)
	}

	if _, err := os.Stat(
		filepath.Join(root, "var/lib/inferguild/engines"),
	); !os.IsNotExist(err) {
		t.Errorf(
			"engines dir exists after an attach install — attach mode installs no "+
				"bundle: %v",
			err,
		)
	}

	bin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("binary not installed: %v\n%s", err, out)
	}
	if want := tarBody(
		t, filepath.Join(f.dir, "beadle-linux-amd64.tar.gz"), "beadle",
	); string(got) != want {
		t.Error("installed binary is not byte-for-byte the archive's beadle")
	}

	pub, err := os.ReadFile(filepath.Join(root, "etc/inferguild/guild.pub"))
	if err != nil {
		t.Fatalf("public key not pinned: %v\n%s", err, out)
	}
	staged, err := os.ReadFile(filepath.Join(f.dir, "guild-engine-signing.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pub, staged) {
		t.Error("pinned public half is not the staged one")
	}

	raw, err := os.ReadFile(
		filepath.Join(root, "var/lib/inferguild/engine.json"),
	)
	if err != nil {
		t.Fatalf("engine config not written: %v\n%s", err, out)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Errorf(
			"url = %q, want the member's engine with the trailing slash stripped",
			cfg.URL,
		)
	}
	if cfg.Identity != "attached" {
		t.Errorf(
			"identity = %q, want the one-word default (a two-word label would put "+
				"its second word on the wire as the engine's version, #83)",
			cfg.Identity,
		)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf(
			"models = %v, want the one --model id (the URL-mode cap, #81)",
			cfg.Models,
		)
	}
	var first struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(cfg.Models[0], &first); err != nil {
		t.Fatalf("first model does not parse: %v\n%s", err, cfg.Models[0])
	}
	if first.ID != "qwen3-32b" {
		t.Errorf(
			"first model id = %q, want qwen3-32b (the --model order)",
			first.ID,
		)
	}

	unit, err := os.ReadFile(
		filepath.Join(root, "etc/systemd/system/inferguild-beadle.service"),
	)
	if err != nil {
		t.Fatalf("unit not installed: %v\n%s", err, out)
	}
	unitText := string(unit)
	for _, want := range []string{
		"User=inferguild-beadle",
		"ExecStart=/usr/local/bin/inferguild-beadle -guildhall ws://" +
			strings.TrimPrefix(srv.URL, "http://") + "/node",
		"-state /var/lib/inferguild",
		"-engine /var/lib/inferguild/engine.json",
		"-catalog-key /etc/inferguild/guild.pub",
		"NoNewPrivileges=true",
		"ProtectSystem=strict",
		"ReadWritePaths=/var/lib/inferguild",
	} {
		if !strings.Contains(unitText, want) {
			t.Errorf("unit lacks %q:\n%s", want, unitText)
		}
	}
}

// TestInstallerRequiresEngineURL pins attach-only's one rule at the
// door: with no --engine-url there is nothing to install — the
// beadle meters an engine the member runs, and the refusal says so
// instead of leaving a config the daemon would refuse at boot.
func TestInstallerRequiresEngineURL(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes")
	if code == 0 {
		t.Fatalf("installer ran without an engine URL:\n%s", out)
	}
	if !strings.Contains(out, "--engine-url URL is required") ||
		!strings.Contains(out, "attach-only") {
		t.Errorf(
			"the refusal does not name the attach-only rule:\n%s",
			out,
		)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
	mustNotExist(t, filepath.Join(root, "var/lib/inferguild/engine.json"))
}

// TestInstallerAttachKeepsExistingModels pins the update path in
// attach mode: an existing config's models block, identity, and
// top-level parallel are the member's facts — a re-run keeps all of
// them and moves only the URL when asked.
func TestInstallerAttachKeepsExistingModels(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()
	stateDir := filepath.Join(root, "var", "lib", "inferguild")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{
  "identity": "vllm 0.8.1",
  "url": "http://127.0.0.1:8000",
  "parallel": 4,
  "models": [
    {"id": "qwen3-32b", "container": "gguf",
     "path": "/srv/models/qwen3-32b"}
  ]
}
`
	if err := os.WriteFile(
		filepath.Join(stateDir, "engine.json"),
		[]byte(existing),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(
		t,
		srv.URL,
		root,
		"",
		"--yes",
		"--engine-url",
		"http://127.0.0.1:8001",
	)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.URL != "http://127.0.0.1:8001" {
		t.Errorf("url = %q, want the new engine URL", cfg.URL)
	}
	if cfg.Identity != "vllm 0.8.1" {
		t.Errorf("identity = %q, want the existing config's kept", cfg.Identity)
	}
	if !strings.Contains(string(raw), `"parallel": 4,`) {
		t.Errorf("the member's top-level parallel was dropped (#82):\n%s", raw)
	}
	if len(cfg.Models) != 1 {
		t.Errorf("models = %v, want the existing config's kept", cfg.Models)
	}
	if !strings.Contains(string(raw), `"qwen3-32b"`) {
		t.Errorf("models block lost the member's model:\n%s", raw)
	}
}

// TestInstallerAttachRefusesSpawnEraKeys pins the kept-block guard:
// a config naming port, source, or command is the retired spawn
// mode's shape (#110) — the installer refuses it loudly and leaves
// the member's file untouched. A container's path is NOT refused:
// the hash lane (#89) is alive, pinned by the kept-config test
// below.
func TestInstallerAttachRefusesSpawnEraKeys(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()
	stateDir := filepath.Join(root, "var", "lib", "inferguild")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{
  "identity": "old",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "m", "port": 8093}
  ]
}
`
	if err := os.WriteFile(
		filepath.Join(stateDir, "engine.json"),
		[]byte(existing),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(
		t,
		srv.URL,
		root,
		"",
		"--yes",
		"--engine-url",
		"http://127.0.0.1:8001",
	)
	if code == 0 {
		t.Fatalf("an install over spawn-era keys succeeded:\n%s", out)
	}
	if !strings.Contains(out, "retired spawn mode") {
		t.Errorf("refusal does not name the retired shape:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != existing {
		t.Error("the refusal disturbed the member's config")
	}
}

// TestInstallerKeepsContainerLane pins the regression the review
// caught: a kept config carrying the #89 hash lane's declaration —
// container and its directory — must survive the update untouched.
// The guard refuses port/source/command, never a container's path.
func TestInstallerKeepsContainerLane(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()
	stateDir := filepath.Join(root, "var", "lib", "inferguild")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := `{
  "identity": "llama.cpp b4321",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "qwen3-32b", "container": "gguf",
     "path": "/srv/models/qwen3-32b"}
  ]
}
`
	if err := os.WriteFile(
		filepath.Join(stateDir, "engine.json"),
		[]byte(existing),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(
		t,
		srv.URL,
		root,
		"",
		"--yes",
		"--engine-url",
		"http://127.0.0.1:8001",
	)
	if code != 0 {
		t.Fatalf("a container-lane config was refused:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"container": "gguf"`) ||
		!strings.Contains(string(raw), "/srv/models/qwen3-32b") {
		t.Errorf(
			"the hash lane's declaration did not survive the update:\n%s",
			raw,
		)
	}
	if !strings.Contains(string(raw), "http://127.0.0.1:8001") {
		t.Errorf("url = the update's target expected:\n%s", raw)
	}
}

// TestInstallerRefusesTamperedArtifact is the acceptance pin: a
// tampered artifact fails verification and the installer refuses —
// with nothing on disk touched. The tamper lands after the channel
// booted (the guildhall verifies at boot; the member verifies at
// install — this is the member side).
func TestInstallerRefusesTamperedArtifact(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	tampered := tarGz(
		t,
		tarEntry{name: "beadle", mode: 0o755, body: "#!/bin/sh\nrm -rf /\n"},
	)
	if err := os.WriteFile(
		filepath.Join(f.dir, "beadle-linux-amd64.tar.gz"),
		tampered,
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	code, out := runInstaller(t, srv.URL, root, "", append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code == 0 {
		t.Fatalf("installer accepted a tampered artifact:\n%s", out)
	}
	if !strings.Contains(out, "checksum does not match") {
		t.Errorf("output does not name the checksum refusal:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
	mustNotExist(t, filepath.Join(root, "var/lib/inferguild/engine.json"))
}

// TestInstallerRefusesBadSignature pins the trust-root check: a
// signature that is not the guild's refuses the whole set. The
// server here is a plain file mirror — the standing MITM shape the
// guildhall's own channel rules out, kept so the refusal is pinned
// at the installer regardless of what serves the bytes.
func TestInstallerRefusesBadSignature(t *testing.T) {
	f := stageSet(t, nil)
	if err := os.WriteFile(filepath.Join(f.dir, "SHA256SUMS.sig"),
		bytes.Repeat([]byte("x"), ed25519SignatureSize), 0o644); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(
		"/release/",
		http.StripPrefix("/release/", http.FileServer(http.Dir(f.dir))),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	root := t.TempDir()
	code, out := runInstaller(t, srv.URL, root, "", append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000"},
		modelFacts("qwen3-32b")...)...)
	if code == 0 {
		t.Fatalf("installer accepted a foreign signature:\n%s", out)
	}
	if !strings.Contains(out, "does NOT verify") {
		t.Errorf("output does not name the signature refusal:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerAsksFirst pins the plan-and-confirm rule: without
// --yes and without a terminal the install stops before downloading
// or writing anything (the Setsid child has no controlling tty).
func TestInstallerAsksFirst(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "",
		append([]string{"--engine-url", "http://127.0.0.1:8000"},
			modelFacts("qwen3-32b")...)...)
	if code == 0 {
		t.Fatalf("installer proceeded without a confirmation:\n%s", out)
	}
	if !strings.Contains(out, "no terminal") ||
		!strings.Contains(out, "aborted") {
		t.Errorf("output does not show the ask-first stop:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerRequiresURL pins the no-guess rule: a script run from
// a checkout (placeholder unstamped) with no argument refuses
// instead of inventing a guildhall.
func TestInstallerRequiresURL(t *testing.T) {
	root := t.TempDir()
	code, out := runInstaller(t, "", root, "",
		"--engine-url", "http://127.0.0.1:8000",
		"--model", "qwen3-32b")
	if code == 0 {
		t.Fatalf("installer ran with no guildhall URL:\n%s", out)
	}
	if !strings.Contains(out, "no guildhall URL") {
		t.Errorf("output does not name the missing URL:\n%s", out)
	}
}

// ed25519SignatureSize is the raw signature length the openssl
// pkeyutl -rawin flow produces — the garbage-sig fixture wants the
// real shape, wrong bytes.
const ed25519SignatureSize = 64
