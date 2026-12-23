package main

// The write verb's tests and the accepted catalog file's (#148):
// fresh config, prefill from the accepted entry, the comparison's
// three verdicts (matched, warned, refused), the boot-path
// validation, and the persistence the verbs read back.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/protocol"
)

// ggufEntry builds a catalog entry with a gguf artifact set whose
// single file matches the weights ggufDir makes.
func ggufEntry(id, dir, file string, n int64) protocol.ModelEntry {
	return protocol.ModelEntry{
		ID:      id,
		Quant:   "q4_k_m",
		Context: 32768,
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name:  file + ".gguf",
				Bytes: n,
			}},
		}},
	}
}

// persistEntry writes a persisted catalog holding entries into the
// state dir — the "once linked" fixture.
func persistEntry(t *testing.T, dir string, entries ...protocol.ModelEntry) {
	t.Helper()
	pc := &persistedCatalog{
		CatalogVersion: 7,
		Signature:      "ed25519:test",
		Catalog:        protocol.Catalog{Models: entries},
	}
	err := persistCatalog(dir, pc.CatalogVersion, pc.Catalog, pc.Signature)
	if err != nil {
		t.Fatal(err)
	}
}

func writeInto(t *testing.T, in writeInput) (*setupWriteResult, error) {
	t.Helper()
	return writeConfig(in)
}

// mustWrite runs writeConfig and refuses a failure.
func mustWrite(t *testing.T, in writeInput) *setupWriteResult {
	t.Helper()
	res, err := writeConfig(in)
	if err != nil {
		t.Fatalf("writeConfig: %v", err)
	}
	return res
}

func writeInputFor(
	state, enginePath string,
	overrides func(*writeInput),
) writeInput {
	in := writeInput{
		id:         "mock-8b-q4",
		container:  "gguf",
		path:       "",
		quant:      "q4_k_m",
		context:    32768,
		engineURL:  "http://127.0.0.1:8000",
		identity:   "llama.cpp b6322",
		state:      state,
		enginePath: enginePath,
	}
	if overrides != nil {
		overrides(&in)
	}
	return in
}

// bootCheck loads the written config the way the daemon's boot
// would — the proof "exit 0 means the daemon will boot this".
func bootCheck(t *testing.T, path string) engineFile {
	t.Helper()
	cfg, err := loadEngineConfig(path, "")
	if err != nil {
		t.Fatalf("the written config does not boot: %v", err)
	}
	return cfg
}

func TestSetupWriteFreshConfigBoots(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if !res.HashLane || res.CatalogCheck != checkNone {
		t.Fatalf("result: %+v", res)
	}
	cfg := bootCheck(t, cfgPath)
	if len(cfg.Models) != 1 || cfg.Models[0].Quant != "q4_k_m" {
		t.Fatalf("models: %+v", cfg.Models)
	}
	if cfg.Identity != "llama.cpp b6322" || cfg.URL == "" {
		t.Fatalf("identity/url: %+v", cfg)
	}
	// The write is atomic and complete: a second run is a no-op
	// shape-wise (the same facts, re-merged). The only note is the
	// standing "not linked" one — no divergence appeared.
	res2 := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	for _, w := range res2.Warnings {
		if strings.Contains(w, "changed") || strings.Contains(w, "diverge") {
			t.Fatalf("a no-op write warned: %+v", res2.Warnings)
		}
	}
}

func TestSetupWriteRefusesMissingServingFacts(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	// The silent-skip failure mode: a lane without quant/context is
	// skipped by the proposal lane in silence — write refuses.
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.quant = ""
		in.context = 0
	}))
	if err == nil || !strings.Contains(err.Error(), "quant and context") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesHalfHashLane(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = ""
	}))
	if err == nil || !strings.Contains(err.Error(), "trust floor") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesDeclaredRung(t *testing.T) {
	// #147's byte floor: the config produces the hash lane only, so
	// an id-only write refuses at intake with the fix named — the
	// weights must live on this machine.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.container = ""
		in.path = ""
	}))
	if err == nil || !strings.Contains(err.Error(), "hash lane only") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesIdentitylessFreshConfig(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.identity = ""
	}))
	if err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteNeverOverwritesUnreadableConfig(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	if err := os.WriteFile(cfgPath, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := writeInto(t, writeInputFor(state, cfgPath, nil))
	if err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteMatchesAcceptedEntry(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	persistEntry(t, state, ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("result: %+v", res)
	}
	bootCheck(t, cfgPath)
}

func TestSetupWritePrefillsFromAcceptedEntry(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	persistEntry(t, state, ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n))
	// The member names the path only; quant and context arrive
	// from the entry.
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.quant = ""
		in.context = 0
	}))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("result: %+v", res)
	}
	if len(res.Warnings) < 2 {
		t.Fatalf("the prefills went unannounced: %+v", res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.Models[0].Quant != "q4_k_m" || cfg.Models[0].Context != 32768 {
		t.Fatalf("prefilled facts lost: %+v", cfg.Models[0])
	}
}

func TestSetupWriteRefusesBytesDivergence(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n+1)
	persistEntry(t, state, entry)
	// A different size on disk: the hash lane would refuse at serve
	// time, so write refuses now, naming the divergence.
	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "hash lane") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesUnblessedContainer(t *testing.T) {
	// Post-#147 the hash lane hashes the set the entry blesses; a
	// container the entry carries no set for never serves, and the
	// refusal names the formats the entry does bless.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", dir, "mock-8b-q4", 1)
	entry.Artifacts[0].Format = "rad"
	persistEntry(t, state, entry)
	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "blesses: rad") {
		t.Fatalf("err: %v", err)
	}
	// An entry with no sets at all is unservable under the byte
	// floor — the same refusal, differently worded.
	entry.Artifacts = nil
	persistEntry(t, state, entry)
	_, err = writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "no artifact sets") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesMultiFormatEntryWithoutContainer(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n)
	entry.Artifacts = append(entry.Artifacts, protocol.ArtifactSet{
		Format: "rad",
		Files: []protocol.ModelFile{{
			Name: "mock-8b-q4.rad", Bytes: n,
		}},
	})
	persistEntry(t, state, entry)
	// The member names a container the entry does not bless (the
	// entry carries gguf and rad; the write claims safetensors):
	// the refusal names every format the entry does bless.
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.container = "safetensors"
		in.quant = "q4_k_m"
		in.context = 32768
	}))
	if err == nil || !strings.Contains(err.Error(), "blesses: gguf, rad") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteUncatalogedIdNotesTheProposalLane(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "other-model")
	persistEntry(t, state, ggufEntry("mock-8b-q4", dir, "mock-8b-q4", 1))
	in := writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.id = "other-model"
		in.quant = "q4_k_m"
	})
	res := mustWrite(t, in)
	if res.CatalogCheck != checkNone {
		t.Fatalf("result: %+v", res)
	}
	linked := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "proposal lane will draft it") {
			linked = true
		}
	}
	if !linked {
		t.Fatalf("no proposal-lane note: %+v", res.Warnings)
	}
}

func TestSetupWriteUnlinkedSkipsComparison(t *testing.T) {
	// No catalog.json in the state dir: never linked, the verbs say
	// so instead of pretending the entry matched.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if res.CatalogCheck != checkNone {
		t.Fatalf("result: %+v", res)
	}
	said := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "not linked yet") {
			said = true
		}
	}
	if !said {
		t.Fatalf("warnings: %+v", res.Warnings)
	}
}

func TestSetupWriteCLIShape(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	out := captureStdout(t, func() {
		code := runSetupWrite([]string{
			"--id", "mock-8b-q4",
			"--container", "gguf",
			"--path", dir,
			"--quant", "q4_k_m",
			"--context", "32768",
			"--engine-url", "http://127.0.0.1:8000",
			"--engine-identity", "llama.cpp b6322",
			"--state", state,
			"--engine", cfgPath,
		})
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	})
	var res setupWriteResult
	decodeInto(t, out, &res)
	if res.Written != cfgPath || !res.HashLane {
		t.Fatalf("answer: %+v", res)
	}
	bootCheck(t, cfgPath)
}

// ------------------------------------------------------- catalog file

func TestPersistedCatalogRoundTrip(t *testing.T) {
	state := t.TempDir()
	dir, n := ggufDir(t, "m")
	entry := ggufEntry("m", dir, "m", n)
	persistEntry(t, state, entry)
	pc, ok, err := readPersistedCatalog(state)
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if pc.CatalogVersion != 7 || len(pc.Catalog.Models) != 1 {
		t.Fatalf("snapshot: %+v", pc)
	}
	if _, ok := pc.entryByID("m"); !ok {
		t.Fatal("entryByID lost the model")
	}
	if _, ok := artifactSet(pc.Catalog.Models[0], "gguf"); !ok {
		t.Fatal("artifactSet lost the set")
	}
}

func TestPersistedCatalogMissingIsNotLinked(t *testing.T) {
	state := t.TempDir()
	_, ok, err := readPersistedCatalog(state)
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v — a missing file is 'not linked'", ok, err)
	}
	// Manual dev mode: no state dir at all behaves the same.
	_, ok, err = readPersistedCatalog("")
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestPersistedCatalogCorruptIsAnError(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(state, catalogFileName),
		[]byte("{truncated"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPersistedCatalog(state); err == nil {
		t.Fatal("a corrupt snapshot read as 'not linked'")
	}
}

func TestPersistCatalogSkipsEmptyStateDir(t *testing.T) {
	// Manual dev mode persists nothing and refuses nothing.
	if err := persistCatalog("", 1, protocol.Catalog{}, "sig"); err != nil {
		t.Fatalf("err: %v", err)
	}
}

// ------------------------------------------------- daemon persistence

func TestCatalogGatePersistsAcceptedSnapshot(t *testing.T) {
	// The wiring test: the same gate the dialer calls writes the
	// file the setup verbs read. The fixture's store is the real
	// verifier with a pinned key, so what lands in the file is what
	// SetCatalog accepted.
	cl := newCatalogLoop(t, "mock-8b-q4")
	state := t.TempDir()
	var proposer *propose.Proposer
	gate := catalogGateOf(cl.Store, &proposer, state)
	signed := cl.Hub.(staticHubCatalog).signed
	if err := gate(signed.Version, signed.Catalog, signed.Signature); err != nil {
		t.Fatalf("gate: %v", err)
	}
	pc, ok, err := readPersistedCatalog(state)
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if pc.CatalogVersion != signed.Version ||
		pc.Signature != signed.Signature {
		t.Fatalf("snapshot: %+v", pc)
	}
	if len(pc.Catalog.Models) != 1 || pc.Catalog.Models[0].ID != "mock-8b-q4" {
		t.Fatalf("models: %+v", pc.Catalog.Models)
	}
}

func TestCatalogGateWithoutStateDirPersistsNothing(t *testing.T) {
	cl := newCatalogLoop(t, "mock-8b-q4")
	var proposer *propose.Proposer
	gate := catalogGateOf(cl.Store, &proposer, "")
	signed := cl.Hub.(staticHubCatalog).signed
	if err := gate(signed.Version, signed.Catalog, signed.Signature); err != nil {
		t.Fatalf("gate: %v", err)
	}
	// Nothing to assert beyond the absence of a crash: there is no
	// path to check. The verbs read "not linked" here.
}

func TestSetupWriteContextIsExactMatchBothDirections(t *testing.T) {
	// #147 decided: context is exact match at every rung — the
	// entry's number is the routing contract the relay's token
	// bands derive from. Intake refuses both directions, citing the
	// entry's number or the founder's door.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n)
	entry.Context = 32768
	persistEntry(t, state, entry)
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.context = 8192
	}))
	if err == nil || !strings.Contains(err.Error(), "exact at every rung") {
		t.Fatalf("narrower window: %v", err)
	}
	_, err = writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.context = 65536
	}))
	if err == nil || !strings.Contains(err.Error(), "exact at every rung") {
		t.Fatalf("wider window: %v", err)
	}
	// The entry's own number writes clean.
	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.context = 32768
	}))
}

func TestSetupWriteQuantWordDivergenceWarnsAtHashRung(t *testing.T) {
	// #147: at the hash rung the bytes arbitrate; a stale entry
	// word does not un-serve verified weights. Layout matching
	// (names + sizes), a quant divergence warns — it does not
	// refuse what serve time serves.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n)
	entry.Quant = "q8_0"
	persistEntry(t, state, entry)
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("a stale entry word refused the write: %+v", res)
	}
	named := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "bytes arbitrate") {
			named = true
		}
	}
	if !named {
		t.Fatalf("the divergence went unannounced: %+v", res.Warnings)
	}
}

func TestSetupWriteIgnoresStrayFilesBesideTheSet(t *testing.T) {
	// The hash lane hashes the signed entry's files, nothing else
	// (verify.go's verifyContainer). Intake mirrors that: a stray
	// second gguf in the directory is a proposal-lane ambiguity,
	// never a serve-time failure, so it must not refuse the write.
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	stray := filepath.Join(dir, "stray.gguf")
	if err := os.WriteFile(stray, []byte("unrelated"), 0o644); err != nil {
		t.Fatal(err)
	}
	persistEntry(t, state, ggufEntry("mock-8b-q4", dir, "mock-8b-q4", n))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("a stray file refused the write: %+v", res)
	}
	// The failure the lane would actually raise — a named file
	// missing or resized — still refuses.
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(
		filepath.Join(dir, "mock-8b-q4.gguf"), n-1,
	); err != nil {
		t.Fatal(err)
	}
	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "hash lane") {
		t.Fatalf("a resized weight wrote clean: %v", err)
	}
}

func TestSetupWriteRefusesNegativeContextFlag(t *testing.T) {
	// A negative context cannot exist; the flag is refused, not
	// silently dropped (the same rule checkLanes applies to the
	// config at boot).
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.context = -1
	}))
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("err: %v", err)
	}
}

// TestRepointEngineURL pins the no-model re-point (#242): a new
// --engine-url over a kept config changes the URL, keeps the
// models, and passes the boot validators — the changed-engines
// advice JOINING.md gives.
func TestRepointNoModel(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://old:8000",
  "models": [
    {"id": "m1", "container": "gguf", "path": "/w", "quant": "q4", "context": 8}
  ]
}`), 0o644)
	note, err := repointEngineURL(cfgPath, "http://new:9000")
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if !strings.Contains(note, "engine url changed") {
		t.Fatalf("the re-point's change note = %q", note)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read the re-pointed config: %v", err)
	}
	var cfg struct {
		URL      string `json:"url"`
		Identity string `json:"identity"`
		Models   []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("parse the re-pointed config: %v", err)
	}
	if cfg.URL != "http://new:9000" {
		t.Fatalf("url = %s", cfg.URL)
	}
	if cfg.Identity != "eng" {
		t.Fatalf("identity = %q, want the kept eng", cfg.Identity)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].ID != "m1" {
		t.Fatalf("models = %+v", cfg.Models)
	}
}
