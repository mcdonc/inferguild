package catalog_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// The production Book of Rates (deploy/catalog.json, #61): the
// committed file loads and validates, floors at the engine pin, and
// prices and bands through the same seam the relay reads. A bad
// curation fails CI here, loudly — the same contract as the boot
// path, exercised where every build can see it.

const productionPath = "../../deploy/catalog.json"

type enginesVersion struct {
	LlamaCPP struct {
		Build int `json:"build"`
	} `json:"llama_cpp"`
}

// TestProductionCatalogLoads pins the curation invariants on the
// committed file: it is a valid Document with the three blessed
// entries, every tier inside what the guild's hardware can serve
// (#61: t1 and t2 only, no entry above the top node's class), and
// one content-addressed file per model.
func TestProductionCatalogLoads(t *testing.T) {
	doc, err := catalog.Load(productionPath)
	if err != nil {
		t.Fatalf("the production catalog does not load: %v", err)
	}
	if len(doc.Models) != 3 {
		t.Fatalf(
			"the production catalog blesses %d models, want 3",
			len(doc.Models),
		)
	}
	want := []string{"qwen3-4b-q4", "llama3.1-8b-q4", "qwen2.5-14b-q4"}
	for i, id := range want {
		m := doc.Models[i]
		if m.ID != id {
			t.Fatalf(
				"model %d is %q, want %q (curation order is the models list's order)",
				i,
				m.ID,
				id,
			)
		}
		if m.TierMin != "t1" && m.TierMin != "t2" {
			t.Fatalf(
				"model %q names tier %q — the production book stays inside what the "+
					"guild's hardware can serve (t1/t2)",
				m.ID,
				m.TierMin,
			)
		}
		if len(m.Files) != 1 {
			t.Fatalf(
				"model %q has %d files — the production entries are single-file quants",
				m.ID,
				len(m.Files),
			)
		}
	}
}

// TestProductionCatalogFloorsAtTheEnginePin pins the build floor
// against the pin itself: every entry's engine_build_min equals the
// build number engines/version.json records for the pinned
// llama.cpp. A floor below the pin lets an old engine load what it
// was never tested with; a floor above it advertises a model no
// engine can serve.
func TestProductionCatalogFloorsAtTheEnginePin(t *testing.T) {
	b, err := os.ReadFile("../../engines/version.json")
	if err != nil {
		t.Fatalf("read engines/version.json: %v", err)
	}
	var v enginesVersion
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("parse engines/version.json: %v", err)
	}
	if v.LlamaCPP.Build <= 0 {
		t.Fatalf(
			"engines/version.json records build %d — no pin, nothing to floor against",
			v.LlamaCPP.Build,
		)
	}
	doc, err := catalog.Load(productionPath)
	if err != nil {
		t.Fatalf("the production catalog does not load: %v", err)
	}
	for _, m := range doc.Models {
		if m.EngineBuildMin != v.LlamaCPP.Build {
			t.Fatalf(
				"model %q floors at build %d, want the pin's %d",
				m.ID,
				m.EngineBuildMin,
				v.LlamaCPP.Build,
			)
		}
	}
}

// TestProductionCatalogPricesAndBands pins the billing seam against
// the committed file: a Service opened over the production catalog
// answers Pricing for every entry, the manifest price flows through
// whole, and the plausibility ceiling is the tier table's band top
// (#36) — the benchmark and the check stay commensurable.
func TestProductionCatalogPricesAndBands(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.pem")
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatalf("generate key: %v", err)
	}
	s, err := catalog.Open(
		catalog.Config{Path: productionPath, KeyPath: keyPath},
	)
	if err != nil {
		t.Fatalf("open the production catalog: %v", err)
	}
	entries := map[string]protocol.ModelEntry{}
	doc, err := catalog.Load(productionPath)
	if err != nil {
		t.Fatalf("the production catalog does not load: %v", err)
	}
	for _, m := range doc.Models {
		entries[m.ID] = m
	}
	for id, want := range entries {
		price, ceiling, ok := s.Pricing(id)
		if !ok {
			t.Fatalf(
				"Pricing(%q) not found — the relay would bill this model at the flag "+
					"seam instead of its manifest",
				id,
			)
		}
		if price != want.Price {
			t.Fatalf(
				"Pricing(%q) = %+v, want the manifest's %+v",
				id,
				price,
				want.Price,
			)
		}
		tier, ok := catalog.TierOf(want.TierMin)
		if !ok {
			t.Fatalf("model %q names unknown tier %q", id, want.TierMin)
		}
		if ceiling != tier.TokSMax {
			t.Fatalf(
				"Pricing(%q) ceiling = %v, want the tier table's band top %v",
				id,
				ceiling,
				tier.TokSMax,
			)
		}
	}
}
