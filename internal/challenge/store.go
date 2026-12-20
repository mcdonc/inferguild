// Package challenge is the guildhall's half of §9 (#90): the
// behavioral probe sets the ladder's challenge rung (#79, #84) is
// built from. The Store holds the founder-curated probe file — per
// model, a pool of probe variants, each one dispatch's worth of
// fixed logprob prompts and canary questions — and signs the live
// set with the guild key, the same key and prefix as catalog.update
// (§4). The Scheduler keeps the sets moving: it rotates the live
// set id so a replayed answer lands nowhere, dispatches the current
// set to every active node advertising the model, and records the
// verdict a node's answer earns. The verdict mints the
// challenge-verified rung (§3): the relay reads it at dispatch, so
// a model routes above its ad's declared word only while its
// node's current challenge passes.
//
// The #90 verdict is structural. A set passes when it answers
// whole, every probe honest. The behavioral comparison against the
// catalog's reference profiles and the per-quant tolerance bands is
// #92's sharpening; the seams here (Store, Scheduler.Passing) are
// where it lands.
//
// Probes carry member-shaped content, so the logs in this package
// carry ids and counts only.
package challenge

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// setIDPrefix is the challenge field's identity prefix — §9's
// "ch_..." shape.
const setIDPrefix = "ch_"

// document is the founder-curated challenge file: a version and, per
// model, the pool of probe variants rotation cycles through. The
// file is guildhall-side material; only the signed set ever reaches
// a node, as §9's challenge.dispatch.
type document struct {
	Version int         `json:"version"`
	Models  []modelSets `json:"models"`
}

// modelSets is one model's probe pool. Each variant is one whole
// dispatch's probes; rotation advances to the next variant under a
// fresh set id.
type modelSets struct {
	Model    string                      `json:"model"`
	Variants [][]protocol.ChallengeProbe `json:"variants"`
}

// validate checks the curation invariants: a version from 1, at
// least one model, unique model ids, and every variant a set the
// wire would accept — ValidateChallenge is the same gate the
// guildhall applies before signing a set, so a bad probe fails at
// boot, loudly, not at the first dispatch.
func validate(d document) error {
	if d.Version < 1 {
		return fmt.Errorf(
			"challenges: version %d — the probe file is versioned from 1",
			d.Version,
		)
	}
	if len(d.Models) == 0 {
		return fmt.Errorf(
			"challenges: no models — a probe file with nothing to ask is nothing at all",
		)
	}
	seen := make(map[string]bool, len(d.Models))
	for _, m := range d.Models {
		if m.Model == "" {
			return fmt.Errorf("challenges: a model entry has an empty id")
		}
		if seen[m.Model] {
			return fmt.Errorf(
				"challenges: model %q appears twice — the verdict is keyed on the model id",
				m.Model,
			)
		}
		seen[m.Model] = true
		if len(m.Variants) == 0 {
			return fmt.Errorf(
				"challenges: model %q carries no variants — rotation needs a pool to cycle",
				m.Model,
			)
		}
		for i, v := range m.Variants {
			probe := protocol.ChallengeDispatch{
				Challenge: setIDPrefix + "load", Model: m.Model, Probes: v,
			}
			if err := protocol.ValidateChallenge(&probe); err != nil {
				return fmt.Errorf(
					"challenges: model %q variant %d: %w",
					m.Model,
					i,
					err,
				)
			}
		}
	}
	return nil
}

// StoreConfig tunes a Store. Path and Key are required, not defaulted: an
// unnamed probe file is a misconfiguration, and an unsigned set is
// refused by every daemon.
type StoreConfig struct {
	Path string // the founder-curated probe file (required)

	// Key is the guild key's private half — the same key that signs
	// the catalog. Rotation re-signs the live set with it.
	Key ed25519.PrivateKey

	Log *slog.Logger // default: discard (main installs one)
}

// Store is the guildhall's held probe file: loaded and validated at
// boot, and rotated — next variant, fresh set id, re-signed — on the
// scheduler's cadence. Create with Open; the Scheduler reads
// Current, the rotation loop calls Rotate.
type Store struct {
	log *slog.Logger
	key ed25519.PrivateKey

	mu   sync.Mutex
	sets map[string]*liveSet // model id → its pool and live set
}

// liveSet is one model's pool and its live variant. cur.Probes
// shares the variant's backing array: the store never mutates a
// published set, and a rotation replaces cur wholesale, so readers
// holding an old set keep stable bytes.
type liveSet struct {
	variants [][]protocol.ChallengeProbe
	index    int
	cur      protocol.ChallengeDispatch
}

// Open loads and validates the probe file and signs each model's
// live set. A bad file or a wrong-size key fails here — at boot,
// loudly, before any set could be dispatched.
func Open(cfg StoreConfig) (*Store, error) {
	if cfg.Path == "" {
		return nil, fmt.Errorf("challenges: no probe file named")
	}
	if len(cfg.Key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf(
			"challenges: signing key is %d bytes, want %d — not an ed25519 private key",
			len(cfg.Key),
			ed25519.PrivateKeySize,
		)
	}
	b, err := os.ReadFile(cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("challenges: %s: %w", cfg.Path, err)
	}
	var d document
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("challenges: %s: %w", cfg.Path, err)
	}
	if err := validate(d); err != nil {
		return nil, fmt.Errorf("challenges: %s: %w", cfg.Path, err)
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	s := &Store{
		log:  cfg.Log,
		key:  cfg.Key,
		sets: make(map[string]*liveSet, len(d.Models)),
	}
	for _, m := range d.Models {
		ls := &liveSet{variants: m.Variants}
		if ls.cur, err = s.signSet(m.Model, ls); err != nil {
			return nil, fmt.Errorf("challenges: model %q: %w", m.Model, err)
		}
		s.sets[m.Model] = ls
	}
	return s, nil
}

// signSet builds the signed dispatch for the live variant of ls: a
// fresh set id and the guild key's signature over the set's
// canonical form. The probes were validated at load, so the
// signing gate cannot fail on shape; the error returns cover the
// id mint and the key.
func (s *Store) signSet(
	model string,
	ls *liveSet,
) (protocol.ChallengeDispatch, error) {
	id, err := newSetID()
	if err != nil {
		return protocol.ChallengeDispatch{}, err
	}
	d := protocol.ChallengeDispatch{
		Challenge: id,
		Model:     model,
		Probes:    ls.variants[ls.index],
	}
	sig, err := catalog.SignChallenge(&d, s.key)
	if err != nil {
		return protocol.ChallengeDispatch{}, err
	}
	d.Signature = sig
	return d, nil
}

// newSetID mints a fresh rotation identity — §9's "ch_" prefix over
// random bytes. The id is what a replay trips on: results name the
// set they answer, and the store accepts only the id it has out.
func newSetID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("mint set id: %w", err)
	}
	return setIDPrefix + hex.EncodeToString(b), nil
}

// Current returns the live signed set for the model — the dispatch
// the scheduler sends and the verdict is keyed on. ok is false when
// the store holds no entry for the model: no set, no dispatch, no
// minted rung. The Probes slice is shared with the store; treat it
// as read-only.
func (s *Store) Current(model string) (protocol.ChallengeDispatch, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ls, ok := s.sets[model]
	if !ok {
		return protocol.ChallengeDispatch{}, false
	}
	return ls.cur, true
}

// Rotate advances every model to its next variant under a fresh set
// id, re-signed with the guild key. With one variant in the pool the
// probes repeat but the id does not: the fresh id alone lapses every
// verdict earned under the old set — no sweep needed, the id
// comparison is the lapse. Returns the number of sets rotated.
func (s *Store) Rotate() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	rotated := 0
	for model, ls := range s.sets {
		ls.index = (ls.index + 1) % len(ls.variants)
		d, err := s.signSet(model, ls)
		if err != nil {
			// Unreachable for load-validated probes; keep the old set
			// rather than publish an unsigned one.
			s.log.Error("challenge set rotation failed; the old set stands",
				"model", model, "err", err)
			ls.index = (ls.index - 1 + len(ls.variants)) % len(ls.variants)
			continue
		}
		ls.cur = d
		rotated++
	}
	return rotated
}

// Size is how many models the store covers — the boot line's count.
func (s *Store) Size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sets)
}
