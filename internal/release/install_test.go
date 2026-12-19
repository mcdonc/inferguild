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
// they pin: the verified install layout, the detection order's
// backend pick, the tamper and bad-signature refusals (nothing is
// installed after a failed verification), the ask-first rule, the
// update path (bundle swapped, models kept), and attach mode's two
// shapes (#80: --engine-url installs no bundle and writes a
// URL-mode config).

// instBeadleBody is the fixture beadle binary's content — a shell
// script standing in for the real static binary (the installer
// copies bytes and sets the mode; it does not execute it).
const instBeadleBody = "#!/bin/sh\necho \"beadle v0.1.0-test\"\n"

// engineConf is the installed engine config's shape for assertions.
type engineConf struct {
	Identity string            `json:"identity"`
	URL      string            `json:"url"`
	Command  []string          `json:"command"`
	Models   []json.RawMessage `json:"models"`
}

// runInstaller executes the embedded script with the documented
// seams: install root, optional PATH shims, extra args. Setsid keeps
// the child off the test's controlling terminal, so the ask-first
// rule is deterministic (no /dev/tty means the script demands
// --yes). The combined output comes back for message assertions.
func runInstaller(t *testing.T, srvURL, root, shimDir string, args ...string) (int, string) {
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
		t.Errorf("%s exists after a refused install — verification must precede every write", path)
	}
}

// TestInstallerInstallsTheVerifiedSet is the happy path: verified
// download, installed layout, the pinned pub, the unit's ExecStart
// pointed at the hall, and a valid engine config naming the bundle.
func TestInstallerInstallsTheVerifiedSet(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if !strings.Contains(out, "cpu bundle") {
		t.Errorf("output does not name the detected backend:\n%s", out)
	}
	if !strings.Contains(out, "verified: signature + checksums pass") {
		t.Errorf("output does not record the verification:\n%s", out)
	}

	bin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("binary not installed: %v\n%s", err, out)
	}
	if want := tarBody(t, filepath.Join(f.dir, "beadle-linux-amd64.tar.gz"), "beadle"); string(got) != want {
		t.Error("installed binary is not byte-for-byte the archive's beadle")
	}

	engineBin := filepath.Join(root, "var/lib/inferguild/engines/cpu-b13368/bin/llama-server")
	if _, err := os.Stat(engineBin); err != nil {
		t.Fatalf("engine bundle not extracted: %v\n%s", err, out)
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

	raw, err := os.ReadFile(filepath.Join(root, "var/lib/inferguild/engine.json"))
	if err != nil {
		t.Fatalf("engine config not written: %v\n%s", err, out)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.Identity != "llama.cpp b13368" {
		t.Errorf("identity = %q, want the bundle's build", cfg.Identity)
	}
	if len(cfg.Command) != 1 || !strings.HasSuffix(cfg.Command[0], "engines/cpu-b13368/bin/llama-server-run") {
		t.Errorf("command = %v, want the extracted bundle's llama-server", cfg.Command)
	}
	if cfg.URL != "" {
		t.Errorf("url = %q, want empty — bundle mode spawns, it does not attach", cfg.URL)
	}
	if len(cfg.Models) != 0 {
		t.Errorf("fresh install carries models %v, want none (provisioning is a later step)", cfg.Models)
	}

	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/inferguild-beadle.service"))
	if err != nil {
		t.Fatalf("unit not installed: %v\n%s", err, out)
	}
	unitText := string(unit)
	for _, want := range []string{
		"User=inferguild-beadle",
		"ExecStart=/usr/local/bin/inferguild-beadle -guildhall ws://" + strings.TrimPrefix(srv.URL, "http://") + "/node",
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

// TestInstallerPicksTheDetectedBackend pins the detection order's
// outcome: a working nvidia-smi offers the cuda12 bundle, and the
// installer takes it when the hall stages it.
func TestInstallerPicksTheDetectedBackend(t *testing.T) {
	f := stageSet(t, func(files map[string][]byte) {
		files["llama-engine-cuda12-b13368.tar.gz"] = tarGz(t,
			tarEntry{name: "cuda12-b13368/bin/llama-server", mode: 0o755, body: "x"},
			tarEntry{name: "cuda12-b13368/bin/llama-server-run", mode: 0o755, body: "#!/bin/sh\nexec \"$0\" \"$@\"\n"},
			tarEntry{name: "cuda12-b13368/lib/libcudart.so", mode: 0o644, body: "x"})
	})
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)

	shim := t.TempDir()
	shimPath := filepath.Join(shim, "nvidia-smi")
	if err := os.WriteFile(shimPath, []byte("#!/bin/sh\necho \"GPU 0: Fake CUDA Device\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	code, out := runInstaller(t, srv.URL, root, shim, "--yes")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if !strings.Contains(out, "cuda12 bundle") {
		t.Errorf("output does not name the detected cuda12 backend:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(root, "var/lib/inferguild/engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Command) != 1 || !strings.HasSuffix(cfg.Command[0], "engines/cuda12-b13368/bin/llama-server-run") {
		t.Errorf("command = %v, want the cuda12 bundle's llama-server", cfg.Command)
	}
}

// TestInstallerAttachesToTheMembersEngine pins attach mode's fresh
// install (#80): --engine-url installs no bundle — the beadle binary,
// the pinned pub, the unit, and a URL-mode config naming the models
// the member declared.
func TestInstallerAttachesToTheMembersEngine(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000/",
		"--model", "qwen3-32b")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if !strings.Contains(out, "attach to your engine at http://127.0.0.1:8000") {
		t.Errorf("output does not name the attach path:\n%s", out)
	}
	if strings.Contains(out, "engine bundle") {
		t.Errorf("attach mode must not install a bundle:\n%s", out)
	}

	if _, err := os.Stat(filepath.Join(root, "var/lib/inferguild/engines")); !os.IsNotExist(err) {
		t.Errorf("engines dir exists after an attach install — attach mode installs no bundle: %v", err)
	}
	bin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("binary not installed: %v\n%s", err, out)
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

	raw, err := os.ReadFile(filepath.Join(root, "var/lib/inferguild/engine.json"))
	if err != nil {
		t.Fatalf("engine config not written: %v\n%s", err, out)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Errorf("url = %q, want the member's engine with the trailing slash stripped", cfg.URL)
	}
	if len(cfg.Command) != 0 {
		t.Errorf("command = %v, want empty — attach mode spawns nothing", cfg.Command)
	}
	if cfg.Identity != "attached" {
		t.Errorf("identity = %q, want the one-word default (a two-word label would put its second word on the wire as the engine's version, #83)", cfg.Identity)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("models = %v, want the one --model id (the URL-mode cap, #81)", cfg.Models)
	}
	var first struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(cfg.Models[0], &first); err != nil {
		t.Fatalf("first model does not parse: %v\n%s", err, cfg.Models[0])
	}
	if first.ID != "qwen3-32b" {
		t.Errorf("first model id = %q, want qwen3-32b (the --model order)", first.ID)
	}

	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/inferguild-beadle.service"))
	if err != nil {
		t.Fatalf("unit not installed: %v\n%s", err, out)
	}
	if !strings.Contains(string(unit), "User=inferguild-beadle") {
		t.Errorf("attach mode's unit lacks the dedicated user:\n%s", unit)
	}
}

// TestInstallerAttachKeepsExistingModels pins the update path in
// attach mode: an existing config's models block and identity are
// the member's facts — a re-run keeps both.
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
    {"id": "qwen3-32b", "args": ["--max-model-len", "32768"]}
  ]
}
`
	if err := os.WriteFile(filepath.Join(stateDir, "engine.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes", "--engine-url", "http://127.0.0.1:8001")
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
	if !strings.Contains(string(raw), `"args": ["--max-model-len", "32768"]`) {
		t.Errorf("kept model lost its extra fields:\n%s", raw)
	}
}

// TestInstallerAttachRefusesModelParallel pins the kept-block gate
// for #82: a model-level parallel in an attach config is the old
// shape. The slots are the engine's now; the number moves to the
// config's top level, and the installer says so instead of writing
// a config the daemon refuses at boot.
func TestInstallerAttachRefusesModelParallel(t *testing.T) {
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
  "identity": "attached engine",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "qwen3-32b", "parallel": 4}
  ]
}
`
	if err := os.WriteFile(filepath.Join(stateDir, "engine.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes", "--engine-url", "http://127.0.0.1:8001")
	if code == 0 {
		t.Fatalf("an install over a model-level parallel succeeded:\n%s", out)
	}
	if !strings.Contains(out, "top level") {
		t.Errorf("refusal does not name the fix:\n%s", out)
	}
}

// TestInstallerAttachRequiresAModel pins the fail-closed fresh
// install: an engine URL with no models declared is a refusal, with
// nothing on disk.
func TestInstallerAttachRequiresAModel(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes", "--engine-url", "http://127.0.0.1:8000")
	if code == 0 {
		t.Fatalf("attach without --model installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "--model") {
		t.Errorf("refusal does not name --model:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerModelNeedsAttachURL pins the flag pairing: --model
// without --engine-url is a usage error, before anything runs.
func TestInstallerModelNeedsAttachURL(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes", "--model", "qwen3-32b")
	if code == 0 {
		t.Fatalf("--model without --engine-url installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "--engine-url") {
		t.Errorf("refusal does not name --engine-url:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerRefusesWhitespaceModel pins the delta round's BLK-1:
// a whitespace-only --model is non-empty, but word-splitting sees
// zero words — the old -n check let an empty models block install
// successfully and the daemon crash-loop at boot.
func TestInstallerRefusesWhitespaceModel(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000", "--model", " ")
	if code == 0 {
		t.Fatalf("a whitespace-only --model installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "must not contain whitespace") {
		t.Errorf("refusal does not name the whitespace guard:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerRefusesNewlineIdentity pins the delta round's IMP-1:
// command substitution strips trailing newlines, so a lone-newline
// string passed the old emptiness check and wrote JSON the daemon
// cannot parse. The guard now counts the residue's bytes.
func TestInstallerRefusesNewlineIdentity(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "vllm\n0.8", "--model", "qwen3-32b")
	if code == 0 {
		t.Fatalf("a newline-bearing identity installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "printable ASCII") {
		t.Errorf("refusal does not name the character guard:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerKeepsTwoIdBlock pins #81's cap lift at the kept
// block: a hand-edited block holding two ids installs — the daemon
// boots several attach models now, and the installer's old
// occurrence-count cap is gone with it. Both hand-edit shapes are
// kept untouched: two ids on one line with spaces around the colon,
// and an id split across a line boundary.
func TestInstallerKeepsTwoIdBlock(t *testing.T) {
	for name, block := range map[string]string{
		"spaced colon, one line": `{"id" : "a"}, {"id" : "b"}`,
		"split across lines":     "{\"id\"\n: \"a\"}, {\"id\"\n: \"b\"}",
	} {
		t.Run(name, func(t *testing.T) {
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
  "identity": "attached engine",
  "url": "http://127.0.0.1:8000",
  "models": [
    ` + block + `
  ]
}
`
			if err := os.WriteFile(filepath.Join(stateDir, "engine.json"), []byte(existing), 0o644); err != nil {
				t.Fatal(err)
			}

			code, out := runInstaller(t, srv.URL, root, "", "--yes",
				"--engine-url", "http://127.0.0.1:8000")
			if code != 0 {
				t.Fatalf("a two-id block did not install:\n%s", out)
			}
			raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != existing {
				t.Errorf("the kept block changed:\n%s", raw)
			}
		})
	}
}

// TestInstallerAttachTakesManyModels pins #81 at the fresh install:
// several --model flags build a map of several ids behind the one
// --engine-url — a config the daemon boots.
func TestInstallerAttachTakesManyModels(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000",
		"--model", "qwen3-32b", "--model", "gpt-oss-20b")
	if code != 0 {
		t.Fatalf("two --model flags did not install:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(root, "var/lib/inferguild/engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		URL    string `json:"url"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse installed config: %v", err)
	}
	if cfg.URL != "http://127.0.0.1:8000" || len(cfg.Models) != 2 ||
		cfg.Models[0].ID != "qwen3-32b" || cfg.Models[1].ID != "gpt-oss-20b" {
		t.Errorf("installed config = %s, want both map ids behind the one URL", raw)
	}
}

// TestInstallerRefusesRepeatedModel pins the fresh-install half of
// the duplicate guard: two --model flags naming the same id would
// build a config the daemon refuses at boot (duplicate ids), so the
// installer refuses at install instead.
func TestInstallerRefusesRepeatedModel(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000",
		"--model", "qwen3-32b", "--model", "qwen3-32b")
	if code == 0 {
		t.Fatalf("a repeated --model installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "one entry per id") {
		t.Errorf("refusal does not name the duplicate:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerRefusesRepeatedIdInKeptBlock pins the kept-block half
// of the duplicate guard: a hand-edited block repeating an id is a
// config the daemon refuses at boot, and the refusal must leave the
// member's config untouched.
func TestInstallerRefusesRepeatedIdInKeptBlock(t *testing.T) {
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
  "identity": "attached engine",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "qwen3-32b"}, {"id": "qwen3-32b"}
  ]
}
`
	if err := os.WriteFile(filepath.Join(stateDir, "engine.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000")
	if code == 0 {
		t.Fatalf("a kept block with a repeated id installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "one entry per id") {
		t.Errorf("refusal does not name the duplicate:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != existing {
		t.Error("the refusal disturbed the member's config")
	}
}

// TestInstallerKeepsPerModelURLBlock pins the map's vLLM shape at
// the kept block (#81): a hand-edited config with a url per model
// and no shared one installs, its identity and per-model urls
// intact — the shared --engine-url lands beside them as the
// entries' default, changing nothing the models resolve to.
func TestInstallerKeepsPerModelURLBlock(t *testing.T) {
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
  "identity": "vllm 0.8",
  "models": [
    {"id": "qwen3-32b", "url": "http://127.0.0.1:8000"},
    {"id": "llama-3.3-70b", "url": "http://127.0.0.1:8001"}
  ]
}
`
	if err := os.WriteFile(filepath.Join(stateDir, "engine.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes",
		"--engine-url", "http://127.0.0.1:8000")
	if code != 0 {
		t.Fatalf("a per-model-url block did not install:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Identity string `json:"identity"`
		URL      string `json:"url"`
		Models   []struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse installed config: %v", err)
	}
	if cfg.Identity != "vllm 0.8" || cfg.URL != "http://127.0.0.1:8000" ||
		len(cfg.Models) != 2 ||
		cfg.Models[0].ID != "qwen3-32b" || cfg.Models[0].URL != "http://127.0.0.1:8000" ||
		cfg.Models[1].ID != "llama-3.3-70b" || cfg.Models[1].URL != "http://127.0.0.1:8001" {
		t.Errorf("installed config = %s, want the kept per-model urls intact", raw)
	}
}

// TestInstallerBundleRefusesAttachConfig pins the crossing in the
// other direction (#80): a bundle install over an attach config
// would rewrite it into a command-mode config whose kept models
// cannot boot — the plain installer refuses instead.
func TestInstallerBundleRefusesAttachConfig(t *testing.T) {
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
  "identity": "attached engine",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "qwen3-32b"}
  ]
}
`
	if err := os.WriteFile(filepath.Join(stateDir, "engine.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes")
	if code == 0 {
		t.Fatalf("a bundle install over an attach config succeeded:\n%s", out)
	}
	if !strings.Contains(out, "attach mode") {
		t.Errorf("refusal does not name attach mode:\n%s", out)
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != existing {
		t.Error("the refusal disturbed the member's config")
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
	tampered := tarGz(t, tarEntry{name: "beadle", mode: 0o755, body: "#!/bin/sh\nrm -rf /\n"})
	if err := os.WriteFile(filepath.Join(f.dir, "beadle-linux-amd64.tar.gz"), tampered, 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	code, out := runInstaller(t, srv.URL, root, "", "--yes")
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
	mux.Handle("/release/", http.StripPrefix("/release/", http.FileServer(http.Dir(f.dir))))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	root := t.TempDir()
	code, out := runInstaller(t, srv.URL, root, "", "--yes")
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

	code, out := runInstaller(t, srv.URL, root, "")
	if code == 0 {
		t.Fatalf("installer proceeded without a confirmation:\n%s", out)
	}
	if !strings.Contains(out, "no terminal") || !strings.Contains(out, "aborted") {
		t.Errorf("output does not show the ask-first stop:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerUpdateKeepsModelsAndSwapsBundle pins the update
// story: re-running swaps the bundle and binary, drops the old build
// directory, and keeps an existing engine config's models.
func TestInstallerUpdateKeepsModelsAndSwapsBundle(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "usr/local/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "var/lib/inferguild")
	if err := os.MkdirAll(filepath.Join(state, "engines/cpu-b13367"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := filepath.Join(root, "usr/local/bin/inferguild-beadle")
	if err := os.WriteFile(oldBin, []byte("#!/bin/sh\necho \"beadle v0.1.0-old\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldEngines := filepath.Join(state, "engines", "cpu-b13367", "llama-server")
	if err := os.WriteFile(oldEngines, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldConf := "{\n  \"identity\": \"llama.cpp b13367\",\n  \"command\": [\"/var/lib/inferguild/engines/cpu-b13367/llama-server\"],\n  \"models\": [\n    {\"id\": \"qwen3-8b-q4\", \"path\": \"/var/lib/inferguild/models/qwen3-8b-q4.gguf\", \"port\": 8082, \"parallel\": 1}\n  ]\n}\n"
	if err := os.WriteFile(filepath.Join(state, "engine.json"), []byte(oldConf), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if !strings.Contains(out, "updating: beadle v0.1.0-old") {
		t.Errorf("output does not frame the run as an update:\n%s", out)
	}

	if _, err := os.Stat(filepath.Join(state, "engines/cpu-b13367")); !os.IsNotExist(err) {
		t.Error("old engine build directory survived the update")
	}
	raw, err := os.ReadFile(filepath.Join(state, "engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg engineConf
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("updated engine config does not parse: %v\n%s", err, raw)
	}
	if cfg.Identity != "llama.cpp b13368" ||
		len(cfg.Command) != 1 || !strings.HasSuffix(cfg.Command[0], "engines/cpu-b13368/bin/llama-server-run") {
		t.Errorf("config did not follow the new bundle: identity %q command %v", cfg.Identity, cfg.Command)
	}
	if len(cfg.Models) != 1 {
		t.Errorf("models = %d, want the member's one model kept", len(cfg.Models))
	}
	if !strings.Contains(string(raw), "\"qwen3-8b-q4\"") {
		t.Errorf("models block lost the member's model:\n%s", raw)
	}
}

// TestInstallerReplacesTheSameBuildDirectory pins the review
// finding behind the replace-not-merge swap: when the layout changes
// but the build number does not (this PR's own rollout), the same
// named bundle directory exists on disk with the OLD flat layout. A
// merge (tar over the dir) would strand the stale root llama-server
// and backends beside the new bin/ members, executable at exactly
// the path every pre-PR config named. The installer removes the
// same-named directory before extraction, so nothing survives.
func TestInstallerReplacesTheSameBuildDirectory(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()
	state := filepath.Join(root, "var/lib/inferguild")
	stale := filepath.Join(state, "engines", "cpu-b13368")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	// The old flat layout, at the same build number the new archive
	// carries: a root llama-server and a root backend.
	for _, member := range []string{"llama-server", "libggml-cpu-x64.so"} {
		if err := os.WriteFile(filepath.Join(stale, member), []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	code, out := runInstaller(t, srv.URL, root, "", "--yes")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	for _, gone := range []string{"llama-server", "libggml-cpu-x64.so"} {
		if _, err := os.Stat(filepath.Join(stale, gone)); !os.IsNotExist(err) {
			t.Errorf("stale old-layout member %s survived the same-build update", gone)
		}
	}
	for _, want := range []string{"bin/llama-server", "bin/llama-server-run"} {
		if _, err := os.Stat(filepath.Join(stale, filepath.FromSlash(want))); err != nil {
			t.Errorf("new-layout member %s missing after the update: %v", want, err)
		}
	}
}

// TestInstallerRequiresURL pins the no-guess rule: a script run from
// a checkout (placeholder unstamped) with no argument refuses
// instead of inventing a guildhall.
func TestInstallerRequiresURL(t *testing.T) {
	root := t.TempDir()
	code, out := runInstaller(t, "", root, "")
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
