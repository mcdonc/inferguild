// Package verify is the daemon's half of the trust boundary
// (issue #43, DESIGN: "The daemon loads only what it can verify"):
// it receives the guildhall's signed catalog, checks the ed25519
// signature against the pinned guild key, and answers, per model,
// the declared facts the node may advertise and serve (§4's
// entry gate and #147's word checks).
//
// The refusal rules are fail-closed: an unsigned, tampered,
// wrong-key, or version-regressing catalog is refused whole (the
// last accepted one stays in force); a model with no catalog entry,
// or a config whose claimed words contradict the entry's, is never
// verified — never advertised, never resolvable for a job. No code
// path serves guild-routed traffic the accepted catalog does not
// vouch for; the engine supervisor consults this store at every
// gate (advertisement, job resolution).
//
// The lane is one lane (#539): the store hashes nothing. The
// catalog's word is the whole claim — the id is cataloged, the
// member stands behind what their engine loaded — and every
// verified model answers the declared rung with an empty digest.
// The checks are pure word comparisons, so SetCatalog applies its
// snapshot synchronously: there is no worker pass to schedule, and
// an accepted snapshot is answering before the call returns.
package verify

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// ModelLoc is one configured model's declared facts — the on-disk
// half of engine.ModelSpec, translated by main. Every model is
// attached (#110): the engine holds the weights, and there is no
// local artifact to fetch or hash. Quant and Context are the
// config's claimed serving facts (#147): the words the word check
// compares against the signed entry's. Empty and zero claim
// nothing — the entry's word then governs alone.
type ModelLoc struct {
	ID string
	// Quant and Context are the config's claimed serving facts
	// (#147): the words the word check compares against the signed
	// entry's. Empty and zero claim nothing — a model the catalog
	// already carries needs neither, and the entry's word then
	// governs alone.
	Quant   string
	Context int
}

// Config tunes a Store. KeyPath is required — a node that cannot
// verify refuses every model, and one with no pinned key could
// never verify anything, so New fails at startup where the operator
// sees it (the tokens-file discipline: a misconfiguration fails
// loudly, not at the first routed job).
type Config struct {
	KeyPath string // the guild key's public half, PKIX PEM (required)
	Models  []ModelLoc
	Log     *slog.Logger // default: discard (main installs one)
}

// Store is the verified-catalog state: the accepted snapshot's
// per-model verification results, the change broadcast the engine
// supervisor waits on, and the entries map the proposal lane reads.
// Create with New; feed with SetCatalog (the dial session's
// catalog.update handler); read with Verified and Cataloged.
type Store struct {
	cfg Config
	log *slog.Logger
	pub ed25519.PublicKey

	mu      sync.Mutex
	gen     uint64        // bumps when the verified set moves
	waitCh  chan struct{} // closed-and-replaced on each set move
	version int           // the accepted catalog's version; 0: none
	// the accepted snapshot's signature (same-version detection)
	signature string
	verified  map[string]verification // id → the ad's rung
	// the accepted snapshot's entries, by id — the proposal lane's
	// read (#119): which ids the hall's Book of Rates already
	// carries, so a node proposes only what is missing.
	entries map[string]protocol.ModelEntry
}

// verification is one model's passing result: the ad's rung. It is
// always the declared rung (#539): the catalog's word is the whole
// claim, and the digest is always empty. The field stays named for
// the rung the ad claims — the challenge rung (#79's ladder) is
// what can raise it later.
type verification struct {
	assurance string
}

// New loads the pinned guild key. No catalog is accepted yet —
// Verified fails for every model until the first signature-checked
// catalog lands.
func New(cfg Config) (*Store, error) {
	if cfg.KeyPath == "" {
		return nil, fmt.Errorf(
			"verify: no guild key pinned — name one with --catalog-key " +
				"(default <state>/catalog.pub, the half guild attach pins); " +
				"a node that cannot verify serves nothing",
		)
	}
	pub, err := catalog.LoadPublicKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Store{
		cfg:    cfg,
		log:    cfg.Log,
		pub:    pub,
		waitCh: make(chan struct{}),
	}, nil
}

// SetCatalog accepts or refuses one full catalog snapshot (§4's
// catalog.update payload). The signature is checked here, against
// the pinned key, and the version against monotonicity — an
// unsigned catalog, a tampered body, one from an unknown key, a
// version regression, or the same version with different bytes is
// refused whole: the previously accepted catalog stays in force,
// and no entry of the refused one is trusted.
//
// An accepted snapshot is applied before the call returns: every
// configured model's word check runs against the snapshot's
// entries, and the verified set moves under the lock. The checks
// are pure comparisons — nothing here can hold the session's read
// loop, which is why no worker pass schedules them (#539). The
// gate and the apply share one mu hold — the word checks touch no
// store state — so a second SetCatalog blocks until the first
// finished: an older accepted snapshot can never land after a
// newer one and roll the verified set back, whatever the callers'
// discipline. The per-model refusal lines log inside the hold:
// bounded, one per configured model, and the sink never re-enters
// the store.
func (s *Store) SetCatalog(
	version int,
	cat protocol.Catalog,
	signature string,
) error {
	signed := catalog.Signed{
		Version:   version,
		Catalog:   cat,
		Signature: signature,
	}
	if err := catalog.Verify(signed, s.pub); err != nil {
		s.log.Warn("catalog refused",
			"catalog_version", version, "models", len(cat.Models), "err", err)
		return err
	}

	s.mu.Lock()
	refuse := ""
	switch {
	case version < 1:
		refuse = "catalog versions start at 1"
	case s.version > version:
		refuse = fmt.Sprintf(
			"version %d is behind the accepted %d — regression",
			version,
			s.version,
		)
	case s.version == version && s.signature != signature:
		refuse = fmt.Sprintf(
			"version %d already accepted with different bytes",
			version,
		)
	}
	var served, refused []string
	if refuse == "" {
		entries := make(map[string]protocol.ModelEntry, len(cat.Models))
		for _, m := range cat.Models {
			entries[m.ID] = m
		}
		verified := make(map[string]verification, len(s.cfg.Models))
		for _, loc := range s.cfg.Models {
			if err := checkWords(loc, entries); err != nil {
				s.log.Info("model not verified; it will not load or advertise",
					"model", loc.ID, "catalog_version", version, "reason", err)
				refused = append(refused, loc.ID)
				continue
			}
			verified[loc.ID] = verification{
				assurance: protocol.AssuranceDeclared,
			}
			served = append(served, loc.ID)
		}
		if !sameVerified(s.verified, verified) {
			s.gen++
		}
		s.verified = verified
		s.entries = entries
		s.version, s.signature = version, signature
		close(s.waitCh)
		s.waitCh = make(chan struct{})
	}
	s.mu.Unlock()

	if refuse != "" {
		err := errors.New(refuse)
		s.log.Warn("catalog refused",
			"catalog_version", version, "models", len(cat.Models), "err", err)
		return err
	}
	s.log.Info("catalog verified",
		"catalog_version", version, "models", len(cat.Models),
		"verified", strings.Join(served, ","),
		"refused", strings.Join(refused, ","))
	return nil
}

// Cataloged reports the accepted catalog's entry for model — the
// proposal lane's gate (#119) and the collapse guard's comparison
// (#206). A model the catalog carries is never proposed again.
func (s *Store) Cataloged(model string) (protocol.ModelEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[model]
	return e, ok
}

// checkWords compares one configured model's claimed words against
// the accepted entry's (#147). A contradiction refuses the model:
// the entry's words are the routing contract the founder blessed,
// and the member's config is the claim those words police. Empty
// and zero claim nothing.
func checkWords(
	loc ModelLoc,
	entries map[string]protocol.ModelEntry,
) error {
	entry, ok := entries[loc.ID]
	if !ok {
		return fmt.Errorf("no catalog entry")
	}
	if loc.Context > 0 && entry.Context > 0 &&
		loc.Context != entry.Context {
		return fmt.Errorf(
			"config claims context %d but the entry says %d — the words "+
				"contradict, and the model does not serve (#147): put the "+
				"entry's number in the config, or ask the founder to re-bless",
			loc.Context,
			entry.Context,
		)
	}
	if loc.Quant != "" && entry.Quant != "" &&
		!strings.EqualFold(loc.Quant, entry.Quant) {
		return fmt.Errorf(
			"config claims quant %s but the entry says %s — the words "+
				"contradict, and the model does not serve (#147): put the "+
				"entry's word in the config, or ask the founder to re-bless",
			loc.Quant,
			entry.Quant,
		)
	}
	return nil
}

// Verified reports model's verification: the assurance rung the
// advertisement claims (#84) — always the declared rung, the
// catalog's word being the whole claim (#539) — and whether the
// model is verified at all. The digest is always empty: nothing was
// hashed, and no artifact is named. False for a model with no
// accepted catalog entry or a word contradiction.
func (s *Store) Verified(
	model string,
) (digest, assurance string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.verified[model]
	if !ok {
		return "", "", false
	}
	return "", v.assurance, true
}

// PublicKey returns the pinned guild key's public half — the key
// catalogs verify under. The challenge runner verifies dispatch
// signatures against the same key (#91): one trust root covers
// both artifacts a node acts on.
func (s *Store) PublicKey() ed25519.PublicKey { return s.pub }

// Generation is the current verification generation: the wait
// token for Wait. A generation passes when an accepted catalog
// moves the verified set.
func (s *Store) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// Wait blocks until the generation passes gen or ctx ends. True
// means re-check Verified. The engine supervisor's probe waits
// here, so a catalog arriving mid-run flips the advertisement
// without a restart. The close-and-replace broadcast is pause.go's
// wake channel shape: one close wakes every waiter.
func (s *Store) Wait(ctx context.Context, gen uint64) bool {
	return s.await(ctx, func() bool { return s.gen > gen })
}

// await loops on check until it passes or ctx ends. The predicate
// and the wake channel are read under one mu hold, so a SetCatalog
// that lands between the two cannot close a channel await has
// already moved past and leave it waiting on the replacement
// (#479). check runs with mu held: it reads the store's fields and
// must not take mu or block.
func (s *Store) await(ctx context.Context, check func() bool) bool {
	for {
		s.mu.Lock()
		done := check()
		ch := s.waitCh
		s.mu.Unlock()
		if done {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ch:
		}
	}
}

// sameVerified compares two verified sets for content equality —
// the moved test under the lock. Rungs name the outcome; a refusal
// list change shows up as an id gaining or losing its entry. The
// assurance term is defensive today: every pass answers declared,
// so no set can move it within one store — the term exists for the
// challenge rung (#79's ladder), which will raise a model's rung
// when it lands. The catalog version is deliberately absent: a
// price edit republishes at a new version but changes no rung, so
// the gates' world did not move.
func sameVerified(a, b map[string]verification) bool {
	if len(a) != len(b) {
		return false
	}
	for id, va := range a {
		vb, ok := b[id]
		if !ok || va.assurance != vb.assurance {
			return false
		}
	}
	return true
}
