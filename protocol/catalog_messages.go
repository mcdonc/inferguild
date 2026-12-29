package protocol

import (
	"fmt"
	"strings"
)

// CatalogUpdate is the guildhall's full Book-of-Rates snapshot, sent
// on connect and on every change (§4 — catalogs are small). The
// daemon MUST verify the signature and every file hash before loading
// (verification itself is a later subissue; here signature is an
// opaque string, e.g. "ed25519:...").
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

// Container formats an ArtifactSet may name (§4). GGUF is the
// single-file container llama.cpp loads. Rad is the Radiance
// swap-on-demand engine's container — also one file per model.
// Safetensors is vLLM's weights format: an index plus the shards it
// names, hashed as one set because the engine loads them as one
// set (#89 — the attached-node containers the ladder's hash rung
// can reach). Exl2, exl3, and nvfp4 are the quant formats whose
// weights also travel as safetensors files (#143): an exl2 dir is
// the index plus its output.safetensors shards, an exl3 dir adds
// quantization_config.json, an nvfp4 dir carries hf_quant_config.json
// beside the shards — each hashed as one set, the same rule
// safetensors follows.
const (
	ContainerGGUF        = "gguf"
	ContainerRad         = "rad"
	ContainerSafetensors = "safetensors"
	ContainerEXL2        = "exl2"
	ContainerEXL3        = "exl3"
	ContainerNVFP4       = "nvfp4"
)

// The marker-quant formats' quant config: the file whose bytes say
// how the shards decode (#143). It is part of the set — measured
// first by the daemon's lane, required by both validators.
const (
	MarkerEXL3  = "quantization_config.json"
	MarkerNVFP4 = "hf_quant_config.json"
)

// quantMarkers maps the marker-quant formats to the config file
// their set must carry.
var quantMarkers = map[string]string{
	ContainerEXL3:  MarkerEXL3,
	ContainerNVFP4: MarkerNVFP4,
}

// ValidateMarkerSet checks a marker-quant set's shape (#143): the
// format's quant config is part of the set, and the set carries at
// least one safetensors shard. The daemon's measuring lane produces
// exactly this shape; both validators hold the line, so a
// hand-edited entry cannot sign a quant set that never measured the
// quant scheme, nor one that names a config and no weights.
func ValidateMarkerSet(format string, files []ModelFile) error {
	marker, ok := quantMarkers[format]
	if !ok {
		return nil
	}
	hasMarker := false
	shards := 0
	for _, f := range files {
		name := strings.ToLower(f.Name)
		if name == marker {
			hasMarker = true
		}
		if strings.HasSuffix(name, ".safetensors") {
			shards++
		}
	}
	if !hasMarker {
		return fmt.Errorf(
			"%s set carries no %s — the quant config is part of the set",
			format, marker,
		)
	}
	if shards == 0 {
		return fmt.Errorf(
			"%s set carries no safetensors shard — a quant set names weights",
			format,
		)
	}
	return nil
}

// ModelEntry is one catalog model. TierMin is a performance class
// (VRAM band + expected tok/s band), not a vendor name.
// Artifacts carries the attached-node containers (#89): the same
// model identity as Files, in the formats the members' own engines
// load — an entry is identity-level, one id naming every container
// the guild stands behind for that model.
type ModelEntry struct {
	ID        string         `json:"id"`
	Quant     string         `json:"quant"`
	Context   int            `json:"context"`
	Price     Price          `json:"price"`
	TierMin   string         `json:"tier_min"`
	Files     []ModelFile    `json:"files"`
	Artifacts []ArtifactSet  `json:"artifacts,omitempty"`
	Rates     *EntryRates    `json:"rates,omitempty"`
	Challenge *ChallengeSpec `json:"challenge,omitempty"`
	// AssuranceMin is the entry's minimum routing rung (#118): a
	// slot reaches this model only when its minted assurance rung is
	// at or above the named one, enforced in the guildhall's dispatch
	// gates alongside the policy floor (#84) and the digest gate
	// (#44). Empty names no entry-level requirement: the declared
	// rung suffices, subject to the floors above it. An entry set to
	// hash-verified routes only where the weights hashed in place on
	// the serving node, so a weights-less shim (a proxy fronting a
	// commercial subscription, or any engine that holds no cataloged
	// artifact) can never route the model however it advertises. The
	// field is part of the signed body: weakening it is a new
	// signature and a version bump, a loud visible edit.
	AssuranceMin string `json:"assurance_min,omitempty"`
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
	// for review (#36). The tier table's band is the default, and
	// the band assumes speed tracks VRAM class — a MoE with few
	// active parameters serves far faster than its class suggests.
	// The entry's own ceiling is the honest read for that shape.
	// Zero (absent): the tier band judges. The value is held to
	// the tier's floor at load (Validate), so it can never flag
	// every job an admitted node serves. The field is part of the
	// signed body, like every per-model fact: changing it is a new
	// signature and a version bump, a loud visible edit.
	TokSCeiling float64 `json:"tok_s_ceiling,omitempty"`
}

// EntryRates is the per-rung pricing (#92): what a slot bills at
// when its assurance rung is the named one. The entry's base Price
// is the declared rung's rate; an override here serves a stronger
// rung — the challenge-verified capture earned the guild's verdict,
// the hash-verified bytes carried the manifest's digest, and the
// guild may price the stronger guarantee differently. An absent
// override serves the base Price, so a founder prices per rung
// only where the guild's policy says the rung is worth a different
// number. Published to nodes and clients with the rest of the
// entry — pricing is the public contract.
type EntryRates struct {
	Challenge *Price `json:"challenge,omitempty"`
	Hash      *Price `json:"hash,omitempty"`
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
	switch rung {
	case AssuranceChallengeVerified:
		if r.Challenge != nil {
			return *r.Challenge, true
		}
	case AssuranceHashVerified:
		if r.Hash != nil {
			return *r.Hash, true
		}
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

// ArtifactSet is one attached-node container's manifest (#89): the
// format, and the content-addressed files that make the artifact up
// — one container file for gguf and rad, the index plus its shards
// for safetensors. The set is the hash rung's contract for an
// attached engine: a member declares which container their engine
// loads and where it lies on disk, and the daemon hashes the set in
// place against these lines. Set files carry no URL obligation —
// the daemon never fetches an attached set (the engine already
// holds the weights, and fetched bytes would vouch for weights the
// engine never loaded); the canonical source is the member's
// declaration, not the guild's transport.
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
