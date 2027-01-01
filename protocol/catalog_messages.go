package protocol

import "fmt"

// CatalogUpdate is the guildhall's full Book-of-Rates snapshot, sent
// on connect and on every change (§4 — catalogs are small). The
// daemon MUST verify the signature before loading (verification
// itself is a later subissue; here signature is an opaque string,
// e.g. "ed25519:...").
type CatalogUpdate struct {
	Envelope
	CatalogVersion int     `json:"catalog_version"`
	Signature      string  `json:"signature"`
	Catalog        Catalog `json:"catalog"`
}

// Catalog is the signed model list.
type Catalog struct {
	Models []ModelEntry `json:"models"`
}

// ModelEntry is one catalog model. The entry carries no bytes
// (#536): the ladder's hash rung is gone, so no manifest names
// weights. The declared facts — quant, context, and price — are
// the whole routing contract. Files, Artifacts, and TierMin stay
// in the struct, never populated: the signed catalog's canonical
// domain must not move, or an old daemon refuses the whole body
// (the #390 trap) — an old-struct re-marshal of a files-less
// entry emits `"files":null`, and the new hall emits exactly
// that, so the signature verifies and the old daemon delists its
// own container-lane models instead of the whole catalog.
// tier_min joins them retired (#577): the tier table is gone,
// nothing populates the field, and a pre-#577 daemon's re-marshal
// of a field-less body emits `"tier_min":""` — the same bytes
// the new hall signs, so old daemons keep verifying new catalogs
// and the catalog does not freeze behind a hall upgrade. A
// founder file that still populates any of the three is stripped
// at load with a warning and refused at Validate (internal/catalog
// names the strip).
type ModelEntry struct {
	ID      string `json:"id"`
	Quant   string `json:"quant"`
	Context int    `json:"context"`
	Price   Price  `json:"price"`
	// TierMin is the retired tier table's class name (#577). Never
	// populated; the field stays so the canonical bytes of an entry
	// match a pre-#577 daemon's re-marshal — the same rule Files
	// keeps (#536). Nothing reads the value on either side.
	TierMin string      `json:"tier_min"`
	Files   []ModelFile `json:"files"`
	// Artifacts is the retired hash lane's attached-node container
	// list (#89). Never populated (#536); the field stays so the
	// canonical bytes of a files-less entry match an old daemon's
	// re-marshal.
	Artifacts []ArtifactSet  `json:"artifacts,omitempty"`
	Rates     *EntryRates    `json:"rates,omitempty"`
	Challenge *ChallengeSpec `json:"challenge,omitempty"`
	// MaxOutputTokens is the entry's output cap (#236): the tokens
	// one reply may spend, published so every client offers the same
	// ceiling instead of guessing one. It is the single owner of the
	// output budget — the number pi sends as max_tokens, never a
	// guess. The floor gate prices the cap a request carries; an
	// omitted cap prices at the hall's configured default, not this
	// number. The engine's window still clamps everything: the value
	// must sit below the entry's context, checked at load. Zero
	// (absent): the entry publishes no cap, and clients fall back to
	// their own constant. The field is part of the signed body, like
	// every per-model fact.
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	// Reasoning marks a thinking model (#236): the entry says "this
	// model spends tokens in reasoning_content before it answers —
	// budget for it", and nothing more. The token number a hint
	// carried moved to MaxOutputTokens; the flag is what pickers and
	// clients actually read. False (absent): the model answers
	// directly. The field is part of the signed body, like every
	// per-model fact.
	Reasoning bool `json:"reasoning,omitempty"`
	// TokSCeiling is the entry's plausibility ceiling (#390): the
	// delivered tokens per second above which an answer is flagged
	// for review (#36). The default ceiling sits far above honest
	// hardware, so the void is for the impossible, not the
	// impressive. The entry's own ceiling is the honest read for a
	// shape that serves far faster than its class suggests. Zero
	// (absent): the default judges. The field is part of the
	// signed body, like every per-model fact: changing it is a new
	// signature and a version bump, a loud visible edit.
	TokSCeiling float64 `json:"tok_s_ceiling,omitempty"`
}

// EntryRates is the per-rung pricing (#92): what a slot bills at
// when its assurance rung is the named one. The entry's base Price
// is the declared rung's rate; the challenge override here serves
// the stronger rung — the challenge-verified capture earned the
// guild's verdict, and the guild may price the stronger guarantee
// differently. An absent override serves the base Price, so a
// founder prices the rung only where the guild's policy says the
// rung is worth a different number. Published to nodes and clients
// with the rest of the entry — pricing is the public contract.
type EntryRates struct {
	Challenge *Price `json:"challenge,omitempty"`
}

// Override returns the rung's rate override: the price the entry
// carries for the named assurance rung, ok false when it carries
// none — the base Price serves that rung. Declared never
// overrides: the base price is declared's rate. One lookup for
// every reader of the per-rung pricing (#92).
func (r *EntryRates) Override(rung string) (Price, bool) {
	if r == nil {
		return Price{}, false
	}
	if rung == AssuranceChallengeVerified && r.Challenge != nil {
		return *r.Challenge, true
	}
	return Price{}, false
}

// ChallengeSpec is the challenge rung's behavioral reference (#92):
// what the true model answers, per probe id of the guild's signed
// probe file (#90), judged within the tolerance band its quant
// class pins (catalog.BandOf). A canary reference names the
// expected completion text; a logprob reference names one logprob
// per generated token, in generation order — the values compare
// positionally, because token spellings drift across engines
// (llama.cpp and vLLM detokenize differently) while the logprob
// profile is the model's own voice.
//
// This is guildhall-side material: the guildhall's publish path
// strips it from the signed catalog, because a node holding the
// answers could special-case the probes — and a proxy that knows
// the expected capture wins the ladder's game without ever
// running the model. What ships is the probes (#90's dispatch) and
// the verdict; what never ships is the answer key.
type ChallengeSpec struct {
	References []ChallengeReference `json:"references"`
}

// ChallengeReference is one probe's answer key: the probe id it
// belongs to, and exactly one evidence kind — the canary's
// expected text, or the logprob profile's expected values.
type ChallengeReference struct {
	Probe    string    `json:"probe"`
	Canary   string    `json:"canary,omitempty"`
	Logprobs []float64 `json:"logprobs,omitempty"`
}

// ArtifactSet is the retired hash lane's attached-node container
// shape (#89): the format, and the content-addressed files that
// made the artifact up. Never populated (#536); the type stays so
// the struct field above decodes an old hall's frame without
// moving the canonical bytes.
type ArtifactSet struct {
	Format string      `json:"format"`
	Files  []ModelFile `json:"files"`
}

// Price is the manifest's price in integer groats per thousand
// tokens — the ledger's unit, one grot being the smallest move a
// balance can make — in and out halves (the in half prices the
// prompt, the out half the completion). §4's original example
// carried fractional numbers that predate the groats; the integers
// are the reconciliation, the field names unchanged.
type Price struct {
	InPer1k  int64 `json:"in_per_1k"`
	OutPer1k int64 `json:"out_per_1k"`
}

// ModelFile is one weights shard, content-addressed.
type ModelFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	URL    string `json:"url"`
}

// ModelDrop is the guildhall's directive (#473): a member delisted
// their own model, so the hall tells every connected node bound to
// that member to drop the model from its engine config. The catalog
// update that follows already stops the node advertising and serving
// it; the drop is what makes the removal stick across a restart —
// without it the daemon re-proposes the uncataloged model at its next
// boot. The frame carries no authority beyond the instruction: the
// daemon's own config validation still decides what it can drop (a
// last model stays, rather than leaving the config unbootable).
type ModelDrop struct {
	Envelope
	Model string `json:"model"`
}

// ValidateModelDrop checks one directive's shape. The model id is
// the only field: it must be present and within the identity cap the
// proposal lanes use, the same bound a catalog entry's id answers to.
func ValidateModelDrop(m *ModelDrop) error {
	if m == nil {
		return fmt.Errorf("model.drop: nil")
	}
	switch {
	case m.Model == "":
		return fmt.Errorf("model.drop: empty model id")
	case len(m.Model) > MaxProposalIDLen:
		return fmt.Errorf(
			"model.drop: model id is %d bytes — the cap is %d",
			len(m.Model), MaxProposalIDLen,
		)
	}
	return nil
}
