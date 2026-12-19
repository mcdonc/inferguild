package release

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
    {"id": "qwen3-32b", "parallel": 4}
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
	raw, err := os.ReadFile(
		filepath.Join(root, "var/lib/inferguild/engine.json"),
	)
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
		t.Errorf(
			"installed config = %s, want both map ids behind the one URL",
			raw,
		)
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
    {"id": "qwen3-32b", "url": "http://127.0.0.1:8000"},
    {"id": "llama-3.3-70b", "url": "http://127.0.0.1:8001"}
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

// TestInstallerBundleRefusesAttachConfig pins the crossing in the
// other direction (#80): a bundle install over an attach config
// would rewrite it into a command-mode config whose kept models
// cannot boot — the plain installer refuses instead.
