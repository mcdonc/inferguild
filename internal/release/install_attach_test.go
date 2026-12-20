package release

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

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
    {"id": "qwen3-32b", "container": "gguf", "path": "/w", "parallel": 4}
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

	code, out := runInstaller(
		t,
		srv.URL,
		root,
		"",
		"--yes",
		"--engine-url",
		"http://127.0.0.1:8000",
	)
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

	code, out := runInstaller(
		t,
		srv.URL,
		root,
		"",
		"--yes",
		"--model",
		"qwen3-32b",
	)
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

	code, out := runInstaller(t, srv.URL, root, "", append([]string{"--yes",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "vllm\n0.8"}, modelFacts("qwen3-32b")...)...)
	if code == 0 {
		t.Fatalf("a newline-bearing identity installed anyway:\n%s", out)
	}
	if !strings.Contains(out, "printable ASCII") {
		t.Errorf("refusal does not name the character guard:\n%s", out)
	}
	mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
}

// TestInstallerKeepsTwoIdBlock pins #81's cap lift at the kept
// block: a hand-edited block holding two models installs — the daemon
// boots several attach models now, and the installer's old
// occurrence-count cap is gone with it. Both hand-edit shapes are
// kept untouched: two models on one line with spaces around the
// colons, and an id split across a line boundary. Every model
// carries container and path (#147's floor): a kept id-only block is
// the refusal TestInstallerRefusesIdOnlyKeptBlock pins.
func TestInstallerKeepsTwoIdBlock(t *testing.T) {
	spaced := `{"id" : "a", "container" : "gguf", "path" : "/w/a"}, ` +
		`{"id" : "b", "container" : "rad", "path" : "/w/b"}`
	split := "{\"id\"\n: \"a\", \"container\"\n: \"gguf\", " +
		"\"path\"\n: \"/w/a\"}, {\"id\"\n: \"b\", \"container\"\n: \"rad\", " +
		"\"path\"\n: \"/w/b\"}"
	for name, block := range map[string]string{
		"spaced colons, one line": spaced,
		"id split across lines":   split,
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
			if err := os.WriteFile(
				filepath.Join(stateDir, "engine.json"),
				[]byte(existing),
				0o644,
			); err != nil {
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
// --engine-url, each with its full intake (#147) — a config the
// daemon boots.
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
		"--model", "qwen3-32b",
		"--container", "gguf", "--path", "/srv/models/qwen3-32b",
		"--quant", "q4_k_m", "--context", "32768",
		"--model", "gpt-oss-20b",
		"--container", "safetensors", "--path", "/srv/models/gpt-oss-20b",
		"--quant", "fp8", "--context", "16384")
	if code != 0 {
		t.Fatalf("two --model flags did not install:\n%s", out)
	}
	raw, err := os.ReadFile(
		filepath.Join(root, "var/lib/inferguild/engine.json"),
	)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		URL    string `json:"url"`
		Models []struct {
			ID        string `json:"id"`
			Container string `json:"container"`
			Path      string `json:"path"`
			Quant     string `json:"quant"`
			Context   int    `json:"context"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse installed config: %v", err)
	}
	if cfg.URL != "http://127.0.0.1:8000" || len(cfg.Models) != 2 {
		t.Errorf("installed config = %s, want both ids behind the one URL", raw)
	}
	first, second := cfg.Models[0], cfg.Models[1]
	if first.ID != "qwen3-32b" || first.Container != "gguf" ||
		first.Path != "/srv/models/qwen3-32b" ||
		first.Quant != "q4_k_m" || first.Context != 32768 {
		t.Errorf("first model = %+v, want the intake's facts", first)
	}
	if second.ID != "gpt-oss-20b" || second.Container != "safetensors" ||
		second.Path != "/srv/models/gpt-oss-20b" ||
		second.Quant != "fp8" || second.Context != 16384 {
		t.Errorf("second model = %+v, want its own intake's facts", second)
	}
}

// TestInstallerRefusesModelWithoutFacts pins #147 at the fresh
// install: byte validation is the trust floor, so --model without
// its full intake is a refusal — the declared rung is not produced
// at launch, and the installer never writes a config the daemon
// refuses at boot.
func TestInstallerRefusesModelWithoutFacts(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"id alone": {[]string{"--model", "qwen3-32b"}, "#147"},
		"container without path": {[]string{"--model", "qwen3-32b",
			"--container", "gguf"}, "--path"},
		"facts without quant": {[]string{"--model", "qwen3-32b",
			"--container", "gguf", "--path", "/w"}, "--quant"},
		"facts without context": {[]string{"--model", "qwen3-32b",
			"--container", "gguf", "--path", "/w", "--quant", "q4_k_m"},
			"--context"},
	} {
		t.Run(name, func(t *testing.T) {
			f := stageSet(t, nil)
			ch, err := openWith(t, f)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			srv := serve(t, ch)
			root := t.TempDir()
			full := append([]string{"--yes",
				"--engine-url", "http://127.0.0.1:8000"}, tc.args...)
			code, out := runInstaller(t, srv.URL, root, "", full...)
			if code == 0 {
				t.Fatalf("an incomplete model intake installed anyway:\n%s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("refusal does not name %q:\n%s", tc.want, out)
			}
			mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
		})
	}
}

// TestInstallerRefusesBadModelFacts pins the fact guards: a format
// the catalog does not bless, a context that is not a token count,
// and paths or quant words the config cannot carry are refusals at
// install, not a config the daemon dies on later. The base args
// carry the whole intake, so each case exercises exactly the guard
// it names — the container check would otherwise eat every case
// before its guard ran.
func TestInstallerRefusesBadModelFacts(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"unknown container": {args: []string{"--container", "onnx"},
			want: "must be one of"},
		"zero context": {args: []string{"--context", "0"},
			want: "token count"},
		"leading-zero context": {args: []string{"--context", "08192"},
			want: "leading zero"},
		"non-numeric context": {args: []string{"--context", "32k"},
			want: "token count"},
		"multi-word quant": {args: []string{"--quant", "q4 k_m"},
			want: "one word"},
		"non-ascii quant": {args: []string{"--quant", "q4_\u00e9"},
			want: "printable ASCII"},
		"relative path": {args: []string{"--path", "srv/models/m"},
			want: "must be absolute"},
		"non-ascii path": {args: []string{"--path", "/srv/mod\u00e8ls"},
			want: "printable ASCII"},
		"control-char path": {args: []string{"--path", "/srv/mod\u0001els"},
			want: "printable ASCII"},
	} {
		t.Run(name, func(t *testing.T) {
			f := stageSet(t, nil)
			ch, err := openWith(t, f)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			srv := serve(t, ch)
			root := t.TempDir()
			full := append([]string{"--yes",
				"--engine-url", "http://127.0.0.1:8000",
				"--model", "qwen3-32b",
				"--container", "gguf",
				"--path", "/w",
				"--quant", "q4_k_m",
				"--context", "32768"}, tc.args...)
			code, out := runInstaller(t, srv.URL, root, "", full...)
			if code == 0 {
				t.Fatalf("bad model facts installed anyway:\n%s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("refusal does not name %q:\n%s", tc.want, out)
			}
			mustNotExist(t, filepath.Join(root, "usr/local/bin/inferguild-beadle"))
		})
	}
}

// TestInstallerRefusesIdOnlyKeptBlock pins #147 at the kept block:
// a hand-edited config whose models name no container is a config
// the daemon refuses at boot, and the refusal must leave the
// member's config untouched — the fix is the hand edit, then a
// re-run.
func TestInstallerRefusesIdOnlyKeptBlock(t *testing.T) {
	for name, block := range map[string]string{
		"one id-only model": `{"id": "qwen3-32b"}`,
		// The count gate's target shape: one full model beside one
		// id-only model whose key is split across lines — the
		// line-based count missed the split id, and the gate let the
		// block through.
		"split id beside a full model": `{"id" : "a",` +
			` "container" : "gguf", "path" : "/w/a"},` +
			"{\"id\"\n: \"b\"}",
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
			if err := os.WriteFile(
				filepath.Join(stateDir, "engine.json"),
				[]byte(existing),
				0o644,
			); err != nil {
				t.Fatal(err)
			}

			code, out := runInstaller(t, srv.URL, root, "", "--yes",
				"--engine-url", "http://127.0.0.1:8000")
			if code == 0 {
				t.Fatalf("a kept id-only block installed anyway:\n%s", out)
			}
			if !strings.Contains(out, "container") {
				t.Errorf("refusal does not name the container floor:\n%s", out)
			}
			raw, err := os.ReadFile(filepath.Join(stateDir, "engine.json"))
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != existing {
				t.Error("the refusal disturbed the member's config")
			}
		})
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
	if err := os.WriteFile(
		filepath.Join(stateDir, "engine.json"),
		[]byte(existing),
		0o644,
	); err != nil {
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
    {"id": "qwen3-32b", "url": "http://127.0.0.1:8000",
     "container": "safetensors", "path": "/srv/models/qwen3-32b"},
    {"id": "llama-3.3-70b", "url": "http://127.0.0.1:8001",
     "container": "safetensors", "path": "/srv/models/llama-3.3-70b"}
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
		cfg.Models[0].ID != "qwen3-32b" ||
		cfg.Models[0].URL != "http://127.0.0.1:8000" ||
		cfg.Models[1].ID != "llama-3.3-70b" ||
		cfg.Models[1].URL != "http://127.0.0.1:8001" {
		t.Errorf(
			"installed config = %s, want the kept per-model urls intact",
			raw,
		)
	}
}

// TestInstallerPrintsAResultJSON pins the machine-readable result
// (#148): exactly one JSON object on the success path, its paths
// pointing at what landed, and awaiting_member null in a fixture
// install (no service runs, so no approval link exists yet). The
// intake's driver is the joiner's coding agent; the contract is
// the output, not the prose.
// runInstallerStd runs the installer and returns stdout separately
// from the combined output: the result contract (#148) is "stdout
// carries exactly one JSON object", and a combined capture cannot
// see the difference between a clean stdout and a polluted one.
func runInstallerStd(
	t *testing.T,
	srvURL, root string,
	args ...string,
) (int, string, string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "beadle.sh")
	if err := os.WriteFile(script, installerSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	if srvURL != "" {
		cmd.Args = append(cmd.Args, srvURL)
	}
	cmd.Env = append(os.Environ(), "BEADLE_INSTALL_ROOT="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stdout, combined bytes.Buffer
	cmd.Stdout = io.MultiWriter(&stdout, &combined)
	cmd.Stderr = &combined
	err := cmd.Run()
	code := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run installer: %v\n%s", err, combined.String())
		}
		code = exitErr.ExitCode()
	}
	return code, combined.String(), stdout.String()
}

func TestInstallerPrintsAResultJSON(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := serve(t, ch)
	root := t.TempDir()

	code, out, stdout := runInstallerStd(t, srv.URL, root, "--yes",
		"--engine-url", "http://127.0.0.1:8000",
		"--model", "qwen3-32b",
		"--container", "gguf",
		"--path", "/var/lib/models/qwen3-32b",
		"--quant", "q4_k_m",
		"--context", "32768")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	// The contract is stdout itself, not a lucky line inside the
	// combined output: exactly one line, exactly the result object.
	// (systemctl enable --now prints its symlink line to stdout on
	// a real first install; every service command's stdout is
	// redirected into the narration to keep this true.)
	stdout = strings.TrimSpace(stdout)
	if strings.Count(stdout, "\n") != 0 {
		t.Fatalf("stdout carries %d lines, want exactly the one JSON "+
			"object:\n%q", strings.Count(stdout, "\n")+1, stdout)
	}
	if !strings.HasPrefix(stdout, `{"installed":`) {
		t.Fatalf("stdout is not the result JSON:\n%q", stdout)
	}
	line := stdout
	var res struct {
		Installed      bool    `json:"installed"`
		Version        string  `json:"version"`
		Beadle         string  `json:"beadle"`
		EngineJSON     string  `json:"engine_json"`
		StateDir       string  `json:"state_dir"`
		Guildhall      string  `json:"guildhall"`
		NodeURL        string  `json:"node_url"`
		AwaitingMember *string `json:"awaiting_member"`
	}
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("result JSON does not parse: %v\n%s", err, line)
	}
	if !res.Installed || res.EngineJSON == "" || res.StateDir == "" {
		t.Fatalf("result: %+v", res)
	}
	if res.Beadle != filepath.Join(root, "usr/local/bin/inferguild-beadle") {
		t.Errorf("beadle path: %q", res.Beadle)
	}
	if res.EngineJSON != filepath.Join(
		root, "var/lib/inferguild/engine.json",
	) {
		t.Errorf("engine_json path: %q", res.EngineJSON)
	}
	if res.NodeURL == "" || res.Guildhall != srv.URL {
		t.Errorf("urls: %+v", res)
	}
	if res.AwaitingMember != nil {
		t.Errorf("a root-only install carries no link: %v",
			*res.AwaitingMember)
	}
}
