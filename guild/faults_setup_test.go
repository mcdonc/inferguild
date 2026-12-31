package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

func TestDefaultStateDirFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if got := defaultStateDir(); got != "/var/lib/guild" {
		t.Fatalf("root fallback: %q", got)
	}
}

func TestSetupWriteCLIFaults(t *testing.T) {
	clearBareEnv(t)
	// The verb without --id.
	if code, _, errOut := execGuild(t, "setup", "write"); code != 2 {
		t.Fatalf("no id: exit %d (%s)", code, errOut)
	}
	// A full write through the CLI: the engine path defaults to
	// the state dir's engine.json.
	state := t.TempDir()
	code, out, errOut := execGuild(t, "setup", "write",
		"--id", "mock-8b-q4",
		"--quant", "q4_k_m", "--context", "32768",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "llama.cpp b6322",
		"--state", state)
	if code != 0 {
		t.Fatalf("write: exit %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(state, "engine.json")); err != nil {
		t.Fatalf("default engine path: %v", err)
	}
	// The error print: an engine path that cannot be written.
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	code, out, errOut = execGuild(t, "setup", "write",
		"--id", "mock-8b-q4",
		"--quant", "q4_k_m", "--context", "32768",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "llama.cpp b6322",
		"--engine", filepath.Join(ro, "engine.json"))
	if code != 1 || !strings.Contains(out, "error") {
		t.Fatalf("unwritable engine: exit %d out %q err %q",
			code, out, errOut)
	}
}

func TestWriteConfigFaults(t *testing.T) {
	// The persisted catalog cannot be read.
	state := t.TempDir()
	persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", 8))
	if err := os.Chmod(
		filepath.Join(state, "catalog.json"), 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(state, "catalog.json"), 0600)
	})
	_, err := writeConfig(writeInputFor(state,
		filepath.Join(state, "engine.json"), nil))
	if err == nil || !strings.Contains(err.Error(), "read catalog") {
		t.Fatalf("unreadable catalog: %v", err)
	}
	// The engine config cannot be written: a read-only directory.
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	_, err = writeConfig(writeInputFor(ro,
		filepath.Join(ro, "engine.json"), nil))
	if err == nil || !strings.Contains(err.Error(), "service user") {
		t.Fatalf("read-only dir: %v", err)
	}
	// An unlinked write: no accepted catalog to compare against.
	state = t.TempDir()
	res := mustWrite(t, writeInputFor(state,
		filepath.Join(state, "engine.json"), nil))
	if res.CatalogCheck != checkNone {
		t.Fatalf("unlinked: %+v", res)
	}
}

func TestRepointEngineURLFaults(t *testing.T) {
	// A corrupt config: read never overwrites what it cannot read.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	if err := os.WriteFile(cfgPath, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := repointEngineURL(
		cfgPath, "http://127.0.0.1:8000", "", "", 0,
	); err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("corrupt: %v", err)
	}
	// A re-point that would drop every model.
	state2 := t.TempDir()
	cfg2 := filepath.Join(state2, "engine.json")
	mustWrite(t, writeInputFor(state2, cfg2, nil))
	if _, err := repointEngineURL(cfg2,
		"http://127.0.0.1:9001", "", "", 0); err == nil ||
		!strings.Contains(err.Error(), "drop every model") {
		t.Fatalf("drop all: %v", err)
	}
	// The write fails: a read-only directory holding a config whose
	// model carries its own URL, so the re-point keeps it.
	ro := t.TempDir()
	roCfg := filepath.Join(ro, "engine.json")
	mustWrite(t, writeInputFor(ro, roCfg, func(in *writeInput) {
		in.engineURL = "http://127.0.0.1:9001"
	}))
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	if _, err := repointEngineURL(roCfg,
		"http://127.0.0.1:9001", "", "", 0); err == nil ||
		!strings.Contains(err.Error(), "service user") {
		t.Fatalf("read-only: %v", err)
	}
}

func TestReadOrEmptyConfigFault(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(f, []byte("{}"), 0000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f, 0600) })
	if _, err := readOrEmptyConfig(f); err == nil {
		t.Fatal("unreadable engine config read")
	}
	// A missing file reads as empty.
	if cfg, err := readOrEmptyConfig(
		filepath.Join(dir, "absent.json")); err != nil || cfg == nil {
		t.Fatalf("absent: %v %v", cfg, err)
	}
}

func TestSetupCLIFaults(t *testing.T) {
	clearBareEnv(t)
	// The schema verb takes no flags.
	if code, _, errOut := execGuild(t, "setup", "schema",
		"stray"); code != 2 {
		t.Fatalf("schema stray: exit %d (%s)", code, errOut)
	}
	// The probe verb needs a URL.
	if code, _, errOut := execGuild(t, "setup", "probe"); code != 2 {
		t.Fatalf("probe bare: exit %d (%s)", code, errOut)
	}
	// The locate and check verbs are gone (#539): the tree carries
	// no such command.
	if code, _, _ := execGuild(t, "setup", "locate"); code == 0 {
		t.Fatal("setup locate still answers")
	}
	if code, _, _ := execGuild(t, "setup", "check"); code == 0 {
		t.Fatal("setup check still answers")
	}
}

// The container tools: PATH holds no docker and no podman.
func TestContainerToolsAbsent(t *testing.T) {
	t.Setenv("PATH", "")
	_, err := runningContainerMounts()
	if err == nil || !strings.Contains(err.Error(),
		"neither docker nor podman") {
		t.Fatalf("no tools: %v", err)
	}
}

// fakeToolDir writes a docker shell script answering a fixed ps
// and inspect, and a podman that always fails ps.
func fakeToolDir(
	t *testing.T, psOut string, psFails bool,
	inspectOut string, inspectFails bool,
) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in\nps)\n"
	if psFails {
		script += "  echo ps-failed >&2\n  exit 1\n"
	} else {
		script += "  printf '%s' " + shQuote(psOut) + "\n"
	}
	script += "  ;;\ninspect)\n"
	if inspectFails {
		script += "  echo inspect-failed >&2\n  exit 1\n"
	} else {
		script += "  printf '%s' " + shQuote(inspectOut) + "\n"
	}
	script += "  ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"),
		[]byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

const inspectBindMounts = `[{"Name":"/c1","Mounts":[
  {"Type":"volume","Source":"vol","Destination":"/data"},
  {"Type":"bind","Source":"/host/models","Destination":"/models"}]}]`

func TestContainerToolFakes(t *testing.T) {
	// No containers running: nil mounts, no error.
	t.Setenv("PATH", fakeToolDir(t, "", false, "", false))
	mounts, err := runningContainerMounts()
	if err != nil || mounts != nil {
		t.Fatalf("no containers: %v %v", mounts, err)
	}
	// The ps call fails and no other tool is present: the joined
	// failure names it.
	t.Setenv("PATH", fakeToolDir(t, "", true, "", false))
	_, err = runningContainerMounts()
	if err == nil || !strings.Contains(err.Error(), "docker ps") {
		t.Fatalf("ps failure: %v", err)
	}
	// The inspect call fails.
	t.Setenv("PATH", fakeToolDir(t, "abc123\n", false, "", true))
	_, err = runningContainerMounts()
	if err == nil || !strings.Contains(err.Error(), "inspect") {
		t.Fatalf("inspect failure: %v", err)
	}
	// The inspect output is not JSON.
	t.Setenv("PATH", fakeToolDir(t, "abc123\n", false,
		"not json", false))
	_, err = runningContainerMounts()
	if err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("garbage inspect: %v", err)
	}
	// Both mounts parse; only the bind one translates.
	t.Setenv("PATH", fakeToolDir(t, "abc123\n", false,
		inspectBindMounts, false))
	mounts, err = runningContainerMounts()
	if err != nil || len(mounts) != 2 {
		t.Fatalf("mount parse: %+v %v", mounts, err)
	}
}

func TestTranslateEnginePathViaFakeTool(t *testing.T) {
	t.Setenv("PATH", fakeToolDir(t, "abc123\n", false,
		inspectBindMounts, false))
	host, name, ok := translateEnginePath("/models/mock-8b-q4")
	if !ok || host != "/host/models/mock-8b-q4" || name != "c1" {
		t.Fatalf("translate: %q %q %v", host, name, ok)
	}
	// A path no mount covers.
	if _, _, ok := translateEnginePath("/nowhere/x"); ok {
		t.Fatal("uncovered path translated")
	}
}

// The probe's non-JSON answer and the host-path note's arms.
func TestProbeFaults(t *testing.T) {
	// The engine's model list is not JSON.
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not json"))
		}))
	t.Cleanup(srv.Close)
	if _, _, _, err := probeWithDiscovery(srv.URL, ""); err == nil ||
		!strings.Contains(err.Error(), "not JSON") {
		t.Fatalf("garbage models: %v", err)
	}
	// The engine serves no models.
	srv2 := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
	t.Cleanup(srv2.Close)
	if _, _, _, err := probeWithDiscovery(srv2.URL, ""); err == nil ||
		!strings.Contains(err.Error(), "no models") {
		t.Fatalf("no models: %v", err)
	}
	// The probe's path hint translates through a container mount.
	clearBareEnv(t)
	t.Setenv("PATH", fakeToolDir(t, "abc123\n", false,
		inspectBindMounts, false))
	srv3 := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/props") {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(
				`{"data":[{"id":"/models/mock-8b-q4"}]}`))
		}))
	t.Cleanup(srv3.Close)
	code, out, errOut := execGuild(t, "setup", "probe",
		"--engine-url", srv3.URL)
	if code != 0 {
		t.Fatalf("probe: exit %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, "path_hint_host") ||
		!strings.Contains(out, "/host/models/mock-8b-q4") {
		t.Fatalf("host hint: %q", out)
	}
}

// The engine config's validation chain, one bad document per arm.
func TestEngineConfigValidationFaults(t *testing.T) {
	good := func() engineFile {
		return engineFile{
			Identity: "llama.cpp b0",
			URL:      "http://127.0.0.1:8000",
			Models: []engine.ModelSpec{{
				ID: "m", Quant: "q4_0", Context: 8, Params: 14,
			}},
		}
	}
	check := func(f engineFile, want string) {
		t.Helper()
		b, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "engine.json")
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = loadEngineConfig(path)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q: %v", want, err)
		}
	}
	// A corrupt file.
	path := filepath.Join(t.TempDir(), "engine.json")
	if err := os.WriteFile(path, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEngineConfig(path); err == nil ||
		!strings.Contains(err.Error(), "parse") {
		t.Fatalf("corrupt: %v", err)
	}
	// A URL that names no host.
	f := good()
	f.URL = "http://"
	check(f, "names no host")
	// A model without an id.
	f = good()
	f.Models[0].ID = ""
	check(f, "without an id")
	// A duplicate model id.
	f = good()
	f.Models = append(f.Models, f.Models[0])
	check(f, "duplicate model")
	// No URL anywhere.
	f = good()
	f.URL = ""
	f.Models[0].URL = ""
	check(f, "no url")
	// The hash lane's leftovers refuse with the fix named (#539).
	f = good()
	f.Models[0].Container = "gguf"
	check(f, "no longer hashes")
	f = good()
	f.Models[0].Path = "/w"
	check(f, "no longer hashes")
	f = good()
	f.Models[0].File = "x.gguf"
	check(f, "no longer hashes")
	// A negative context.
	f = good()
	f.Models[0].Context = -1
	check(f, "negative context")
	// A negative params.
	f = good()
	f.Models[0].Params = -1
	check(f, "negative params")
	// A negative pause drain.
	f = good()
	f.PauseDrainS = -1
	check(f, "pause_drain_s")
	// A pause drain past the reply budget.
	f = good()
	f.PauseDrainS = float64(maxPauseDrainS + 1)
	check(f, "at most")
	// A command-based config.
	f = good()
	f.Command = []string{"x"}
	check(f, "command is refused")
	// A declared gpu that names nothing.
	f = good()
	f.GPU = &gpuOverride{}
	check(f, "names no name")
	// A gpu with a bad memory model.
	f = good()
	f.GPU = &gpuOverride{
		Name: "g", Backend: "vulkan", MemoryModel: "shared",
	}
	check(f, "memory_model")
}

// The catalog gate: a refused signature, a failed persist, and the
// proposer's poke.
func TestCatalogGateFaults(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	pubPath := filepath.Join(state, "catalog.pub")
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pubPath, pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0644); err != nil {
		t.Fatal(err)
	}
	store, err := verify.New(verify.Config{
		KeyPath: pubPath,
		Log:     discardLog(),
	})
	if err != nil {
		t.Fatal(err)
	}
	proposer := propose.New(propose.Config{})
	// A signature the pinned key refuses.
	gate := catalogGateOf(store, &proposer, state)
	if err := gate(1, protocol.Catalog{}, "bad-sig"); err == nil {
		t.Fatal("bad signature accepted")
	}
	// A good signature whose persist fails: the acceptance stands.
	sum := sha256.Sum256([]byte("weights for mock-8b-q4"))
	entry := protocol.ModelEntry{
		ID: "mock-8b-q4", Quant: "q4_k_m", Context: 32768,
		TierMin: "t3",
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: hex.EncodeToString(sum[:]),
				Bytes:  8,
			}},
		}},
	}
	signed, serr := catalog.Sign(
		catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}},
		priv)
	if serr != nil {
		t.Fatal(serr)
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	gate = catalogGateOf(store, &proposer, ro)
	if err := gate(signed.Version, signed.Catalog,
		signed.Signature); err != nil {
		t.Fatalf("gate with a failed persist: %v", err)
	}
}
