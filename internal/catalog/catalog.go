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
// The split of duties: the Service here loads, validates, and signs
// the document and watches the file for the founder's edits; the
// hub publishes the signed snapshot (welcome's catalog_version, §1;
// catalog.update on connect and on change, §4); the relay reads
// prices and plausibility bands from the manifest entries — the
// seams #34 and #36 stood in for. The daemon's half — verify the
// signature and every file hash before loading — is the next
// issue; here the signature is minted and round-trip-verified in
// tests.
//
// Curation anchors: tier_min draws from the tier table below, and
// the Artifacts container sets (#89) are the formats the guild
// stands behind — gguf, rad, safetensors, exl2, exl3, and nvfp4,
// the containers the
// members' engines load (#110: the guild curates model identities,
// never engines).
package catalog

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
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
// of the table's classes, and every model is content-addressed —
// through its top-level files, through its attached containers
// (#89), or both. A top-level file names a 64-hex sha256, a size,
// and a source; a container set carries the same per-file contract
// minus the URL (attached sets are hashed where they lie, never
// fetched). The entry's minimum routing rung (#118), when set, must
// be a ladder rung word, and the reasoning budget hint (#114), when
// set, fits the entry's own context. The point is the same as
// identity's file loader: a bad catalog fails at startup, loudly,
// not at the first node that trusts it.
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
			validateFiles, validateArtifacts, validateRates,
			validateChallenge, validateAssuranceMin, validateMaxOutput,
		} {
			if err := check(m); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateAssuranceMin checks one manifest's minimum routing rung
// (#118): empty names no requirement beyond the moot's policy floor,
// and a present value must be a ladder rung word. An unknown word
// would floor the entry below every slot forever — the defensive
// read a hand-rolled catalog gets — but a founder's file is
// curation, not the wire: a typo should fail at load, loudly, not
// sit unroutable in silence.
func validateAssuranceMin(m *protocol.ModelEntry) error {
	switch m.AssuranceMin {
	case "", protocol.AssuranceDeclared,
		protocol.AssuranceChallengeVerified,
		protocol.AssuranceHashVerified:
		return nil
	}
	return fmt.Errorf(
		"catalog: model %q names assurance_min %q — not one of the ladder's "+
			"rungs (declared, challenge-verified, hash-verified)",
		m.ID,
		m.AssuranceMin,
	)
}

// validateMaxOutput checks one manifest's output cap (#236): a
// negative value is a typo — a cap is a count — and a cap at or
// above the entry's context is nonsense: the reply is generated
// tokens, and generation fits the window the entry declares, with
// room left beside the prompt. Zero is absent (the omitempty
// contract): an entry that names no cap lets clients fall back to
// their own constant.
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

// validateRates checks one manifest's per-rung pricing (#92): an
// override, when set, is a non-negative price like the base —
// negative groats pay members to spend, whichever rung they sit
// on. The struct's absent fields serve the base price; nothing
// here demands any override exist.
func validateRates(m *protocol.ModelEntry) error {
	if m.Rates == nil {
		return nil
	}
	for name, p := range map[string]*protocol.Price{
		"challenge": m.Rates.Challenge,
		"hash":      m.Rates.Hash,
	} {
		if p == nil {
			continue
		}
		if p.InPer1k < 0 || p.OutPer1k < 0 {
			return fmt.Errorf(
				"catalog: model %q has a negative %s rate — groats per K-token never "+
					"pay members to spend",
				m.ID,
				name,
			)
		}
	}
	return nil
}

// validateChallenge checks one manifest's answer key (#92): probe
// ids well-formed and unique, exactly one evidence kind per
// reference, and a logprob profile no longer than the wire's probe
// token cap — a capture can never carry more than
// MaxChallengeTokens tokens, so a longer reference is a curation
// typo, not a tolerance question.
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

// validateArtifacts checks one manifest's attached containers
// (#89): each names a known format, no format appears twice, and
// the file count is one the format can hold — a GGUF container is
// one file, a .rad container is one file, and the snapshot formats
// (safetensors, exl2, exl3, nvfp4) carry at least one file: the
// index plus its shards, or a single bare shard. Per-file rules are
// files[]'s, minus the URL: an attached set is hashed where it
// lies, never fetched, so the guild records no transport promise
// it does not keep.
func validateArtifacts(m *protocol.ModelEntry) error {
	formats := make(map[string]bool, len(m.Artifacts))
	for k := range m.Artifacts {
		a := &m.Artifacts[k]
		switch a.Format {
		case protocol.ContainerGGUF,
			protocol.ContainerRad,
			protocol.ContainerSafetensors,
			protocol.ContainerEXL2,
			protocol.ContainerEXL3,
			protocol.ContainerNVFP4:
			if formats[a.Format] {
				return fmt.Errorf(
					"catalog: model %q carries two %s artifact sets — one set per format, "+
						"or the hash rung's verdict is ambiguous",
					m.ID,
					a.Format,
				)
			}
			formats[a.Format] = true
		default:
			return fmt.Errorf(
				"catalog: model %q names artifact format %q — the containers the guild "+
					"stands behind are gguf, rad, safetensors, exl2, exl3, and nvfp4",
				m.ID,
				a.Format,
			)
		}
		switch a.Format {
		case protocol.ContainerGGUF, protocol.ContainerRad:
			if len(a.Files) != 1 {
				return fmt.Errorf(
					"catalog: model %q carries %d files in its %s set — a container is one "+
						"file",
					m.ID,
					len(a.Files),
					a.Format,
				)
			}
		default:
			if len(a.Files) == 0 {
				return fmt.Errorf(
					"catalog: model %q carries no files in its %s set — a "+
						"manifest is content-addressed or it is nothing",
					m.ID,
					a.Format,
				)
			}
		}
		if err := protocol.ValidateMarkerSet(a.Format, a.Files); err != nil {
			return fmt.Errorf("catalog: model %q: %w", m.ID, err)
		}
		for j := range a.Files {
			if err := validateFile(m.ID, j, &a.Files[j], false); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateFiles checks one manifest's files: at least one shard,
// each named, hashed as 64 hex characters, sized, and sourced. An
// entry content-addressed through its containers alone (#89 — a
// proposal-blessed entry, §11) carries no top-level files: the
// empty-files check only fires when the artifacts are empty too.
// A files[] line that does exist keeps the source contract — the
// guild names a source or names no file.
func validateFiles(m *protocol.ModelEntry) error {
	if len(m.Files) == 0 {
		if len(m.Artifacts) > 0 {
			return nil
		}
		return fmt.Errorf(
			"catalog: model %q has no files — a manifest is content-addressed or it "+
				"is nothing",
			m.ID,
		)
	}
	for j := range m.Files {
		if err := validateFile(m.ID, j, &m.Files[j], true); err != nil {
			return err
		}
	}
	return nil
}

// validateFile checks one content-addressed line — files[]'s and
// artifact sets' alike. urlRequired is files[]'s contract: the
// daemon fetches what the guild blesses and hashes what lands. An
// attached set is hashed where it lies, so its url stays optional.
// The name is held to ValidShardName here, guild-side: a name the
// whole fleet would refuse at verify time is a signature wasted.
func validateFile(
	id string,
	j int,
	f *protocol.ModelFile,
	urlRequired bool,
) error {
	if err := ValidShardName(f.Name); err != nil {
		return fmt.Errorf("catalog: model %q file %d: %w", id, j, err)
	}
	if !IsSha256Hex(f.SHA256) {
		return fmt.Errorf(
			"catalog: model %q file %q sha256 %q is not 64 hex characters",
			id,
			f.Name,
			f.SHA256,
		)
	}
	if f.Bytes <= 0 {
		return fmt.Errorf(
			"catalog: model %q file %q has bytes %d — a shard has a size",
			id,
			f.Name,
			f.Bytes,
		)
	}
	if urlRequired && f.URL == "" {
		return fmt.Errorf(
			"catalog: model %q file %q has no url — the daemon needs a source to "+
				"fetch and hash against",
			id,
			f.Name,
		)
	}
	return nil
}

// ValidShardName is the manifest file-name rule (protocol's
// ValidateShardName): any name that is not a bare file name is
// refused — separators would walk out of the weights directory
// through filepath.Join (the drive colon included, on the windows
// build), and NUL or newline would forge the manifest digest's
// field and record separators. The rule lives in protocol because
// both ends need it: Validate refuses such a name before the guild
// signs it, and the daemon re-checks at verify time — the signature
// is trusted for who said a thing, not for how it was spelled. The
// proposal path (§11) holds the same line.
func ValidShardName(name string) error {
	return protocol.ValidateShardName(name)
}

// IsSha256Hex reports whether s is a bare sha256 hex digest — §4's
// files[].sha256 shape (64 hex characters, case-insensitive; the
// capacity ad's digest carries the "sha256:" prefix, the manifest
// does not). The check is protocol's IsSha256: one rule, shared by
// the catalog validation here, the daemon's verify-time re-check,
// and the proposal path (§11).
func IsSha256Hex(s string) bool {
	return protocol.IsSha256(s)
}

// Load reads and validates the catalog file at path.
func Load(path string) (Document, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Document{}, fmt.Errorf("catalog: %s: %w", path, err)
	}
	var d Document
	if err := json.Unmarshal(b, &d); err != nil {
		return Document{}, fmt.Errorf("catalog: %s: %w", path, err)
	}
	if err := Validate(d); err != nil {
		return Document{}, fmt.Errorf("catalog: %s: %w", path, err)
	}
	return d, nil
}

// LoadPrivateKey reads the guild's catalog signing key: an ed25519
// private key in PKCS#8 PEM (DESIGN: one guild key, one trust
// root). The key is a bearer-grade secret, so the file follows the
// tokens file's discipline: owner-only. A looser mode is refused
// here, at startup, where the operator sees it — a key the whole
// machine can read is a trust root anyone can borrow. Stat follows
// symlinks, so a link to a 0600 key passes the check, and a
// stat→read gap exists — the phase-0 posture is a local,
// single-operator file; a stricter key source (an agent, a KMS) is
// a later concern.
func LoadPrivateKey(path string) (ed25519.PrivateKey, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf(
			"catalog: key %s is mode %04o — a bearer-grade secret is owner-only "+
				"(chmod 600)",
			path,
			st.Mode().Perm(),
		)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	return parsePrivateKey(path, b)
}

// parsePrivateKey decodes the PEM and the PKCS#8 inside it.
func parsePrivateKey(path string, b []byte) (ed25519.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf(
			"catalog: key %s is not a PEM PRIVATE KEY (openssl genpkey -algorithm "+
				"ed25519, or guildhall catalog keygen)",
			path,
		)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	ed, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf(
			"catalog: key %s holds a %T key, want ed25519",
			path,
			k,
		)
	}
	return ed, nil
}

// LoadPublicKey reads the guild key's public half: an ed25519
// public key in PKIX PEM — the half GenerateKey prints and the
// founder pins where members verify. This is the daemon's half of
// the trust root (the verify-before-load issue): a node that pins
// this file refuses every catalog the matching private key did not
// sign. Mode is not checked — a public key is not a secret; it may
// sit world-readable where the token files may not.
func LoadPublicKey(path string) (ed25519.PublicKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	ed, err := ParsePublicKey(b)
	if err != nil {
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	return ed, nil
}

// ParsePublicKey checks a key body in memory: PEM, PKIX, ed25519.
// It is LoadPublicKey's parse without the file — `guild attach`
// checks the hall's release-route reply before it pins, and the
// daemon checks the pinned file with the same code, so a body
// passes one exactly when it passes the other.
func ParsePublicKey(b []byte) (ed25519.PublicKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "PUBLIC KEY" {
		return nil, errors.New(
			"not a PEM PUBLIC KEY (the half 'guildhall catalog keygen' prints)",
		)
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ed, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("holds a %T key, want ed25519", k)
	}
	return ed, nil
}

// GenerateKey mints a fresh guild signing key: the private half at
// path (PKCS#8 PEM, created exclusively at 0600), the public half
// returned as PEM — the founder pins the public key where members
// verify catalogs, and the daemon's verify-before-load issue reads
// it next. The create is O_EXCL, so the existing-file refusal is
// the filesystem's, not a stat-and-hope race: two simultaneous
// mints cannot both win, and a key that appears between check and
// write cannot be clobbered. A truncated key from a crash mid-write
// fails LoadPrivateKey's parse at the next boot — loud, and the
// operator regenerates. Rotation is a deliberate move (take the old
// key aside first).
func GenerateKey(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf(
				"catalog: key %s already exists — the guild key is the trust root; "+
					"rotate deliberately, not by accident",
				path,
			)
		}
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("catalog: keygen: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("catalog: keygen: %w", err)
	}
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if _, err := f.Write(privPEM); err != nil {
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return nil, fmt.Errorf("catalog: key %s: %w", path, err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("catalog: keygen: %w", err)
	}
	return pem.EncodeToMemory(
		&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER},
	), nil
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

// canonical returns the signed domain's bytes for a version and
// catalog.
func canonical(version int, c protocol.Catalog) ([]byte, error) {
	return json.Marshal(signedDoc{CatalogVersion: version, Catalog: c})
}

// publishable strips the answer key from the entries (#92): the
// signed catalog — and every view a node or client sees — carries
// no challenge references. A node holding the answers could
// special-case the probes, and the rung's evidence dies with it.
// The founder's file keeps them; the Service's private view
// answers the scheduler's seam from it.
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
// canonical form of exactly this version and catalog. A tampered
// body, a moved version, an unsigned catalog, or the wrong key
// fails — the round trip Sign → Verify is what this issue pins;
// the daemon's verify-before-load lands the same check on the
// receiving side.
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

// challengeCanonical returns the signed domain's bytes for a
// dispatch.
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
