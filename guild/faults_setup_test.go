package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/tripwire"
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
	dir, n := ggufDir(t, "mock-8b-q4")
	state := t.TempDir()
	code, out, errOut := execGuild(t, "setup", "write",
		"--id", "mock-8b-q4", "--container", "gguf",
		"--path", dir, "--quant", "q4_k_m", "--context", "32768",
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
		"--id", "mock-8b-q4", "--container", "gguf",
		"--path", dir, "--quant", "q4_k_m", "--context", "32768",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "llama.cpp b6322",
		"--engine", filepath.Join(ro, "engine.json"))
	if code != 1 || !strings.Contains(out, "error") {
		t.Fatalf("unwritable engine: exit %d out %q err %q",
			code, out, errOut)
	}
	_ = n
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
	dir, _ := ggufDir(t, "mock-8b-q4")
	_, err = writeConfig(writeInputFor(ro,
		filepath.Join(ro, "engine.json"),
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "service user") {
		t.Fatalf("read-only dir: %v", err)
	}
	// An unlinked write: no accepted catalog to compare against.
	state = t.TempDir()
	res := mustWrite(t, writeInputFor(state,
		filepath.Join(state, "engine.json"),
		func(in *writeInput) { in.path = dir }))
	if res.CatalogCheck != checkNone {
		t.Fatalf("unlinked: %+v", res)
	}
}

// The container prefilled from a sole artifact set: the write
// without --container against a one-set entry.
func TestSetupWritePrefillsContainer(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", n))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.path = dir
			in.container = ""
		}))
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "container prefilled") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no container prefill note: %+v", res.Warnings)
	}
}

func TestSoleArtifactSetArms(t *testing.T) {
	one := protocol.ModelEntry{Artifacts: []protocol.ArtifactSet{{
		Format: "gguf",
	}}}
	if set, ok := soleArtifactSet(one); !ok || set.Format != "gguf" {
		t.Fatalf("one set: %v %v", set, ok)
	}
	two := protocol.ModelEntry{Artifacts: []protocol.ArtifactSet{
		{Format: "gguf"}, {Format: "rad"},
	}}
	if _, ok := soleArtifactSet(two); ok {
		t.Fatal("two sets answered as one")
	}
}

func TestRepointEngineURLFaults(t *testing.T) {
	// A corrupt config: read never overwrites what it cannot read.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	if err := os.WriteFile(cfgPath, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := repointEngineURL(cfgPath, "http://127.0.0.1:8000"); err ==
		nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("corrupt: %v", err)
	}
	// A re-point that would drop every model.
	state2 := t.TempDir()
	cfg2 := filepath.Join(state2, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state2, cfg2,
		func(in *writeInput) { in.path = dir }))
	if _, err := repointEngineURL(cfg2,
		"http://127.0.0.1:9001"); err == nil ||
		!strings.Contains(err.Error(), "drop every model") {
		t.Fatalf("drop all: %v", err)
	}
	// The write fails: a read-only directory holding a config whose
	// model carries its own URL, so the re-point keeps it.
	ro := t.TempDir()
	roCfg := filepath.Join(ro, "engine.json")
	mustWrite(t, writeInputFor(ro, roCfg,
		func(in *writeInput) {
			in.path = dir
			in.engineURL = "http://127.0.0.1:9001"
		}))
	if err := os.Chmod(ro, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0700) })
	if _, err := repointEngineURL(roCfg,
		"http://127.0.0.1:9001"); err == nil ||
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

// The compare's file arms: a bad shard name and a missing file.
func TestCompareEntryFileFaults(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")

	bad := ggufEntry("mock-8b-q4", "mock-8b-q4", n)
	bad.Artifacts[0].Files[0].Name = "../evil.gguf"
	persistEntry(t, state, bad)
	_, err := writeConfig(writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "entry file") {
		t.Fatalf("bad shard name: %v", err)
	}
	// The entry names a file the directory does not hold.
	missing := ggufEntry("mock-8b-q4", "mock-8b-q4", n)
	missing.Artifacts[0].Files[0].Name = "elsewhere.gguf"
	persistEntry(t, state, missing)
	_, err = writeConfig(writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "does not hold it") {
		t.Fatalf("missing file: %v", err)
	}
}

func TestSetupLocateCLIFaults(t *testing.T) {
	clearBareEnv(t)
	// Neither --id nor --path.
	if code, _, errOut := execGuild(t, "setup", "locate"); code != 2 {
		t.Fatalf("bare locate: exit %d (%s)", code, errOut)
	}
	// A --path that holds no set.
	if code, _, errOut := execGuild(t, "setup", "locate",
		"--path", t.TempDir()); code != 1 {
		t.Fatalf("empty path: exit %d (%s)", code, errOut)
	}
	// setup check without --container.
	if code, _, errOut := execGuild(t, "setup", "check",
		"--path", t.TempDir()); code != 2 {
		t.Fatalf("check without container: exit %d (%s)", code, errOut)
	}
	// setup check's error print: an empty directory holds no set.
	dir := t.TempDir()
	code, out, errOut := execGuild(t, "setup", "check",
		"--container", "gguf", "--path", dir)
	if code != 1 || !strings.Contains(out, "no gguf file") {
		t.Fatalf("no set: exit %d out %q err %q", code, out, errOut)
	}
	// The schema verb takes no flags.
	if code, _, errOut := execGuild(t, "setup", "schema",
		"stray"); code != 2 {
		t.Fatalf("schema stray: exit %d (%s)", code, errOut)
	}
	// The probe verb needs a URL.
	if code, _, errOut := execGuild(t, "setup", "probe"); code != 2 {
		t.Fatalf("probe bare: exit %d (%s)", code, errOut)
	}
}

func TestCheckSetFaults(t *testing.T) {
	// A set whose named file is a broken symlink: the set must
	// measure whole.
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "missing.gguf"),
		filepath.Join(dir, "a.gguf")); err != nil {
		t.Fatal(err)
	}
	_, err := checkSet("gguf", dir, "")
	if err == nil || !strings.Contains(err.Error(), "measure whole") {
		t.Fatalf("broken symlink: %v", err)
	}
	// The snapshots directory cannot be read.
	root := t.TempDir()
	snapRoot := filepath.Join(root, "snapshots")
	if err := os.MkdirAll(snapRoot, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(snapRoot, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(snapRoot, 0755) })
	_, err = checkSet("gguf", root, "")
	if err == nil || !strings.Contains(err.Error(), "read") {
		t.Fatalf("unreadable snapshots: %v", err)
	}
	// A non-directory entry among the revisions: skipped.
	root = t.TempDir()
	snap := filepath.Join(root, "snapshots")
	if err := os.MkdirAll(snap, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap, "README"),
		[]byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	rev := filepath.Join(snap, "rev1")
	if err := os.MkdirAll(rev, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rev, "a.gguf"),
		[]byte("w"), 0644); err != nil {
		t.Fatal(err)
	}
	res, err := checkSet("gguf", root, "")
	if err != nil || res == nil || res.Total != 1 {
		t.Fatalf("non-dir rev: %v %v", res, err)
	}
}

// detectAll resets a set that names a file the directory no longer
// holds.
func TestDetectAllBrokenSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "missing.gguf"),
		filepath.Join(dir, "a.gguf")); err != nil {
		t.Fatal(err)
	}
	if sets := detectAll(dir); len(sets) != 0 {
		t.Fatalf("broken symlink detected: %+v", sets)
	}
}

func TestIDMatchesUnreadableDir(t *testing.T) {
	dir := t.TempDir()
	inner := filepath.Join(dir, "sub")
	if err := os.MkdirAll(inner, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(inner, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(inner, 0755) })
	if idMatches(inner, "x") {
		t.Fatal("unreadable dir matched")
	}
}

func TestLocateRootsNoHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("HF_HOME", "")
	roots := locateRoots()
	if len(roots) < 2 {
		t.Fatalf("rootless: %v", roots)
	}
	for _, r := range roots {
		if strings.Contains(r, ".local") || strings.Contains(r, ".cache") {
			t.Fatalf("home root without a home: %v", r)
		}
	}
}

func TestScanRootsDuplicateAndTruncation(t *testing.T) {
	// A duplicate root is walked once: the sandbox glob and the
	// home root name the same directory, and the scan counts it
	// one time.
	sandbox := t.TempDir()
	shared := filepath.Join(sandbox, "x", "models")
	if err := os.MkdirAll(shared, 0755); err != nil {
		t.Fatal(err)
	}
	oldGlob := libModelsGlob
	libModelsGlob = filepath.Join(sandbox, "*", "models")
	t.Cleanup(func() { libModelsGlob = oldGlob })
	t.Setenv("HOME", filepath.Join(sandbox, "x"))
	t.Setenv("HF_HOME", "")
	dirs, roots, _ := scanRoots()
	if roots < 1 {
		t.Fatalf("scan: %d %v", roots, dirs)
	}
	// The shared root appears once even though two candidates
	// name it — the walk deduplicates by path.
	count := 0
	for _, d := range dirs {
		if d == shared {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("shared root walked %d times: %v", count, dirs)
	}
	// The walk truncates past the dirs bound and skips an
	// unreadable dir and a too-deep chain.
	home := t.TempDir()
	models := filepath.Join(home, "models")
	if err := os.MkdirAll(models, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2500; i++ {
		if err := os.Mkdir(
			filepath.Join(models, fmt.Sprintf("d%04d", i)), 0755); err != nil {
			t.Fatal(err)
		}
	}
	locked := filepath.Join(models, "locked")
	if err := os.Mkdir(locked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0755) })
	deep := models
	for i := 0; i < 10; i++ {
		deep = filepath.Join(deep, "down")
		if err := os.Mkdir(deep, 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HF_HOME", "")
	dirs, _, truncated := scanRoots()
	if !truncated {
		t.Fatal("the 2500-dir root did not report truncation")
	}
	if len(dirs) > maxScanDirs+10 {
		t.Fatalf("dirs past the bound: %d", len(dirs))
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
	if _, _, _, err := probeWithDiscovery(srv.URL); err == nil ||
		!strings.Contains(err.Error(), "not JSON") {
		t.Fatalf("garbage models: %v", err)
	}
	// The engine serves no models.
	srv2 := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"data":[]}`))
		}))
	t.Cleanup(srv2.Close)
	if _, _, _, err := probeWithDiscovery(srv2.URL); err == nil ||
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
				ID: "m", Container: "gguf",
				Path: t.TempDir(), Quant: "q4_0", Context: 8,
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
		_, err = loadEngineConfig(path, "")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q: %v", want, err)
		}
	}
	// A corrupt file.
	path := filepath.Join(t.TempDir(), "engine.json")
	if err := os.WriteFile(path, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEngineConfig(path, ""); err == nil ||
		!strings.Contains(err.Error(), "parse") {
		t.Fatalf("corrupt: %v", err)
	}
	// A URL that names no host.
	f := good()
	f.URL = "http://"
	check(f, "names no host")
	// A remote engine host.
	f = good()
	f.URL = "http://example.com:8000"
	check(f, "not a local address")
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
	// No container.
	f = good()
	f.Models[0].Container = ""
	check(f, "names no container")
	// No path.
	f = good()
	f.Models[0].Path = ""
	check(f, "without a path")
	// A negative context.
	f = good()
	f.Models[0].Context = -1
	check(f, "negative context")
	// A file that is a path.
	f = good()
	f.Models[0].File = "../x.gguf"
	check(f, "not a path")
	// An unknown container.
	f = good()
	f.Models[0].Container = "zip"
	check(f, "containers the catalog blesses")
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
	_, n := ggufDir(t, "mock-8b-q4")
	sum := sha256.Sum256([]byte("weights for mock-8b-q4"))
	entry := protocol.ModelEntry{
		ID: "mock-8b-q4", Quant: "q4_k_m", Context: 32768,
		TierMin: "t3",
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: hex.EncodeToString(sum[:]),
				Bytes:  n,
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

var _ = errors.New
var _ = tripwire.Default
var _ = context.Background
var _ = time.Second

// TestSetupLocateTranslatesEnginePath: the translate branch needs
// a container runtime holding a matching mount — the CI runner has
// neither docker nor podman, and a dev machine's runtime holds no
// matching container. A stand-in on PATH makes the branch
// deterministic on both.
func TestSetupLocateTranslatesEnginePath(t *testing.T) {
	host := t.TempDir()
	// A gguf in the host directory: the translated path has a
	// candidate to show.
	if err := os.WriteFile(
		filepath.Join(host, "m.gguf"), []byte("weights"), 0644,
	); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	mounts := filepath.Join(bin, "mounts.json")
	body := `[{"Name":"/lanegate","Mounts":[{"Type":"bind",` +
		`"Source":"` + host + `","Destination":"/models"}]}]`
	if err := os.WriteFile(mounts, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$1\" = \"ps\" ]; then echo fake1; " +
		"else cat '" + mounts + "'; fi\n"
	if err := os.WriteFile(
		filepath.Join(bin, "docker"), []byte(script), 0755,
	); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	code, out, errOut := execGuild(
		t, "setup", "locate", "--path", "/models",
	)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var res setupLocateResult
	decodeInto(t, out, &res)
	if res.TranslatedFrom != "/models" {
		t.Fatalf("translated from %q", res.TranslatedFrom)
	}
	if !strings.Contains(errOut, "lanegate") {
		t.Fatalf("note: %q", errOut)
	}
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
}
