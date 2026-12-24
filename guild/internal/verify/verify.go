// Package verify is the daemon's half of the trust boundary
// (issue #43, DESIGN: "The daemon loads only what it can verify"):
// it receives the guildhall's signed catalog, checks the ed25519
// signature against the pinned guild key, and — per model — checks
// the build floor, fetches any missing shard, hashes every shard
// against the manifest, and only then hands out the manifest digest
// the capacity advertisement carries (§3: models[].digest is the
// manifest digest of the exact verified artifact in memory).
//
// The refusal rules are §4's MUSTs, all fail-closed: an unsigned,
// tampered, wrong-key, or version-regressing catalog is refused
// whole (the last accepted one stays in force); a model with no
// catalog entry, a build floor above the pinned engine's build, a
// manifest name that is not a bare shard name, or one mismatched
// byte in one shard is never verified — never advertised, never
// spawned, never resolvable for a job. No code path serves
// guild-routed traffic from an unverified local file; the engine
// supervisor consults this store at every gate (advertisement,
// spawn, job resolution).
//
// The cost discipline: hashing is once per download, cached —
// never per request, never per heartbeat. Verified() is a pure
// cache read; the hash runs on the worker's catalog pass and only
// for files whose stat differs from the verified stamp. The stamp
// is kernel-managed identity (inode, ctime) plus size and mtime —
// a substituted file with a restored mtime still misses, because
// ctime moves with the write and cannot be set back.
//
// The cache outlives the process (#308): a pass banks its stamps
// to StampPath in the member-local state dir, and the next
// lifetime's first pass cache-hits the files the last one verified
// instead of re-hashing them. A stamp file that does not load —
// missing, unreadable, broken, or a future version — is a miss,
// never a refusal: the first pass simply hashes. A cache miss
// logs the work it is about to do (the model, the path, the byte
// count), so the window between "guildhall connected" and the
// model becoming routable names itself in the journal.
package verify

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// ModelLoc is where one configured model's weights live — the
// on-disk half of engine.ModelSpec, translated by main. Every model
// is attached (#110): the engine holds the weights. Two lanes:
//
//   - Plain attach: no local artifact exists, so nothing is fetched
//     or hashed. The model verifies at the declared rung (#84):
//     cataloged by the entry gate, advertised with the catalog's
//     word alone — no digest, no artifact — and routed only where
//     the guildhall's policy floor allows it. Never a fetch,
//     whatever the manifest names.
//   - Container (#89): the member declares which catalog container
//     their engine loads ("safetensors", "rad", "gguf") and Base
//     names the directory it lies in. Every file the signed set
//     names is hashed in place — never fetched (the engine already
//     holds the weights; fetched bytes would vouch for weights it
//     never loaded) — and the model verifies hash-verified with the
//     set's manifest digest.
type ModelLoc struct {
	ID string
	// the container lane: the directory the declared container's
	// files live in
	Base string
	// the catalog artifact set's format the engine loads (#89)
	Container string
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
	// default: streaming sha256; injectable so the cache test can count
	Hash HashFunc
	Log  *slog.Logger // default: discard (main installs one)
	// StampPath is where the stamp cache persists across restarts
	// (#308): the verified stamps each pass banks, written in the
	// member-local state dir — the daemon's writable home, which
	// the pinned key's own location does not always share (the
	// --catalog-key flag can point elsewhere). Empty means
	// memory-only — the shape the dev lanes use. A stamp file is a
	// claim that these bytes passed against this manifest hash, so
	// it is written under the same protection as the credential
	// files: atomic, 0600.
	StampPath string
}

// HashFunc hashes one file to its sha256 hex digest.
type HashFunc func(path string) (string, error)

// Store is the verified-catalog state: the trusted manifests, the
// per-model verification results (digest + assurance rung), the
// change broadcast the engine supervisor waits on, and the worker
// that runs each catalog's verification pass. Create with New; feed
// with SetCatalog (the dial session's catalog.update handler); read
// with Verified; wait with Wait.
type Store struct {
	cfg Config
	log *slog.Logger
	pub ed25519.PublicKey

	jobs chan catalogJob // the worker's queue: full snapshots, FIFO

	mu      sync.Mutex
	gen     uint64        // bumps when the verified set moves
	passes  uint64        // bumps when the worker finishes a pass
	waitCh  chan struct{} // closed-and-replaced on each pass end
	version int           // the accepted catalog's version; 0: none
	// the accepted snapshot's signature (same-version detection)
	signature string
	verified  map[string]verification // id → digest/stamps
	// loaded is the stamp cache read from StampPath at New: the
	// previous lifetime's verified stamps (#308). It is written
	// once, before the worker starts, and never moves again;
	// stamped() consults it beside the in-memory set, so the new
	// lifetime's first pass cache-hits the files the last one
	// banked. Empty when StampPath is unset or the file does not
	// load.
	loaded map[string]verification
	// the accepted snapshot's entries, by id — the proposal lane's
	// read (#119): which ids the hall's Book of Rates already
	// carries, so a node proposes only what is missing.
	entries map[string]protocol.ModelEntry

	hash HashFunc
}

// catalogJob is one accepted snapshot the worker must verify: the
// version and signature it was accepted under (apply re-checks them
// against the high-water — a job queued behind a newer acceptance
// is superseded, never applied) and the trusted manifests, by model
// id.
type catalogJob struct {
	version   int
	signature string
	entries   map[string]protocol.ModelEntry
}

// verification is one model's passing result: the ad's digest, the
// assurance rung the ad claims (#84), and the stamp each verified
// file carried — the cache key that keeps re-verification to
// changed files only. Digest is empty at the declared rung: the
// engine holds the weights, and there was nothing to hash. The
// container rung (#89) fills it: the bytes were hashed in place —
// the engine loads its own weights.
type verification struct {
	digest string
	// the ad's rung: hash-verified for a hashed container, declared
	// for a plain attach
	assurance string
	stamps    []fileStamp // parallel to the manifest's files
}

// fileStamp is one verified shard's kernel-managed identity — inode
// and ctime move when the file is written, and neither can be set
// back by the process that moved them — plus size, mtime, and the
// manifest hash the bytes verified against. A cache hit requires
// all six to match, which is what makes a substituted-and-restored
// file a miss. Honest residual: filesystems that aggregate
// same-tick writes to one ctime leave a window for a substitution
// landed inside the original write's tick — a stat cache is drift
// protection with a forgery cost, not attestation; the durable
// counters to a member substituting bytes on their own box live
// guildhall-side (the plausibility band, the later attestation
// half), not here.
type fileStamp struct {
	path  string
	ino   uint64
	ctime int64
	size  int64
	mtime int64
	want  string
}

// New loads the pinned guild key and starts the worker. No catalog
// is accepted yet — Verified fails for every model until the first
// signature-checked catalog lands and its pass completes.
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
	s := &Store{
		cfg:    cfg,
		log:    cfg.Log,
		pub:    pub,
		waitCh: make(chan struct{}),
		jobs:   make(chan catalogJob, 16),
		hash:   cfg.Hash,
	}
	if s.hash == nil {
		s.hash = HashFile
	}
	if cfg.StampPath != "" {
		s.loadStamps()
	}
	go s.work()
	return s, nil
}

// SetCatalog accepts or refuses one full catalog snapshot (§4's
// catalog.update payload). The signature is checked here, against
// the pinned key, and the version against monotonicity — an
// unsigned catalog, a tampered body, one from an unknown key, a
// version regression, or the same version with different bytes is
// refused whole: the previously accepted catalog stays in force,
// and no entry of the refused one is trusted.
//
// An accepted snapshot is handed to the worker, whose pass gates
// each configured model (entry present, build floor, shard hashes —
// the last cached by the stamps) and then applies the results: the
// verified set moves, the generation bumps, and every waiter — the
// supervisor's probe, the parked children — re-reads its gate. The
// pass runs off the session's read loop on purpose: a first
// download hashes gigabytes, and the hub's ping schedule must never
// wait on a shard.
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
	s.mu.Unlock()
	if refuse != "" {
		err := errors.New(refuse)
		s.log.Warn("catalog refused",
			"catalog_version", version, "models", len(cat.Models), "err", err)
		return err
	}

	entries := make(map[string]protocol.ModelEntry, len(cat.Models))
	for _, m := range cat.Models {
		entries[m.ID] = m
	}
	// The queue first, the high-water second: a snapshot that cannot
	// be queued (a full buffer) must not move the version forward —
	// the node would refuse everything older while never applying it.
	// The session's read loop serializes callers, so the gate above
	// and the record below cannot interleave.
	select {
	case s.jobs <- catalogJob{
		version: version, signature: signature, entries: entries,
	}:
	default:
		// The buffer holds full snapshots, which are small; it is sized
		// for a hub republishing on every human-paced catalog edit
		// while a multi-hour shard pass runs. Overflow is refused and
		// self-heals on the next republish.
		err := errors.New(
			"verification queue full — catalogs arriving faster than shards verify",
		)
		s.log.Warn("catalog refused",
			"catalog_version", version, "models", len(cat.Models), "err", err)
		return err
	}
	s.mu.Lock()
	// The high-water moves at acceptance: a newer snapshot's pass
	// may still be running (or queued), but anything older that
	// arrives from here on is a regression against it.
	s.version, s.signature = version, signature
	s.entries = entries
	s.mu.Unlock()
	return nil
}

// Cataloged reports the accepted catalog's entry for model — the
// proposal lane's gate (#119) and the collapse guard's comparison
// (#206). A model the catalog carries is never proposed again,
// whatever its pass says about its bytes. The entry's claimed quant
// and context are what a lane is measured against: an id cataloged
// at a different serving config is a collapsed variant, not a
// duplicate. The read is the acceptance snapshot, not the verified
// set: a model whose verification is still running is cataloged all
// the same.
func (s *Store) Cataloged(model string) (protocol.ModelEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[model]
	return e, ok
}

// work is the worker: one verification pass at a time, in arrival
// order — FIFO, so the latest snapshot always lands last.
func (s *Store) work() {
	for job := range s.jobs {
		s.apply(job)
	}
}

// apply runs one pass: every configured model's gate (entry, build
// floor, shard hashes — the last cached by the stamps), then the
// results under the lock. A job that the enqueue-time high-water
// has superseded (a newer snapshot was accepted while this one
// waited) is dropped before it can write state — FIFO means it
// would otherwise land last and roll the store back. The pass ends
// with a broadcast whether or not anything was applied: a move
// wakes the gates with new answers; a moveless pass tells the
// waiters nothing changed.
func (s *Store) apply(job catalogJob) {
	verified := make(map[string]verification, len(s.cfg.Models))
	var served, refused []string
	for _, loc := range s.cfg.Models {
		v, err := s.check(loc, job.entries)
		if err != nil {
			s.log.Info("model not verified; it will not load or advertise",
				"model", loc.ID, "catalog_version", job.version, "reason", err)
			refused = append(refused, loc.ID)
			continue
		}
		verified[loc.ID] = v
		served = append(served, loc.ID)
	}

	s.mu.Lock()
	superseded := job.version < s.version ||
		(job.version == s.version && job.signature != s.signature)
	if !superseded {
		if !sameVerified(s.verified, verified) {
			s.gen++
		}
		s.verified = verified
	}
	s.mu.Unlock()

	// The stamps are banked before the pass's completion broadcast:
	// a waiter woken by the broadcast — and a test that reads the
	// stamp file the moment WaitPass returns — finds the cache
	// already on disk. The write is small and atomic, and the
	// worker goroutine is this pass's alone.
	if !superseded {
		s.persistStamps(verified)
	}

	s.mu.Lock()
	s.passes++
	close(s.waitCh)
	s.waitCh = make(chan struct{})
	s.mu.Unlock()

	if superseded {
		s.log.Info("catalog pass superseded; results dropped",
			"catalog_version", job.version, "accepted_version", s.version)
		return
	}
	s.log.Info("catalog verified",
		"catalog_version", job.version, "models", len(job.entries),
		"verified", strings.Join(served, ","),
		"refused", strings.Join(refused, ","))
}

// check runs one model's full gate against the trusted manifests:
// the entry exists (an uncataloged model is never advertised, #79's
// intersection rule), the config's claimed serving facts agree with
// the entry's (#147's word check), and a declared container hashes
// clean in place (#89). An error names the leg, and the model stays
// unverified — graceful refusal, never a crash.
func (s *Store) check(
	loc ModelLoc,
	entries map[string]protocol.ModelEntry,
) (verification, error) {
	entry, ok := entries[loc.ID]
	if !ok {
		return verification{}, fmt.Errorf("no catalog entry")
	}
	if err := checkWords(loc, entry); err != nil {
		return verification{}, err
	}
	if loc.Container != "" {
		// The hash rung (#89): the set is hashed where it lies, so
		// the ad claims the byte guarantee over exactly the container
		// the member named. Attached sets never fetch (verifyContainer's
		// rule).
		return s.verifyContainer(loc, entry)
	}
	// The declared rung (#84, #79's ladder): the engine holds the
	// weights, so there is no artifact to fetch or hash. The
	// catalog's word is the whole claim — the id is cataloged (the
	// gate above), the member stands behind what their engine
	// loaded — and the advertisement says so: no digest, no artifact,
	// assurance declared. Whether such a model routes at all is the
	// guildhall's policy floor's call, not this gate's: the rung
	// exists so a declared-only node can exist, and the floor is
	// what keeps it out of jobs that policy refuses it.
	return verification{assurance: protocol.AssuranceDeclared}, nil
}

// checkWords compares the config's claimed serving facts against
// the signed entry's (#147): the founder blessed an identity with
// serving facts, and a config that contradicts it does not serve —
// the model refuses at the pass, exactly as a hash mismatch does,
// and the pass's refusal log names both words. Fail-closed at the
// source: the claim is policed where it is made, not at some later
// hop.
//
// Only a word both sides state is compared. The config's word
// claims a fact and the entry's blesses one; an absent quant or a
// zero context on either side names no contradiction, and the
// entry's word then governs alone, as it always has.
//
// Context is checked at every rung, and the match is exact. The
// bytes pin the weights, not the window the engine serves them
// through, so the config's word is the only fact about it at any
// rung. A smaller window is a refusal, not a stricter fact: the
// relay's token bands derive from the entry's number, and a node
// serving less breaks the requests that number routes. A larger one
// contradicts the signed contract the same way. The honest paths
// are the entry's number in the config, or a corrected entry — the
// founder's hand edit of the catalog stays open as the deliberate
// exception.
//
// Quant is checked at the declared rung only. At the hash rung the
// bytes arbitrate: within one format, a different quant is a
// different artifact whose hashes refuse (#89). An entry may carry
// several sets — a gguf and a safetensors for the same id — and its
// single quant word cannot describe every one, so the word is not
// what the byte rung rests on; a stale entry word must not un-serve
// weights that verify — the hash rung overrides the word check, and
// the entry is the founder's to correct.
func checkWords(loc ModelLoc, entry protocol.ModelEntry) error {
	if loc.Context > 0 && entry.Context > 0 &&
		loc.Context != entry.Context {
		return fmt.Errorf(
			"config claims context %d but the entry says %d — the words "+
				"contradict, and the model does not serve (#147)",
			loc.Context,
			entry.Context,
		)
	}
	if loc.Container != "" {
		return nil
	}
	if loc.Quant != "" && entry.Quant != "" &&
		!strings.EqualFold(loc.Quant, entry.Quant) {
		return fmt.Errorf(
			"config claims quant %s but the entry says %s — the words "+
				"contradict, and the model does not serve (#147)",
			loc.Quant,
			entry.Quant,
		)
	}
	return nil
}

// verifyContainer hashes an attached model's declared container set
// in place (#89): every file the signed set names must sit under
// the configured weights directory and hash clean — the model then
// verifies hash-verified with the set's manifest digest, the same
// canonical domain the guildhall recomputes at its attestation gate
// (#44). Nothing is fetched and nothing spawns: the engine already
// holds the weights (fetched bytes would vouch for weights it never
// loaded), and loading them is the engine's own act. One missing or
// mismatched file refuses the model — fail-closed, no partial
// verdicts.
func (s *Store) verifyContainer(
	loc ModelLoc,
	entry protocol.ModelEntry,
) (verification, error) {
	var set *protocol.ArtifactSet
	for i := range entry.Artifacts {
		if entry.Artifacts[i].Format == loc.Container {
			set = &entry.Artifacts[i]
			break
		}
	}
	if set == nil {
		return verification{}, fmt.Errorf(
			"no %s artifact set in the catalog entry",
			loc.Container,
		)
	}
	if loc.Base == "" {
		return verification{}, fmt.Errorf(
			"no weights directory named — a container set is hashed where it lies",
		)
	}
	if st, err := os.Stat(loc.Base); err != nil {
		return verification{}, fmt.Errorf(
			"weights directory %s: %w",
			loc.Base,
			err,
		)
	} else if !st.IsDir() {
		return verification{}, fmt.Errorf(
			"weights path %s is a file, not a directory — the container lane "+
				"anchors the directory the container lies in",
			loc.Base,
		)
	}
	var v verification
	stamps := make([]fileStamp, 0, len(set.Files))
	for i := range set.Files {
		f := &set.Files[i]
		// The set names bare files inside the declared directory; the
		// same shape rule the guild applied at signing applies here —
		// the signature is trusted for who said a thing, not for how
		// it was spelled, and a separator or a ".." would walk out of
		// the directory while a record or field separator would forge
		// the digest domain below.
		if err := catalog.ValidShardName(f.Name); err != nil {
			return verification{}, fmt.Errorf("set file %q: %w", f.Name, err)
		}
		if !catalog.IsSha256Hex(f.SHA256) {
			return verification{}, fmt.Errorf(
				"set file %s: manifest hash is not 64 hex characters",
				f.Name,
			)
		}
		path := filepath.Join(loc.Base, f.Name)
		if _, err := os.Stat(path); err != nil {
			return verification{}, fmt.Errorf(
				"set file %s: %w — the declared container must be on disk: attach mode "+
					"never fetches",
				f.Name,
				err,
			)
		}
		stamp, sum, err := s.hashUnchanged(loc.ID, path, *f)
		if err != nil {
			return verification{}, fmt.Errorf("set file %s: %w", f.Name, err)
		}
		if !strings.EqualFold(sum, f.SHA256) {
			return verification{}, fmt.Errorf(
				"set file %s: sha256 %s does not match the manifest's %s — one "+
					"mismatched byte refuses the model",
				f.Name,
				sum,
				f.SHA256,
			)
		}
		stamps = append(stamps, stamp)
	}
	digest, ok := catalog.FilesDigest(set.Files)
	if !ok {
		return verification{}, fmt.Errorf(
			"catalog entry has no %s artifact files",
			loc.Container,
		)
	}
	v.digest = digest
	v.stamps = stamps
	// The artifact stays empty on purpose: nothing spawns in attach
	// mode, so no file is the child's -m — the set's digest is the
	// whole claim, and the rung is the byte guarantee.
	v.assurance = protocol.AssuranceHashVerified
	return v, nil
}

// hashUnchanged hashes one shard unless its kernel identity still
// matches the stamp it last verified under, for the same expected
// hash — the cache that keeps verification to once per download.
// Runs only on the worker's pass (§4 republishes on every change);
// never on the read path, never per heartbeat.
//
// The returned stamp describes the bytes the hash actually read:
// the file is stat'd before and re-stat'd after the hash, and a
// difference is an error — the model refuses rather than carrying a
// stamp for bytes the hash never saw. A cache hit returns the
// manifest hash itself: the stamp is the record that these exact
// bytes already passed against it.
func (s *Store) hashUnchanged(
	model, path string,
	f protocol.ModelFile,
) (fileStamp, string, error) {
	before, err := statStamp(path, strings.ToLower(f.SHA256))
	if err != nil {
		return fileStamp{}, "", err
	}
	if s.stamped(before) {
		return before, before.want, nil
	}
	// The cache miss is the silent window: the model is not
	// advertised until this hash and the rest of the pass land.
	// Name the work before the first byte is read (#308).
	s.log.Info("verifying container; hashing in place",
		"model", model, "path", path, "bytes", before.size)
	sum, err := s.hash(path)
	if err != nil {
		return fileStamp{}, "", err
	}
	after, err := statStamp(path, strings.ToLower(f.SHA256))
	if err != nil {
		return fileStamp{}, "", err
	}
	if after != before {
		return fileStamp{}, "", errors.New(
			"file changed while hashing — refusing to stamp bytes the hash never saw",
		)
	}
	return after, sum, nil
}

// stamped reports whether an identical stamp is in the verified
// set or the loaded cache — a record of a file that hashed clean,
// from this lifetime's passes or the last one's (#308). The scan
// ignores the model-id key, and that is safe: a hit requires the
// file's current kernel identity and the current manifest's hash
// (want), so a cross-model reuse only fires when the claim "these
// bytes hash to this value" is true for the requesting model too.
func (s *Store) stamped(st fileStamp) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.verified {
		for _, p := range v.stamps {
			if p == st {
				return true
			}
		}
	}
	for _, v := range s.loaded {
		for _, p := range v.stamps {
			if p == st {
				return true
			}
		}
	}
	return false
}

// stampFileVersion is the on-disk shape's version. A file at any
// other version is ignored, not migrated: the stamps are a cache,
// and a cache that does not load is a miss.
const stampFileVersion = 1

// stampFile is the persisted stamp cache: the verified stamps per
// model. The wire form exists because verification and fileStamp
// are unexported; the fields are the six the kernel identity
// carries, and a stamp that does not round-trip exactly is a miss
// by construction.
type stampFile struct {
	Version int                   `json:"version"`
	Models  map[string]stampModel `json:"models"`
}

type stampModel struct {
	Digest    string       `json:"digest"`
	Assurance string       `json:"assurance"`
	Stamps    []stampEntry `json:"stamps"`
}

type stampEntry struct {
	Path  string `json:"path"`
	Ino   uint64 `json:"ino"`
	Ctime int64  `json:"ctime"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
	Want  string `json:"want"`
}

// readStampFile parses the persisted cache. Every failure — a
// missing file, unreadable bytes, a broken shape, a future version
// — returns the error and an empty map, so callers treat it as a
// miss and never as a refusal: the stamps are a cache, and a cache
// that does not load is a miss.
func readStampFile(path string) (map[string]verification, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc stampFile
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("stamp file: %w", err)
	}
	if doc.Version != stampFileVersion {
		return nil, fmt.Errorf(
			"stamp file version %d, want %d", doc.Version, stampFileVersion,
		)
	}
	out := make(map[string]verification, len(doc.Models))
	for id, m := range doc.Models {
		v := verification{digest: m.Digest, assurance: m.Assurance}
		for _, e := range m.Stamps {
			v.stamps = append(v.stamps, fileStamp{
				path:  e.Path,
				ino:   e.Ino,
				ctime: e.Ctime,
				size:  e.Size,
				mtime: e.Mtime,
				want:  e.Want,
			})
		}
		out[id] = v
	}
	return out, nil
}

// loadStamps reads the persisted cache into s.loaded. A file that
// does not load logs and leaves the store empty — the first pass
// re-hashes what the file would have saved.
func (s *Store) loadStamps() {
	loaded, err := readStampFile(s.cfg.StampPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("stamp cache not loaded; the first pass will re-hash",
				"path", s.cfg.StampPath, "err", err)
		}
		return
	}
	s.loaded = loaded
	if len(loaded) > 0 {
		s.log.Info("stamp cache loaded",
			"path", s.cfg.StampPath, "models", len(loaded))
	}
}

// persistStamps banks the pass's verified stamps to StampPath so
// the next lifetime's first pass cache-hits them (#308). A model
// the pass refused keeps its banked entry: a refusal is often
// transient — a stat that failed, a catalog entry about to be
// corrected — and wiping good stamps would cost the next restart
// the full re-hash this issue exists to remove. A kept stamp can
// never falsely hit: a cache hit requires the file's current
// kernel identity and the current manifest's hash, so the kept
// entry only fires while the claim is still true. The write is
// best-effort: a failure costs the next restart its re-hash, never
// the pass that just landed — the verified set is already in memory
// and serving. The file is atomic and 0600, the shape the
// credential files use: the stamps attest bytes, and a
// world-writable attestation cache is a forgery surface.
func (s *Store) persistStamps(verified map[string]verification) {
	if s.cfg.StampPath == "" {
		return
	}
	prior, perr := readStampFile(s.cfg.StampPath)
	if perr != nil && !errors.Is(perr, os.ErrNotExist) {
		// The bank cannot merge what it cannot read. The write
		// still proceeds — it repairs the file — but a refused
		// model's kept entry may be lost, and the operator hears
		// it rather than finding out at the next restart.
		s.log.Warn("stamp cache prior unreadable; merge skipped",
			"path", s.cfg.StampPath, "err", perr)
	}
	models := make(map[string]stampModel, len(s.cfg.Models))
	for _, loc := range s.cfg.Models {
		v, ok := verified[loc.ID]
		if !ok {
			// Refused this pass: keep what was banked, if anything.
			v, ok = prior[loc.ID]
			if !ok {
				continue
			}
		}
		m := stampModel{Digest: v.digest, Assurance: v.assurance}
		for _, st := range v.stamps {
			m.Stamps = append(m.Stamps, stampEntry{
				Path:  st.path,
				Ino:   st.ino,
				Ctime: st.ctime,
				Size:  st.size,
				Mtime: st.mtime,
				Want:  st.want,
			})
		}
		models[loc.ID] = m
	}
	doc := stampFile{Version: stampFileVersion, Models: models}
	b, err := json.Marshal(doc)
	if err != nil {
		s.log.Warn("stamp cache not persisted; the next restart will re-hash",
			"path", s.cfg.StampPath, "err", err)
		return
	}
	if err := atomicfile.WriteMode(s.cfg.StampPath, b, 0o600); err != nil {
		s.log.Warn("stamp cache not persisted; the next restart will re-hash",
			"path", s.cfg.StampPath, "err", err)
	}
}

// Verified reports model's verification: the manifest digest the
// capacity advertisement carries (§3 — empty at the declared rung:
// no artifact was hashed), the artifact path the engine child loads
// (empty at the declared rung too: the engine holds the weights),
// and the assurance rung the ad claims (#84). A pure cache read —
// no stat, no hash, no I/O of any kind — because the advertisement
// heartbeat reads it every few seconds, and hashing is once per
// container, not per heartbeat. False for a model with no accepted
// catalog entry or any hash mismatch.
func (s *Store) Verified(
	model string,
) (digest, assurance string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.verified[model]
	return v.digest, v.assurance, ok
}

// PublicKey returns the pinned guild key's public half — the key
// catalogs verify under. The challenge runner verifies dispatch
// signatures against the same key (#91): one trust root covers
// both artifacts a node acts on.
func (s *Store) PublicKey() ed25519.PublicKey { return s.pub }

// Generation is the current verification generation: the wait
// token for Wait. A generation passes when a catalog pass moves the
// verified set.
func (s *Store) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// Wait blocks until the generation passes gen or ctx ends. True
// means re-check Verified. The engine supervisor's probe and every
// parked child's spawn gate wait here, so a catalog arriving
// mid-run flips the advertisement and the spawn set without a
// restart. The close-and-replace broadcast is pause.go's wake
// channel shape: one close wakes every waiter.
func (s *Store) Wait(ctx context.Context, gen uint64) bool {
	return s.await(ctx, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.gen > gen
	})
}

// Passes is how many verification passes the worker has completed —
// the completion token for WaitPass. SetCatalog only enqueues; the
// pass lands later.
func (s *Store) Passes() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passes
}

// WaitPass blocks until completed passes exceed n or ctx ends —
// the test and operator shape for "wait until the catalog I just
// fed has been verified".
func (s *Store) WaitPass(ctx context.Context, n uint64) bool {
	return s.await(ctx, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.passes > n
	})
}

// await polls check after each broadcast wake; false only when ctx
// ends.
func (s *Store) await(ctx context.Context, check func() bool) bool {
	for {
		if check() {
			return true
		}
		s.mu.Lock()
		ch := s.waitCh
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-ch:
		}
	}
}

// sameVerified compares two verified sets for content equality —
// the moved test under the lock. Digests and rungs name the
// outcome; a refusal list change shows up as an id gaining or
// losing its entry. The assurance term is defensive today: check
// derives the rung from the container declaration, so no pass can
// move it within one store — the term exists for the challenge
// rung (#79's ladder), which will raise a model's rung across
// passes when it lands. The catalog version is deliberately
// absent: a price edit republishes at a new version but changes no
// digest, so the gates' world did not move.
func sameVerified(a, b map[string]verification) bool {
	if len(a) != len(b) {
		return false
	}
	for id, va := range a {
		vb, ok := b[id]
		if !ok || va.digest != vb.digest || va.assurance != vb.assurance {
			return false
		}
	}
	return true
}

// HashFile streams path through sha256 — streaming, because a
// weight shard dwarfs any buffer the reader might pick. Exported
// for the proposal lane (#119): the daemon hashes its uncataloged
// container's files to draft the entry, the same stream the
// verification pass runs as its default hasher.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, bufio.NewReaderSize(f, 1<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
