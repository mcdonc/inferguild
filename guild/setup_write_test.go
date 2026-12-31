package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/propose"
	"github.com/mcdonc/inferguild/protocol"
)

func ggufEntry(id, file string, n int64) protocol.ModelEntry {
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

func bootCheck(t *testing.T, path string) engineFile {
	t.Helper()
	cfg, err := loadEngineConfig(path)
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

	res2 := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	for _, w := range res2.Warnings {
		if strings.Contains(w, "changed") || strings.Contains(w, "diverge") {
			t.Fatalf("a no-op write warned: %+v", res2.Warnings)
		}
	}
}

// TestSetupWriteDifferentURLIsTheModelsOwn pins #394's map half: a
// run whose engine URL differs from the standing shared URL writes
// that model's own URL. The shared URL stands, so the models
// resolving to it keep their engine — a second attach must not
// re-point them.
func TestSetupWriteDifferentURLIsTheModelsOwn(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.path = dir
			in.id = "mock-14b-q4"
			in.engineURL = "http://127.0.0.1:8001"
		}))
	warned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "model url set") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("the own-url write did not note it: %+v", res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Fatalf("shared url = %s, want the standing one", cfg.URL)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("models: %+v", cfg.Models)
	}
	if cfg.Models[0].ID != "mock-8b-q4" || cfg.Models[0].URL != "" {
		t.Fatalf("the first model left the shared lane: %+v", cfg.Models[0])
	}
	if cfg.Models[1].ID != "mock-14b-q4" ||
		cfg.Models[1].URL != "http://127.0.0.1:8001" {
		t.Fatalf("the second model missed its own url: %+v", cfg.Models[1])
	}
}

func TestSetupWriteReattachMovesTheModelsOwnURL(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.path = dir
			in.engineURL = "http://127.0.0.1:8001"
		}))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.path = dir
			in.engineURL = "http://127.0.0.1:8002"
		}))
	warned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "model url changed") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("the moved url did not warn: %+v", res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Fatalf("shared url = %s", cfg.URL)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].URL != "http://127.0.0.1:8002" {
		t.Fatalf("models: %+v", cfg.Models)
	}
}

func TestSetupWriteReattachAtSharedClearsOwnURL(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) {
			in.path = dir
			in.engineURL = "http://127.0.0.1:8001"
		}))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	noted := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "model url cleared") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("the reclaim did not note it: %+v", res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Fatalf("shared url = %s", cfg.URL)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].URL != "" {
		t.Fatalf("the shared lane did not reclaim the model: %+v",
			cfg.Models)
	}
}

func TestSetupWriteRefusesMissingServingFacts(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")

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
	t.Run("a container without a path", func(t *testing.T) {
		state := t.TempDir()
		cfgPath := filepath.Join(state, "engine.json")
		// The default intake: container named, path left out.
		_, err := writeInto(t, writeInputFor(state, cfgPath, nil))
		if err == nil ||
			!strings.Contains(err.Error(), "trust floor") ||
			!strings.Contains(err.Error(),
				"not a container without a path") {
			t.Fatalf("err: %v", err)
		}
	})
	t.Run("a path without a container", func(t *testing.T) {
		state := t.TempDir()
		cfgPath := filepath.Join(state, "engine.json")
		_, err := writeInto(t, writeInputFor(state, cfgPath,
			func(in *writeInput) {
				in.container = ""
				in.path = "/w/weights"
			}))
		if err == nil ||
			!strings.Contains(err.Error(), "trust floor") ||
			!strings.Contains(err.Error(),
				"not a path without a container") {
			t.Fatalf("err: %v", err)
		}
	})
}

func TestSetupWriteRefusesAmbiguousContainerDir(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir := t.TempDir()
	for _, name := range []string{"old.gguf", "new.gguf"} {
		if err := os.WriteFile(
			filepath.Join(dir, name), []byte("weights"), 0o644,
		); err != nil {
			t.Fatal(err)
		}
	}
	_, err := writeInto(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.measure = true
	}))
	if err == nil || !strings.Contains(err.Error(), "--file") {
		t.Fatalf("err: %v", err)
	}
	res := mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.file = "new.gguf"
		in.measure = true
	}))
	if res.HashLane != true {
		t.Fatalf("named-file write lost the hash lane: %+v", res)
	}
	if cfg := bootCheck(t, cfgPath); cfg.Models[0].File != "new.gguf" {
		t.Fatalf("written file fact: %+v", cfg.Models[0])
	}
}

func TestCompareSetArbitratesFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "model.gguf"), []byte("weights"), 0o644,
	); err != nil {
		t.Fatal(err)
	}
	set := protocol.ArtifactSet{Format: "gguf", Files: []protocol.ModelFile{
		{Name: "model.gguf", Bytes: 7},
	}}
	if err := compareSet(set, engine.ModelSpec{
		Path: dir, File: "other.gguf",
	}); err == nil || !strings.Contains(err.Error(), "not a file of") {
		t.Fatalf("a file outside the blessed set passed: %v", err)
	}
	if err := compareSet(set, engine.ModelSpec{
		Path: dir, File: "model.gguf",
	}); err != nil {
		t.Fatalf("a blessed file refused: %v", err)
	}
	idxSet := protocol.ArtifactSet{Format: "safetensors",
		Files: []protocol.ModelFile{
			{Name: "model.safetensors.index.json", Bytes: 1},
			{Name: "model-00001-of-00001.safetensors", Bytes: 1},
		}}
	if err := compareSet(idxSet, engine.ModelSpec{
		Path: dir, File: "model-00001-of-00001.safetensors",
	}); err == nil || !strings.Contains(err.Error(), "index set") {
		t.Fatalf("--file on an index set passed: %v", err)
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
	persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", n))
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
	persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", n))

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
	entry := ggufEntry("mock-8b-q4", "mock-8b-q4", n+1)
	persistEntry(t, state, entry)

	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "hash lane") {
		t.Fatalf("err: %v", err)
	}
}

func TestSetupWriteRefusesUnblessedContainer(t *testing.T) {

	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, _ := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", "mock-8b-q4", 1)
	entry.Artifacts[0].Format = "rad"
	persistEntry(t, state, entry)
	_, err := writeInto(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if err == nil || !strings.Contains(err.Error(), "blesses: rad") {
		t.Fatalf("err: %v", err)
	}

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
	entry := ggufEntry("mock-8b-q4", "mock-8b-q4", n)
	entry.Artifacts = append(entry.Artifacts, protocol.ArtifactSet{
		Format: "rad",
		Files: []protocol.ModelFile{{
			Name: "mock-8b-q4.rad", Bytes: n,
		}},
	})
	persistEntry(t, state, entry)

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
	persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", 1))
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
	code, out, _ := execGuild(t, "setup", "write",
		"--id", "mock-8b-q4",
		"--container", "gguf",
		"--path", dir,
		"--quant", "q4_k_m",
		"--context", "32768",
		"--engine-url", "http://127.0.0.1:8000",
		"--engine-identity", "llama.cpp b6322",
		"--state", state,
		"--engine", cfgPath)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var res setupWriteResult
	decodeInto(t, out, &res)
	if res.Written != cfgPath || !res.HashLane {
		t.Fatalf("answer: %+v", res)
	}
	bootCheck(t, cfgPath)
}

func TestPersistedCatalogRoundTrip(t *testing.T) {
	state := t.TempDir()
	_, n := ggufDir(t, "m")
	entry := ggufEntry("m", "m", n)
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

	if err := persistCatalog("", 1, protocol.Catalog{}, "sig"); err != nil {
		t.Fatalf("err: %v", err)
	}
}

func TestCatalogGatePersistsAcceptedSnapshot(t *testing.T) {

	cl := newCatalogLoop(t)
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
	cl := newCatalogLoop(t)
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

	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", "mock-8b-q4", n)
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

	mustWrite(t, writeInputFor(state, cfgPath, func(in *writeInput) {
		in.path = dir
		in.context = 32768
	}))
}

func TestSetupWriteQuantWordDivergenceWarnsAtHashRung(t *testing.T) {

	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	entry := ggufEntry("mock-8b-q4", "mock-8b-q4", n)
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

	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	dir, n := ggufDir(t, "mock-8b-q4")
	stray := filepath.Join(dir, "stray.gguf")
	if err := os.WriteFile(stray, []byte("unrelated"), 0o644); err != nil {
		t.Fatal(err)
	}
	persistEntry(t, state, ggufEntry("mock-8b-q4", "mock-8b-q4", n))
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	if res.CatalogCheck != checkMatched {
		t.Fatalf("a stray file refused the write: %+v", res)
	}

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

func TestRepointNoModel(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://old:8000",
  "models": [
    {"id": "m1", "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8},
    {"id": "m2", "url": "http://own:8500",
     "container": "gguf", "path": "/w2", "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	note, err := repointEngineURL(cfgPath, "http://new:9000", "", "", 0)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if !strings.Contains(note, "engine url changed") {
		t.Fatalf("the re-point's change note = %q", note)
	}
	if !strings.Contains(note, "left the offer: m1") {
		t.Fatalf("the note does not name the dropped model: %q", note)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read the re-pointed config: %v", err)
	}
	var cfg struct {
		URL      string `json:"url"`
		Identity string `json:"identity"`
		Models   []struct {
			ID  string `json:"id"`
			URL string `json:"url"`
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
	// The old URL's models leave the offer (#394). A model with its
	// own URL was never the shared URL's to move, so it stays.
	if len(cfg.Models) != 1 || cfg.Models[0].ID != "m2" {
		t.Fatalf("models = %+v", cfg.Models)
	}
	if cfg.Models[0].URL != "http://own:8500" {
		t.Fatalf("m2's own url moved: %+v", cfg.Models[0])
	}
}

func TestRepointSameURLIsANoOp(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "m1", "container": "gguf", "path": "/w", "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	note, err := repointEngineURL(cfgPath, "http://127.0.0.1:8000", "", "", 0)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if note != "" {
		t.Fatalf("a no-op re-point noted %q", note)
	}
	cfg, err := loadEngineConfig(cfgPath)
	if err != nil {
		t.Fatalf("the config does not boot: %v", err)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].ID != "m1" {
		t.Fatalf("a no-op re-point dropped models: %+v", cfg.Models)
	}
}

func TestRepointRefusesWhenItWouldDropEverything(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	before := `{"identity": "eng", "url": "http://old:8000", "models": [
    {"id": "m1", "container": "gguf", "path": "/w", "quant": "q4", "context": 8}
  ]}`
	if err := os.WriteFile(cfgPath, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := repointEngineURL(cfgPath, "http://new:9000", "", "", 0)
	if err == nil || !strings.Contains(err.Error(), "--model run each") {
		t.Fatalf("the total drop's refusal = %v", err)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != before {
		t.Fatalf("the refusal rewrote the config:\n%s", b)
	}
}

// TestRepointWithNothingOnTheSharedLaneNotesNoDrop pins the empty
// case: a config whose every model has its own URL drops nothing,
// and the note must not claim models left when none did.
func TestRepointWithNothingOnTheSharedLaneNotesNoDrop(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://old:8000",
  "models": [
    {"id": "m1", "url": "http://127.0.0.1:8501",
     "container": "gguf", "path": "/w", "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	note, err := repointEngineURL(cfgPath, "http://new:9000", "", "", 0)
	if err != nil {
		t.Fatalf("repoint: %v", err)
	}
	if strings.Contains(note, "left the offer") {
		t.Fatalf("the note claims a drop that did not happen: %q", note)
	}
	if !strings.Contains(note, "engine url changed") {
		t.Fatalf("the note lost the change: %q", note)
	}
}

// TestSetupWritePromotingASharedURLNotesTheMove pins the hand-edited
// shape: a config with per-model urls and no shared one. The run's
// URL becomes the shared URL, and a model whose own url it replaces
// is noted.
func TestSetupWritePromotingASharedURLNotesTheMove(t *testing.T) {
	state := t.TempDir()
	cfgPath := filepath.Join(state, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "models": [
    {"id": "mock-8b-q4", "url": "http://127.0.0.1:8501",
     "container": "gguf", "path": "/w", "quant": "q4_k_m", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, _ := ggufDir(t, "mock-8b-q4")
	res := mustWrite(t, writeInputFor(state, cfgPath,
		func(in *writeInput) { in.path = dir }))
	noted := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "model url changed") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("the promotion did not note the move: %+v", res.Warnings)
	}
	cfg := bootCheck(t, cfgPath)
	if cfg.URL != "http://127.0.0.1:8000" {
		t.Fatalf("shared url = %s", cfg.URL)
	}
	if len(cfg.Models) != 1 || cfg.Models[0].URL != "" {
		t.Fatalf("the model kept its own url: %+v", cfg.Models)
	}
}

// removeModelFixture writes a two-model engine config and returns its
// path.
func removeModelFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "m1", "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8},
    {"id": "m2", "container": "gguf", "path": "/w2",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func readModelIDs(t *testing.T, cfgPath string) []string {
	t.Helper()
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		ids = append(ids, m.ID)
	}
	return ids
}

// TestRemoveModelDropsIt: the delist directive's config drop removes
// the model and keeps the rest, and the file still boots.
func TestRemoveModelDropsIt(t *testing.T) {
	cfgPath := removeModelFixture(t)
	dropped, reason, err := removeModelFromEngineConfig(cfgPath, "m1")
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if !dropped || reason != "" {
		t.Fatalf("drop = (%v, %q), want (true, \"\")", dropped, reason)
	}
	ids := readModelIDs(t, cfgPath)
	if len(ids) != 1 || ids[0] != "m2" {
		t.Fatalf("the config holds %v, want [m2]", ids)
	}
	// The remaining config still validates.
	cfg, err := loadEngineConfig(cfgPath)
	if err != nil {
		t.Fatalf("the dropped config no longer loads: %v", err)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("the dropped config holds %d models", len(cfg.Models))
	}
}

// TestRemoveModelAbsentIsANoOp: a model the config never held is not
// an error — the directive found nothing to drop.
func TestRemoveModelAbsentIsANoOp(t *testing.T) {
	cfgPath := removeModelFixture(t)
	dropped, reason, err := removeModelFromEngineConfig(cfgPath, "nope")
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if dropped {
		t.Fatal("a missing model reported as dropped")
	}
	if !strings.Contains(reason, "no such model") {
		t.Fatalf("the reason does not say so: %q", reason)
	}
	if ids := readModelIDs(t, cfgPath); len(ids) != 2 {
		t.Fatalf("the config changed: %v", ids)
	}
}

// TestRemoveModelLastStays: a config's last model is never dropped —
// a zero-model config is a boot refusal, so the config keeps it and
// says why.
func TestRemoveModelLastStays(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "engine.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "identity": "eng",
  "url": "http://127.0.0.1:8000",
  "models": [
    {"id": "only", "container": "gguf", "path": "/w",
     "quant": "q4", "context": 8}
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dropped, reason, err := removeModelFromEngineConfig(cfgPath, "only")
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if dropped {
		t.Fatal("the last model reported as dropped")
	}
	if !strings.Contains(reason, "last model") {
		t.Fatalf("the reason does not say so: %q", reason)
	}
	if ids := readModelIDs(t, cfgPath); len(ids) != 1 || ids[0] != "only" {
		t.Fatalf("the last-model config changed: %v", ids)
	}
	if _, err := loadEngineConfig(cfgPath); err != nil {
		t.Fatalf("the kept config no longer loads: %v", err)
	}
}
