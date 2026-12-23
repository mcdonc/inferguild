package catalog_test

import (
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

// TestProductionCatalogLoads pins the curation invariants on the
// committed file: it is a valid Document at version 5 or newer,
// with the five blessed entries, every tier at or below the top
// node's class (#61; the top node is keithmoon's t4 R9700,
// deploy/README.md — no entry above it), and one
// content-addressed file per model. The version floor catches the
// founder reverting deploy/catalog.json to the pre-256K v4 while
// this test stays: boot checks neither version discipline that
// reload enforces (catalog.go floors at 1; service.go refuses
// same-version content changes and older-than-published versions
// only on reload), so the pin lives here.
func TestProductionCatalogLoads(t *testing.T) {
	doc, err := catalog.Load(productionPath)
	if err != nil {
		t.Fatalf("the production catalog does not load: %v", err)
	}
	if doc.Version < 5 {
		t.Fatalf(
			"the production catalog is version %d, want 5 or newer — "+
				"v4 is the 64K-qwen4 catalog; a context change without a "+
				"version bump is refused at reload (#198)",
			doc.Version,
		)
	}
	if len(doc.Models) != 5 {
		t.Fatalf(
			"the production catalog blesses %d models, want 5",
			len(doc.Models),
		)
	}
	want := []string{
		"qwen3-4b-q4", "llama3.1-8b-q4", "qwen2.5-14b-q4", "glm-4.7-flash",
		"qwen4-35b-a3b-iq4r-v4-df2",
	}
	// Context pins per model (#198). The beadle's claim must exactly
	// match the signed entry at every rebuild, so a curation typo
	// here republishes a contract no node can match and the model
	// silently routes nowhere — the failure the founder's edits fail
	// CI to catch.
	wantContext := map[string]int{
		"qwen3-4b-q4":               16384,
		"llama3.1-8b-q4":            16384,
		"qwen2.5-14b-q4":            8192,
		"glm-4.7-flash":             131072,
		"qwen4-35b-a3b-iq4r-v4-df2": 262144,
	}
	// The production book stays at or below the top node's class
	// (#61: no entry above the top node's class). The top node is
	// keithmoon's t4 Radeon AI PRO R9700 (deploy/README.md); a tier
	// above it would advertise a model no guild node can answer.
	served := map[string]bool{"t1": true, "t2": true, "t3": true, "t4": true}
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
		if !served[m.TierMin] {
			t.Fatalf(
				"model %q names tier %q — the production book stays at or below the "+
					"top node's class (t4); a higher tier advertises a model no "+
					"guild node can serve (deploy/README.md)",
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
		if m.Context != wantContext[m.ID] {
			t.Fatalf(
				"model %q carries context %d, want the pinned %d — the beadle's "+
					"claim must exactly match this number at every rebuild",
				m.ID,
				m.Context,
				wantContext[m.ID],
			)
		}
	}
}

// TestProductionCatalogPriceShape pins the pricing half of the
// curation on the committed file: positive integer groats, the out
// half at twice the in half — the founder's edits fail CI here,
// loudly (the load/loads-and-tiers halves live in
// TestProductionCatalogLoads, which pins each entry's context
// exactly).
func TestProductionCatalogPriceShape(t *testing.T) {
	doc, err := catalog.Load(productionPath)
	if err != nil {
		t.Fatalf("the production catalog does not load: %v", err)
	}
	for _, m := range doc.Models {
		if m.Price.InPer1k <= 0 || m.Price.OutPer1k != 2*m.Price.InPer1k {
			t.Fatalf(
				"model %q prices at in=%d out=%d — positive integers, out at twice in",
				m.ID,
				m.Price.InPer1k,
				m.Price.OutPer1k,
			)
		}
	}
}

// TestProductionCatalogOutputCap pins the output cap and the
// thinking flag (#236) on the committed file: the guild's two
// thinking models — glm-4.7-flash and qwen4-35b-a3b-iq4r-v4-df2 —
// each carry a positive cap inside their context and the thinking
// flag, and the three instruct entries carry neither — the
// founder's edits fail CI here, loudly.
func TestProductionCatalogOutputCap(t *testing.T) {
	doc, err := catalog.Load(productionPath)
	if err != nil {
		t.Fatalf("the production catalog does not load: %v", err)
	}
	thinking := map[string]bool{
		"glm-4.7-flash":             true,
		"qwen4-35b-a3b-iq4r-v4-df2": true,
	}
	for _, m := range doc.Models {
		if thinking[m.ID] {
			if !m.Reasoning {
				t.Fatalf(
					"model %q answers without the thinking flag — a thinking "+
						"entry names it",
					m.ID,
				)
			}
			if m.MaxOutputTokens <= 0 || m.MaxOutputTokens >= m.Context {
				t.Fatalf(
					"model %q sets max_output_tokens %d — positive, inside its "+
						"context %d",
					m.ID,
					m.MaxOutputTokens,
					m.Context,
				)
			}
			continue
		}
		if m.MaxOutputTokens != 0 || m.Reasoning {
			t.Fatalf(
				"model %q carries max_output_tokens %d or the thinking flag — "+
					"an instruct entry names neither",
				m.ID,
				m.MaxOutputTokens,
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
