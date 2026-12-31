// Package catalog is the guildhall's Book of Rates (issue #42,
// DESIGN: "The catalog is content-addressed"): the founder-curated
// file of model manifests, versioned, signed with the guild's
// ed25519 key, and published to nodes over the existing WebSocket
// as PROTOCOL.md §4's catalog.update — full snapshot on connect and
// on every change, because catalogs are small. "Approved by the
// guild" is a signature over bytes, not a vibe: the manifest is the
// routing contract, the pricing contract, and part of the legal
// posture, so this package is the counter to the cheapest cheat in
// the system (an 8B under a 32B's name).
//
// The entries carry no bytes (#536): the ladder's hash rung is
// gone, and an entry's declared facts — id, quant, context, tier —
// are the whole contract. The files and artifacts fields stay on
// the wire struct so the signed body's canonical domain does not
// move; Load strips a populated block with a warning (#563), and
// Validate, Sign, and Verify keep refusing it.
//
// The split of duties: the Service here loads, validates, and signs
// the document and watches the file for the founder's edits; the
// hub publishes the signed snapshot (welcome's catalog_version, §1;
// catalog.update on connect and on change, §4); the relay reads
// prices and plausibility bands from the manifest entries — the
// seams #34 and #36 stood in for. The daemon's half — verify the
// signature before loading — is the next issue; here the signature
// is minted and round-trip-verified in tests.
//
// Curation anchors: tier_min draws from the tier table below.
package catalog

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/mcdonc/inferguild/protocol"
)

// SigPrefix is the signature field's algorithm tag — §4's
// "ed25519:..." shape. The wire stays algorithm-labeled: a future
// signing algorithm is a new prefix, never a silent change under
// the same string.
const SigPrefix = "ed25519:"

// Tier is one performance class: a VRAM band plus an expected tok/s
// band (DESIGN: "Tiers are performance classes, not vendor names" —
// AMD, Intel, NVIDIA, and Apple nodes are commensurable by
// measurement, never by nameplate). TokSMax is #36's plausibility
// ceiling — the band the gateway voids above; TokSMin is the slow
// end a later admission gate reads. Both ends stay generous: the
// void is for the impossible, not the impressive, and a table that
// voids honest hardware is worse than no table.
type Tier struct {
	ID           string
	VRAMMinMB    int     // less VRAM than this does not hold the class's quants
	VRAMMaxMB    int     // 0: no ceiling (the top of the table)
	TokSMin      float64 // the slow end of the expected band
	TokSMax      float64 // the fast end — the plausibility ceiling (#36)
	PriceInPer1k int64   // the class's in price; out at twice in
}

// tiers is the phase-0 tier table. One anchor is DESIGN's own
// example ("t3: 16–24GB, ~25–40 tok/s on a 14B-q4"); the rest scale
// around it, ceilings at roughly twice a class's honest high end —
// an 8B impersonating a 32B runs ~3× the 32B's rate and lands far
// above t3's ceiling, while a well-cooled card stays inside its
// own class. The table is code on purpose: the same table feeds the
// plausibility check and the manifest's tier pricing (the price
// column below, read through TierPrice), so the check and the
// prices stay commensurable by construction, not by convention.
var tiers = map[string]Tier{
	"t1": {
		ID: "t1", VRAMMinMB: 0, VRAMMaxMB: 8192,
		TokSMin: 1, TokSMax: 250, PriceInPer1k: 1,
	},
	"t2": {
		ID: "t2", VRAMMinMB: 8192, VRAMMaxMB: 16384,
		TokSMin: 5, TokSMax: 150, PriceInPer1k: 2,
	},
	"t3": {
		ID: "t3", VRAMMinMB: 16384, VRAMMaxMB: 24576,
		TokSMin: 25, TokSMax: 100, PriceInPer1k: 3,
	},
	"t4": {
		ID: "t4", VRAMMinMB: 24576, VRAMMaxMB: 49152,
		TokSMin: 5, TokSMax: 60, PriceInPer1k: 4,
	},
	"t5": {
		ID: "t5", VRAMMinMB: 49152, VRAMMaxMB: 0,
		TokSMin: 1, TokSMax: 40, PriceInPer1k: 6,
	},
}

// tierOrder is the table's classes, smallest band first — the map
// above is lookup by id, this walk is the band fit.
var tierOrder = []string{"t1", "t2", "t3", "t4", "t5"}

// TierOf returns the performance class with that id.
func TierOf(id string) (Tier, bool) {
	t, ok := tiers[id]
	return t, ok
}

// TierPrice returns the class's price from the table's column:
// the in half as cataloged, the out half at twice the in half —
// the shape the founder's table has always priced at. The bless's
// suggestion (the guildhall's SuggestTierPrice) reads its defaults
// here, so a class's band, its plausibility ceiling, and its price
// answer from one row. ok is false for an unknown class.
func TierPrice(id string) (protocol.Price, bool) {
	t, ok := tiers[id]
	if !ok {
		return protocol.Price{}, false
	}
	return protocol.Price{
		InPer1k:  t.PriceInPer1k,
		OutPer1k: 2 * t.PriceInPer1k,
	}, true
}

// SmallestTierFor returns the smallest class whose VRAM band
// holds a need measured in MiB — placement's "a node loads the
// highest-tier model it can hold" read in reverse: the lowest
// class that fits the model. The top class has no ceiling, so a
// need always fits somewhere; the walk decides, never the caller.
func SmallestTierFor(vramMiB int64) Tier {
	for _, id := range tierOrder {
		t := tiers[id]
		if t.VRAMMaxMB == 0 || vramMiB <= int64(t.VRAMMaxMB) {
			return t
		}
	}
	return tiers["t5"]
}

// Document is the founder-curated catalog file (DESIGN: catalog
// changes are assembly actions; phase 0: the founder curates, the
// guildhall holds the key): the version plus the model manifests.
// The file never carries a signature — the guildhall signs the
// canonical form at publish time with the guild key, so what nodes
// verify is exactly what was loaded, and a hand edit of a published
// file cannot forge an approval.
type Document struct {
	Version int                   `json:"version"`
	Models  []protocol.ModelEntry `json:"models"`
}

// Validate checks the curation invariants: the version exists and
// is at least 1 (0 is welcome's no-catalog placeholder), ids are
// unique, prices are non-negative integer groats, the tier is one
// of the table's classes, and every model entry carries no bytes —
// no top-level files, no artifact set (#536: the hash rung is
// gone, the catalog's word is the whole claim, and the founder's
// own file is the migration's hand). The reasoning budget hint
// (#114), when set, fits the entry's own context. The point is the
// same as identity's file loader: a bad catalog fails at startup,
// loudly, not at the first node that trusts it.
func Validate(d Document) error {
	if d.Version < 1 {
		return fmt.Errorf(
			"catalog: version %d — the catalog is versioned from 1 (0 is welcome's "+
				"no-catalog placeholder)",
			d.Version,
		)
	}
	ids := make(map[string]bool, len(d.Models))
	for i := range d.Models {
		m := &d.Models[i]
		if m.ID == "" {
			return fmt.Errorf("catalog: model %d has an empty id", i)
		}
		if ids[m.ID] {
			return fmt.Errorf(
				"catalog: model %q appears twice — ids are the routing and pricing "+
					"contract",
				m.ID,
			)
		}
		ids[m.ID] = true
		if m.Quant == "" {
			return fmt.Errorf("catalog: model %q has an empty quant", m.ID)
		}
		if m.Context <= 0 {
			return fmt.Errorf(
				"catalog: model %q has context %d — a context limit is positive",
				m.ID,
				m.Context,
			)
		}
		if m.Price.InPer1k < 0 || m.Price.OutPer1k < 0 {
			return fmt.Errorf(
				"catalog: model %q has a negative price — groats per K-token never pay "+
					"members to spend",
				m.ID,
			)
		}
		if _, ok := TierOf(m.TierMin); !ok {
			return fmt.Errorf(
				"catalog: model %q names performance class %q — not one of the table's "+
					"t1–t5",
				m.ID,
				m.TierMin,
			)
		}
		// The per-feature checks share one shape — entry in, first
		// curation typo out — so they run as a table. A new per-entry
		// invariant joins the list, not the branch chain.
		for _, check := range []func(*protocol.ModelEntry) error{
			validateNoBytes, validateRates, validateChallenge,
			validateMaxOutput, validateTokSCeiling,
		} {
			if err := check(m); err != nil {
				return err
			}
		}
	}
	return nil
}

// retiredFilesMsg and retiredArtifactsMsg name the strip for an
// entry's retired block. One text, two hands: Validate refuses it
// as an error, Load logs it as a warning while stripping.
func retiredFilesMsg(m *protocol.ModelEntry) string {
	return fmt.Sprintf(
		"catalog: model %q still carries %d files — the hash rung is gone "+
			"(#536); strip the files block from the entry",
		m.ID,
		len(m.Files),
	)
}

func retiredArtifactsMsg(m *protocol.ModelEntry) string {
	return fmt.Sprintf(
		"catalog: model %q still carries %d artifact sets — the hash rung "+
			"is gone (#536); strip the artifacts block from the entry",
		m.ID,
		len(m.Artifacts),
	)
}

// stripRetiredBlocks drops the retired manifest blocks (#536) from
// every entry, warning once per stripped block per load. The
// proposal handlers load per request, so an unhealed old-shape
// file warns on every request until the next write heals it. This
// is the state
// file's migration hand (#563): the fields are dead, nothing reads
// them, and a dead field does not take the hall down. The strict
// half of the migration stays — Validate, Sign, and Verify still
// refuse a populated block whole — so nothing publishes a manifest
// and the daemon's refusal (#542) is untouched. The file heals on
// the next write: the bless merge and the delist both re-marshal
// the stripped view.
func stripRetiredBlocks(d *Document, log *slog.Logger) {
	for i := range d.Models {
		m := &d.Models[i]
		if len(m.Files) > 0 {
			log.Warn(retiredFilesMsg(m))
			m.Files = nil
		}
		if len(m.Artifacts) > 0 {
			log.Warn(retiredArtifactsMsg(m))
			m.Artifacts = nil
		}
	}
}

// validateNoBytes holds the ladder collapse's strict half (#536):
// a catalog entry carries no manifest and no artifact set. The
// wire fields stay on the struct so the signed body's canonical
// domain does not move. A signed manifest here would also be a
// body the new daemon's verify refuses, so Validate, Sign, and
// Verify refuse a populated block whole. The state file's load
// path migrates in the other direction (#563): Load strips the
// blocks with a warning and serves declared facts while the
// founder edits the file at leisure.
func validateNoBytes(m *protocol.ModelEntry) error {
	if len(m.Files) > 0 {
		return errors.New(retiredFilesMsg(m))
	}
	if len(m.Artifacts) > 0 {
		return errors.New(retiredArtifactsMsg(m))
	}
	return nil
}

func validateMaxOutput(m *protocol.ModelEntry) error {
	if m.MaxOutputTokens < 0 {
		return fmt.Errorf(
			"catalog: model %q has a negative max_output_tokens — an output "+
				"cap is a token count, never a debt",
			m.ID,
		)
	}
	if m.MaxOutputTokens >= m.Context {
		return fmt.Errorf(
			"catalog: model %q sets max_output_tokens %d at or above its "+
				"context %d — the reply fits beside the prompt, inside the window",
			m.ID,
			m.MaxOutputTokens,
			m.Context,
		)
	}
	return nil
}

// validateTokSCeiling pins the plausibility ceiling's shape
// (#390): zero (absent) defers to the tier band, and a positive
// ceiling replaces it. A negative ceiling is refused — a rate is
// never negative. A ceiling below the tier's own floor is refused
// too: admission (#62) pins nodes at or above the floor, so a
// sub-floor ceiling flags every job that runs above it — the
// flood the quiet-when-unset posture guards against, read from
// the other side.
func validateTokSCeiling(m *protocol.ModelEntry) error {
	if m.TokSCeiling < 0 {
		return fmt.Errorf(
			"catalog: model %q has a negative tok_s_ceiling — the plausibility "+
				"ceiling is a rate, never a debt; zero (absent) defers to the tier band",
			m.ID,
		)
	}
	if t, ok := TierOf(m.TierMin); ok && m.TokSCeiling > 0 &&
		m.TokSCeiling < t.TokSMin {
		return fmt.Errorf(
			"catalog: model %q sets tok_s_ceiling %v below its tier's floor "+
				"%v — admission pins nodes at or above the floor, so a sub-floor "+
				"ceiling flags every job that runs above it",
			m.ID,
			m.TokSCeiling,
			t.TokSMin,
		)
	}
	return nil
}

func validateRates(m *protocol.ModelEntry) error {
	if m.Rates == nil || m.Rates.Challenge == nil {
		return nil
	}
	if p := m.Rates.Challenge; p.InPer1k < 0 || p.OutPer1k < 0 {
		return fmt.Errorf(
			"catalog: model %q has a negative challenge rate — groats per "+
				"K-token never pay members to spend",
			m.ID,
		)
	}
	return nil
}

func validateChallenge(m *protocol.ModelEntry) error {
	if m.Challenge == nil {
		return nil
	}
	if len(m.Challenge.References) == 0 {
		return fmt.Errorf(
			"catalog: model %q carries an empty challenge spec — references or nothing",
			m.ID,
		)
	}
	seen := make(map[string]bool, len(m.Challenge.References))
	for i := range m.Challenge.References {
		r := &m.Challenge.References[i]
		if r.Probe == "" {
			return fmt.Errorf(
				"catalog: model %q challenge reference %d has an empty probe id",
				m.ID,
				i,
			)
		}
		if len(r.Probe) > protocol.MaxChallengeIDLen {
			return fmt.Errorf(
				"catalog: model %q challenge reference %d probe id is %d bytes — the "+
					"cap is %d",
				m.ID,
				i,
				len(r.Probe),
				protocol.MaxChallengeIDLen,
			)
		}
		if seen[r.Probe] {
			return fmt.Errorf(
				"catalog: model %q challenge reference %q appears twice — one answer "+
					"key per probe",
				m.ID,
				r.Probe,
			)
		}
		seen[r.Probe] = true
		if r.Canary != "" == (len(r.Logprobs) > 0) {
			return fmt.Errorf(
				"catalog: model %q challenge reference %q names both evidences or "+
					"neither — a canary's text or a logprob profile, never both",
				m.ID,
				r.Probe,
			)
		}
		if len(r.Logprobs) > protocol.MaxChallengeTokens {
			return fmt.Errorf(
				"catalog: model %q challenge reference %q carries %d logprobs — the "+
					"cap is the probe token cap %d",
				m.ID,
				r.Probe,
				len(r.Logprobs),
				protocol.MaxChallengeTokens,
			)
		}
	}
	return nil
}

// Load reads and validates the catalog file at path. A nil logger
// discards. Retired manifest blocks (#536) are stripped with a
// warning per affected entry, not refused (#563): the state file
// is the founder's, the fields are dead, and the hall serves
// declared facts while the founder strips the file by hand. The
// strict half stays: what comes back validates, and Sign and
// Verify still refuse a populated block.
func Load(path string, log *slog.Logger) (Document, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Document{}, fmt.Errorf("catalog: %s: %w", path, err)
	}
	var d Document
	if err := json.Unmarshal(b, &d); err != nil {
		return Document{}, fmt.Errorf("catalog: %s: %w", path, err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	stripRetiredBlocks(&d, log)
	if err := Validate(d); err != nil {
		return Document{}, fmt.Errorf("catalog: %s: %w", path, err)
	}
	return d, nil
}

// Signed is the publishable catalog: the document's version and
// manifests in the wire's Catalog shape, plus the guild key's
// signature over both. What Sign mints, Verify checks, and the hub
// publishes — one shape end to end.
type Signed struct {
	Version   int
	Catalog   protocol.Catalog
	Signature string // SigPrefix + base64
}

// signedDoc is the canonical signing domain: exactly the fields of
// a catalog.update frame the signature must cover — the version (a
// replay cannot relabel content at another version) and the whole
// catalog body (a tampered file hash, price, or tier fails) —
// encoded as one deterministic JSON object. encoding/json emits
// struct fields in declaration order and the catalog holds no
// maps, so the encoding is stable; the signer here and a verifier
// anywhere that walks the same field order agree on the bytes.
type signedDoc struct {
	CatalogVersion int              `json:"catalog_version"`
	Catalog        protocol.Catalog `json:"catalog"`
}

func canonical(version int, c protocol.Catalog) ([]byte, error) {
	return json.Marshal(signedDoc{CatalogVersion: version, Catalog: c})
}

func publishable(models []protocol.ModelEntry) []protocol.ModelEntry {
	out := make([]protocol.ModelEntry, len(models))
	for i, m := range models {
		out[i] = m
		out[i].Challenge = nil
	}
	return out
}

// Sign validates the document and signs its canonical form with
// the guild key. The signature is SigPrefix + base64 — §4's wire
// shape. The signed body is the publishable view: references
// stripped (#92), rates and every other public field intact.
func Sign(d Document, key ed25519.PrivateKey) (Signed, error) {
	if err := Validate(d); err != nil {
		return Signed{}, err
	}
	if len(key) != ed25519.PrivateKeySize {
		return Signed{}, fmt.Errorf(
			"catalog: signing key is %d bytes, want %d — not an ed25519 private key",
			len(key),
			ed25519.PrivateKeySize,
		)
	}
	cat := protocol.Catalog{Models: publishable(d.Models)}
	b, err := canonical(d.Version, cat)
	if err != nil {
		return Signed{}, fmt.Errorf("catalog: canonical encode: %w", err)
	}
	sig := ed25519.Sign(key, b)
	return Signed{
		Version:   d.Version,
		Catalog:   cat,
		Signature: SigPrefix + base64.StdEncoding.EncodeToString(sig),
	}, nil
}

// Verify checks a Signed against the guild's public key: the
// signature must be a well-formed ed25519 signature over the
// canonical form of exactly this version and catalog, and the body
// must carry no manifest — an entry that still populates files or
// artifacts is a pre-collapse catalog, refused whole whatever its
// signature says (#536). A tampered body, a moved version, an
// unsigned catalog, the wrong key, or a manifest left in the file
// fails — the round trip Sign → Verify is what this issue pins;
// the daemon's verify-before-load lands the same check on the
// receiving side. The manifest refusal is the transition window's
// other half: a new daemon on an old hall whose catalog still
// names weights refuses the body and delists, and the window
// closes when the hall upgrades and re-signs. Documented, not
// prevented.
func Verify(s Signed, pub ed25519.PublicKey) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf(
			"catalog: public key is %d bytes, want %d — not an ed25519 public key",
			len(pub),
			ed25519.PublicKeySize,
		)
	}
	if !strings.HasPrefix(s.Signature, SigPrefix) {
		return fmt.Errorf(
			"catalog: signature is not %s-prefixed — unsigned or foreign "+
				"(PROTOCOL.md §4)",
			SigPrefix,
		)
	}
	raw, err := base64.StdEncoding.DecodeString(
		strings.TrimPrefix(s.Signature, SigPrefix),
	)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return fmt.Errorf("catalog: signature is not an ed25519 signature")
	}
	b, err := canonical(s.Version, s.Catalog)
	if err != nil {
		return fmt.Errorf("catalog: canonical encode: %w", err)
	}
	if !ed25519.Verify(pub, b, raw) {
		return fmt.Errorf(
			"catalog: signature does not verify — tampered catalog or wrong key",
		)
	}
	for i := range s.Catalog.Models {
		if err := validateNoBytes(&s.Catalog.Models[i]); err != nil {
			return err
		}
	}
	return nil
}

// signedChallengeDoc is the challenge dispatch's canonical signing
// domain (§9): the set's identity, the model it probes, and the
// probes themselves — exactly the fields a tampered set would
// change, and none of the transport's (the envelope's mid and ts
// move per send). The encoding is deterministic the same way the
// catalog's is: struct fields in declaration order, no maps.
// ChallengeProbe carries ChatMessage values, whose unknown-field
// preservation re-emits map keys in sorted order, so a set signed
// by the guildhall verifies byte-for-byte at any daemon that runs
// this package.
type signedChallengeDoc struct {
	Challenge string                    `json:"challenge"`
	Model     string                    `json:"model"`
	Probes    []protocol.ChallengeProbe `json:"probes"`
}

func challengeCanonical(d *protocol.ChallengeDispatch) ([]byte, error) {
	return json.Marshal(
		signedChallengeDoc{
			Challenge: d.Challenge,
			Model:     d.Model,
			Probes:    d.Probes,
		},
	)
}

// SignChallenge validates the set's shape and signs its canonical
// form with the guild key, returning the SigPrefix-prefixed
// signature the dispatch's signature field carries. The guildhall
// calls this at rotation time (#90); a set past ValidateChallenge
// is refused here, before a signature can bless it.
func SignChallenge(
	d *protocol.ChallengeDispatch,
	key ed25519.PrivateKey,
) (string, error) {
	if err := protocol.ValidateChallenge(d); err != nil {
		return "", err
	}
	if len(key) != ed25519.PrivateKeySize {
		return "", fmt.Errorf(
			"catalog: signing key is %d bytes, want %d — not an ed25519 private key",
			len(key),
			ed25519.PrivateKeySize,
		)
	}
	b, err := challengeCanonical(d)
	if err != nil {
		return "", fmt.Errorf("catalog: canonical encode: %w", err)
	}
	sig := ed25519.Sign(key, b)
	return SigPrefix + base64.StdEncoding.EncodeToString(sig), nil
}

// VerifyChallenge checks a dispatch's signature against the guild
// key's public half — the same pinned key catalogs verify under,
// so one trust root covers both artifacts a node acts on. A
// tampered probe list, a re-labeled set, or a foreign key fails;
// the daemon refuses the set whole and answers nothing.
func VerifyChallenge(
	d *protocol.ChallengeDispatch,
	pub ed25519.PublicKey,
) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf(
			"catalog: public key is %d bytes, want %d — not an ed25519 public key",
			len(pub),
			ed25519.PublicKeySize,
		)
	}
	if !strings.HasPrefix(d.Signature, SigPrefix) {
		return fmt.Errorf(
			"catalog: challenge signature is not %s-prefixed — unsigned or foreign "+
				"(PROTOCOL.md §9)",
			SigPrefix,
		)
	}
	raw, err := base64.StdEncoding.DecodeString(
		strings.TrimPrefix(d.Signature, SigPrefix),
	)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return fmt.Errorf(
			"catalog: challenge signature is not an ed25519 signature",
		)
	}
	b, err := challengeCanonical(d)
	if err != nil {
		return fmt.Errorf("catalog: canonical encode: %w", err)
	}
	if !ed25519.Verify(pub, b, raw) {
		return fmt.Errorf(
			"catalog: challenge signature does not verify — tampered set or wrong key",
		)
	}
	return nil
}
