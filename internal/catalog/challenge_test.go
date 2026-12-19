package catalog_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #92: per-quant tolerance bands, the answer key, and the
// per-rung rates.

func TestBandOfMapsQuantClasses(t *testing.T) {
	for _, tc := range []struct {
		quant string
		want  bool
	}{
		{"q4_0", true}, {"q4_k_m", true}, {"q8_0", true}, {"IQ2_XXS", true},
		{"bf16", true}, {"f16", true}, {"FP16", true},
		{"IQ8R", true}, {"iq8r", true},
		{"iqr-v4", true}, {"IQR_V4", true},
		{"exl3-v3", true}, {"EXL3_V3", true},
		{"", false}, {"mxfp4", false}, {"gptq", false},
		{"iq8", false}, {"iq8_r", false},
		{"iq8_0", true}, {"iq8_1", true}, {"iq4_xs", true},
	} {
		if _, ok := catalog.BandOf(tc.quant); ok != tc.want {
			t.Errorf("BandOf(%q) ok = %t, want %t", tc.quant, ok, tc.want)
		}
	}
	// The classes are ordered by fidelity: the lossier the quant,
	// the looser the band. The gguf row never judges tighter than
	// bf16's.
	bf, _ := catalog.BandOf("bf16")
	gg, _ := catalog.BandOf("q4_k_m")
	if gg.MaxTokenDelta <= bf.MaxTokenDelta ||
		gg.MaxMeanDelta <= bf.MaxMeanDelta {
		t.Error("the gguf band is not looser than bf16's")
	}
}

func challengeDoc(version int) catalog.Document {
	d := fixtureDoc(version)
	d.Models[0].Rates = &protocol.EntryRates{
		Challenge: &protocol.Price{InPer1k: 3, OutPer1k: 6},
	}
	d.Models[0].Challenge = &protocol.ChallengeSpec{
		References: []protocol.ChallengeReference{
			{Probe: "p_canary", Canary: "gamma"},
			{Probe: "p_profile", Logprobs: []float64{-0.31, -0.08}},
		},
	}
	return d
}

func TestValidateAcceptsWellCuratedChallengeData(t *testing.T) {
	if err := catalog.Validate(challengeDoc(1)); err != nil {
		t.Fatalf("a well-curated entry refused: %v", err)
	}
}

func TestValidateRefusesBadChallengeData(t *testing.T) {
	for name, mutate := range map[string]func(*catalog.Document){
		"empty spec": func(d *catalog.Document) {
			d.Models[0].Challenge = &protocol.ChallengeSpec{}
		},
		"empty probe id": func(d *catalog.Document) {
			d.Models[0].Challenge.References[0].Probe = ""
		},
		"duplicate probe": func(d *catalog.Document) {
			r := d.Models[0].Challenge.References
			d.Models[0].Challenge.References = append(r, r[0])
		},
		"both evidences": func(d *catalog.Document) {
			d.Models[0].Challenge.References[0].Logprobs = []float64{-0.1}
		},
		"no evidence": func(d *catalog.Document) {
			d.Models[0].Challenge.References[0].Canary = ""
		},
		"profile past the token cap": func(d *catalog.Document) {
			d.Models[0].Challenge.References[1].Logprobs =
				make([]float64, protocol.MaxChallengeTokens+1)
		},
		"negative challenge rate": func(d *catalog.Document) {
			d.Models[0].Rates.Challenge = &protocol.Price{InPer1k: -1, OutPer1k: 1}
		},
		"negative hash rate": func(d *catalog.Document) {
			d.Models[0].Rates.Hash = &protocol.Price{InPer1k: 1, OutPer1k: -3}
		},
	} {
		d := challengeDoc(1)
		mutate(&d)
		if err := catalog.Validate(d); err == nil {
			t.Errorf("%s: the curation was accepted", name)
		}
	}
}

func TestSignCoversThePublishedViewOnly(t *testing.T) {
	pub, priv := genKey(t)
	signed, err := catalog.Sign(challengeDoc(1), priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	// The answer key never ships: the signed body carries rates but
	// no references.
	if len(signed.Catalog.Models) != 1 {
		t.Fatalf("signed body holds %d entries", len(signed.Catalog.Models))
	}
	e := signed.Catalog.Models[0]
	if e.Challenge != nil {
		t.Error(
			"the published entry carries the answer key — a node holding it could " +
				"special-case the probes",
		)
	}
	if e.Rates == nil || e.Rates.Challenge == nil ||
		e.Rates.Challenge.InPer1k != 3 {
		t.Error(
			"the published entry lost its per-rung rates — pricing is the public " +
				"contract",
		)
	}
	if err := catalog.Verify(signed, pub); err != nil {
		t.Fatalf("the published view does not verify: %v", err)
	}
	// The signature is over exactly the stripped bytes: an attacker
	// re-attaching the answer key cannot ride the guild's signature.
	tampered := signed
	tampered.Catalog = protocol.Catalog{Models: challengeDoc(1).Models}
	if err := catalog.Verify(tampered, pub); err == nil {
		t.Error("a re-attached answer key verified under the guild key")
	}
}

func TestServiceSeamsAnswerFromTheRightViews(t *testing.T) {
	svc, path, _ := openFixture(t, 1)
	// Rates are the public contract: a rates change is a new version
	// (the bump discipline), unlike a references-only edit below.
	writeDoc(t, path, challengeDoc(2))
	if _, err := svc.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	// Snapshot and Entries are the published view: no answer key.
	_, cat, _ := svc.Snapshot()
	if cat.Models[0].Challenge != nil {
		t.Error("Snapshot leaked the answer key")
	}
	if svc.Entries()[0].Challenge != nil {
		t.Error("Entries leaked the answer key")
	}

	// The behavioral seam reads the private view, keyed by probe.
	refs, ok := svc.References("mock-8b-q4")
	if !ok || len(refs) != 2 {
		t.Fatalf("References = %d keys, %t; want 2", len(refs), ok)
	}
	if refs["p_canary"].Canary != "gamma" {
		t.Errorf("References(canary) = %+v", refs["p_canary"])
	}
	if len(refs["p_profile"].Logprobs) != 2 {
		t.Errorf("References(profile) = %+v", refs["p_profile"])
	}
	if _, ok := svc.References("other-model"); ok {
		t.Error("an uncovered model produced a reference")
	}
	// The references are copies: mutating what the seam handed back
	// cannot reach the held answer key.
	forged := refs["p_canary"]
	forged.Canary = "forged"
	again, _ := svc.References("mock-8b-q4")
	if again["p_canary"].Canary != "gamma" {
		t.Error("a mutated reference corrupted the held view")
	}

	// The tolerance seam reads the quant class off the entry.
	band, ok := svc.Band("mock-8b-q4")
	if !ok {
		t.Fatal("the q4_0 entry has no band")
	}
	want, _ := catalog.BandOf("q4_0")
	if band != want {
		t.Errorf("Band = %+v, want the gguf row %+v", band, want)
	}
	if _, ok := svc.Band("other-model"); ok {
		t.Error("an uncovered model produced a band")
	}

	// The pricing seam reads the published view's overrides.
	if p, ok := svc.Rate("mock-8b-q4", protocol.AssuranceChallengeVerified); !ok ||
		p.InPer1k != 3 {
		t.Errorf("Rate(challenge) = %+v, %t", p, ok)
	}
	if _, ok := svc.Rate("mock-8b-q4", protocol.AssuranceHashVerified); ok {
		t.Error("an unset override produced a rate")
	}
	if _, ok := svc.Rate("mock-8b-q4", protocol.AssuranceDeclared); ok {
		t.Error(
			"declared produced an override — the base price is declared's rate",
		)
	}
	if _, ok := svc.Rate("other-model", protocol.AssuranceChallengeVerified); ok {
		t.Error("an uncovered model produced a rate")
	}
}

func TestReloadRefreshesReferencesWithoutABump(t *testing.T) {
	svc, path, _ := openFixture(t, 1)
	writeDoc(t, path, challengeDoc(2))
	if _, err := svc.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	// The founder sharpens the answer key; the version stays — the
	// published bytes do not change, so no bump is owed.
	d := challengeDoc(2)
	d.Models[0].Challenge.References[0].Canary = "gamma, then delta"
	writeDoc(t, path, d)
	published, err := svc.Reload()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if published {
		t.Error("a references-only edit published a new catalog")
	}
	if refs, ok := svc.References("mock-8b-q4"); !ok ||
		refs["p_canary"].Canary != "gamma, then delta" {
		t.Errorf("the private view kept the stale answer key (ok %t)", ok)
	}
	// And the published view stays verbatim what it was.
	_, cat, sig := svc.Snapshot()
	b, _ := json.Marshal(cat.Models[0].ID)
	if !strings.Contains(string(b), "mock-8b-q4") || sig == "" {
		t.Error(
			"the published snapshot degraded across a references-only reload",
		)
	}
}
