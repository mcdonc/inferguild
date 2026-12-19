// Package verify is the beadle's half of the trust boundary
// (issue #43, DESIGN: "The beadle loads only what it can verify"):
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
package verify

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// Defaults for the worker's fetches. The timeout bounds one shard
// download — real shards run tens of GB, so the default is generous
// (the fetch runs on this package's worker, never on the session's
// read loop, so a long download wedges nothing); the size limit
// only stops a lying URL from streaming forever.
const (
	DefaultFetchTimeout = 30 * time.Minute
	FetchLimit          = 128 << 30
)

// ModelLoc is where one configured model's weights live on this
// node — the on-disk half of engine.ModelSpec, translated by main:
//
//   - Base (spawn mode) anchors the shard directory: each manifest
//     file resolves beside it, and the verified first shard is the
//     file the engine child loads (-m). A config Path naming some
//     other file is exactly the unverified-local-file hole this
//     package exists to close, so the child never loads Base itself
//     — only a manifest-named, hashed shard.
//   - Source (external-engine lane) names a local file that stands
//     in for the manifest URL — the mock engine serves no weights,
//     so the dev lane hands the hasher a real local file instead.
//     Single-file manifests only: the lane has one file to hash.
//   - Attached (URL mode) marks a model whose weights live inside
//     the member's own engine: no local artifact exists, so nothing
//     is fetched or hashed. The model verifies at the declared rung
//     (#84): cataloged by the entry gate, advertised with the
//     catalog's word alone — no digest, no artifact — and routed
//     only where the guildhall's policy floor allows it. Never a
//     fetch, whatever the manifest names.
//   - Container (URL mode with a weights directory, #89) marks the
//     hash rung for an attached model: the member declares which
//     catalog container their engine loads ("safetensors", "rad",
//     "gguf") and Base names the directory it lies in. Every file
//     the signed set names is hashed in place — never fetched
//     (the engine already holds the weights; fetched bytes would
//     vouch for weights it never loaded) — and the model verifies
//     hash-verified with the set's manifest digest.
type ModelLoc struct {
	ID string
	// spawn mode: the weights path config names (dir anchor); the container lane:
	// the directory the declared container's files live in
	Base   string
	Source string // external-engine lane: the local file hashed in place
	// URL mode: the engine holds the weights; nothing local to hash
	Attached bool
	// URL mode with a weights directory (#89): the catalog artifact set's format
	// the engine loads
	Container string
}

// Config tunes a Store. KeyPath is required — a beadle that cannot
// verify refuses every model, and one with no pinned key could
// never verify anything, so New fails at startup where the operator
// sees it (the tokens-file discipline: a misconfiguration fails
// loudly, not at the first routed job).
type Config struct {
	KeyPath string // the guild key's public half, PKIX PEM (required)
	// the pinned engine's build (hello.daemon.engine's bNNN)
	Build int
	// URL mode (#80): the engine is the member's, so engine_build_min — the guild
	// bundle's fact — floors nothing (#83)
	Attached bool
	Models   []ModelLoc // the configured models' on-disk locations
	// default: HTTPS GET to a temp file, atomic rename, FetchTimeout-bounded
	Fetch FetchFunc
	// default: streaming sha256; injectable so the cache test can count
	Hash HashFunc
	// per-shard download bound; default DefaultFetchTimeout
	FetchTimeout time.Duration
	Log          *slog.Logger // default: discard (main installs one)
}

// FetchFunc fetches one manifest file from url to dest. Dest's
// directory exists; the implementation writes atomically (temp +
// rename), because a torn download that fails its hash must not
// leave a plausible-looking file at the real path — the hash
// refuses it either way, but the next boot should see no file and
// fetch again, not half a shard.
type FetchFunc func(url, dest string) error

// HashFunc hashes one file to its sha256 hex digest.
type HashFunc func(path string) (string, error)

// Store is the verified-catalog state: the trusted manifests, the
// per-model verification results (digest + loadable artifact), the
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
	verified  map[string]verification // id → digest/artifact/stamps

	fetch FetchFunc
	hash  HashFunc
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
// file the engine child loads, the assurance rung the ad claims
// (#84), and the stamp each verified shard carried — the cache key
// that keeps re-verification to changed files only. Digest and
// artifact are empty at the declared rung: the engine holds the
// weights, and there was nothing to hash or load. The container
// rung (#89) fills the digest and leaves the artifact empty: the
// bytes were hashed, but nothing spawns — the engine loads its own
// weights.
type verification struct {
	digest   string
	artifact string // manifest files[0]'s hashed path (the child's -m)
	// the ad's rung: hash-verified here, declared for attached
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
			"verify: no guild key pinned — -catalog-key is required (a beadle that " +
				"cannot verify serves nothing)",
		)
	}
	pub, err := catalog.LoadPublicKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	if cfg.FetchTimeout <= 0 {
		cfg.FetchTimeout = DefaultFetchTimeout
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
	if cfg.Fetch == nil {
		s.fetch = s.fetchHTTPS
	} else {
		s.fetch = cfg.Fetch
	}
	if s.hash == nil {
		s.hash = hashFile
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
	s.mu.Unlock()
	return nil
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
// the entry exists (every lane — an uncataloged model is never
// advertised, #79's intersection rule), the build floor does not
// exceed the pinned engine's build — a guild-built-node leg only
// (#83): an attached node's engine is the member's, and the floor is
// the guild bundle's number, so it judges nothing there — and every
// manifest file hashes clean, in place for a declared container
// (#89), fetched-then-hashed for the guild-built lane. An error on
// any leg names the leg, and the model stays unverified — graceful
// refusal (§4: old engine + new quant = never advertised, never a
// crash).
func (s *Store) check(
	loc ModelLoc,
	entries map[string]protocol.ModelEntry,
) (verification, error) {
	entry, ok := entries[loc.ID]
	if !ok {
		return verification{}, fmt.Errorf("no catalog entry")
	}
	if loc.Attached {
		// The declared rung (#84, #79's ladder): the engine holds the
		// weights, so there is no artifact to fetch or hash. The
		// catalog's word is the whole claim — the id is cataloged
		// (the gate above), the member stands behind what their
		// engine loaded — and the advertisement says so: no digest,
		// no artifact, assurance declared. Whether such a model
		// routes at all is the guildhall's policy floor's call, not
		// this gate's: the rung exists so a declared-only node can
		// exist, and the floor is what keeps it out of jobs that
		// policy refuses it.
		// The declared rung is answered before the container lane on
		// purpose: a ModelLoc carrying both would claim the weaker
		// rung, never a digest over a declaration the config could not
		// have made (modelLocations only sets Attached when Path is
		// empty, and the container lane needs a path) — the order
		// fails safe for a hand-built location that ignores the
		// constructor.
		return verification{assurance: protocol.AssuranceDeclared}, nil
	}
	if loc.Container != "" {
		// The hash rung for an attached model that declares its
		// weights (#89): the set is hashed where it lies, so the ad
		// claims the byte guarantee over exactly the container the
		// member named. Attached sets never fetch (verifyContainer's
		// rule), so the lane runs before files' fetch-or-hash.
		return s.verifyContainer(loc, entry)
	}
	if !s.cfg.Attached && entry.EngineBuildMin > s.cfg.Build {
		return verification{}, fmt.Errorf(
			"build floor %d above the pinned engine's build %d",
			entry.EngineBuildMin,
			s.cfg.Build,
		)
	}
	return s.verifyFiles(loc, entry)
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
		stamp, sum, err := s.hashUnchanged(path, *f)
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

// verifyFiles resolves, fetches when missing, hashes, and stamps
// every manifest shard. One mismatched byte refuses the model: the
// error names the shard and both digests, and no partial result is
// kept — no partial loads, no "trust the source".
func (s *Store) verifyFiles(
	loc ModelLoc,
	entry protocol.ModelEntry,
) (verification, error) {
	if len(entry.Files) == 0 {
		return verification{}, fmt.Errorf("catalog entry has no files")
	}
	if loc.Source != "" && len(entry.Files) > 1 {
		return verification{}, fmt.Errorf(
			"local source covers one file, the manifest has %d",
			len(entry.Files),
		)
	}

	var v verification
	stamps := make([]fileStamp, 0, len(entry.Files))
	for i, f := range entry.Files {
		// The manifest names the shard; the name is not trusted for
		// shape even though the signer signed it — the guild applied
		// ValidShardName at signing, and this end re-checks: a
		// separator or a ".." would walk out of the shard directory,
		// and a record or field separator would make two manifests
		// hash to the same digest below.
		if err := catalog.ValidShardName(f.Name); err != nil {
			return verification{}, fmt.Errorf("shard name %q: %w", f.Name, err)
		}
		if !catalog.IsSha256Hex(f.SHA256) {
			return verification{}, fmt.Errorf(
				"shard %s: manifest hash is not 64 hex characters",
				f.Name,
			)
		}
		path := s.resolve(loc, f.Name, i == 0)
		if err := s.ensure(path, f); err != nil {
			return verification{}, fmt.Errorf("shard %s: %w", f.Name, err)
		}
		stamp, sum, err := s.hashUnchanged(path, f)
		if err != nil {
			return verification{}, fmt.Errorf("shard %s: %w", f.Name, err)
		}
		if !strings.EqualFold(sum, f.SHA256) {
			return verification{}, fmt.Errorf(
				"sha256 %s does not match the manifest's %s — one mismatched byte "+
					"refuses the model",
				sum,
				f.SHA256,
			)
		}
		stamps = append(stamps, stamp)
	}
	// The ad's digest is the shared manifest digest — the same
	// function the guildhall recomputes at its attestation gate
	// (#44): both sides derive it from the signed manifest's files,
	// so a match names exactly the bytes the guild signed and this
	// store hashed. Its canonical domain (name, hash, size per line)
	// is unambiguous because the name validation above refuses the
	// separators; the URL is deliberately absent — the artifact's
	// identity is its bytes, not its transport.
	digest, ok := catalog.ManifestDigest(&entry)
	if !ok {
		return verification{}, fmt.Errorf("catalog entry has no files")
	}
	v.digest = digest
	// The artifact is the path that was actually hashed — never a
	// second resolution: the directory could have changed between
	// the loop and here, and the child loads what the hash vouched
	// for or nothing.
	v.artifact = stamps[0].path
	v.stamps = stamps
	// The rung the ad claims for a hashed model: the byte guarantee.
	// The declared rung is attached models' and never reaches this
	// function (check answers it before any file is touched).
	v.assurance = protocol.AssuranceHashVerified
	return v, nil
}

// resolve maps one manifest file to its on-disk path: beside the
// configured weights path (spawn mode), or the local source file
// itself (external-engine lane — the source is the artifact; its
// name on disk need not match the manifest's). The first shard is
// the loadable artifact, so a spawn-mode path whose file name
// differs from the manifest's first shard still resolves: the
// child loads the manifest's file, never the configured path blind.
func (s *Store) resolve(loc ModelLoc, name string, first bool) string {
	if loc.Base != "" {
		p := filepath.Join(filepath.Dir(loc.Base), name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
		if first && filepath.Base(loc.Base) != name {
			// The single artifact the operator already downloaded, under
			// whatever name — its content still hashes against the
			// manifest before it may load.
			return loc.Base
		}
		return p
	}
	return loc.Source
}

// ensure puts the shard on disk: already there (done), or fetched
// from its manifest URL into place. The fetcher is phase-0's
// out-of-band download (§4: plain HTTPS); the source is never
// trusted — the hash after the fetch is the whole verdict. An
// attached store never reaches the fetch: the member's engine
// already holds the weights, so a download would hash bytes the
// engine never loaded and hand the byte guarantee to a fiction —
// a missing shard is a refusal there, not a gap to fill.
func (s *Store) ensure(path string, f protocol.ModelFile) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if s.cfg.Attached {
		return fmt.Errorf(
			"missing on disk — attach mode never fetches: the engine already holds " +
				"the weights",
		)
	}
	return s.fetch(f.URL, path)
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
	path string,
	f protocol.ModelFile,
) (fileStamp, string, error) {
	before, err := statStamp(path, strings.ToLower(f.SHA256))
	if err != nil {
		return fileStamp{}, "", err
	}
	if s.stamped(before) {
		return before, before.want, nil
	}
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
// set — a previous pass's record of a file that hashed clean.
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
	return false
}

// Verified reports model's verification: the manifest digest the
// capacity advertisement carries (§3 — empty at the declared rung:
// no artifact was hashed), the artifact path the engine child loads
// (empty at the declared rung too: the engine holds the weights),
// and the assurance rung the ad claims (#84). A pure cache read —
// no stat, no hash, no I/O of any kind — because the advertisement
// heartbeat reads it every ten seconds, and hashing is once per
// download, not per heartbeat. False for a model with no accepted
// catalog entry, a refused build floor, or any unverified shard.
func (s *Store) Verified(
	model string,
) (digest, artifact, assurance string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.verified[model]
	return v.digest, v.artifact, v.assurance, ok
}

// PublicKey returns the pinned guild key's public half — the key
// catalogs verify under. The challenge runner verifies dispatch
// signatures against the same key (#91): one trust root covers
// both artifacts a beadle acts on.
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
// the moved test under the lock. Digests, artifacts, and rungs name
// the outcome; a refusal list change shows up as an id gaining or
// losing its entry. The assurance term is defensive today: check
// derives the rung from the fixed config (loc.Attached), so no pass
// can move it within one store — the term exists for the challenge
// rung (#79's ladder), which will raise a model's rung across passes
// when it lands. The catalog version is deliberately absent:
// a price edit republishes at a new version but changes no digest,
// so the gates' world did not move and no child wakes.
func sameVerified(a, b map[string]verification) bool {
	if len(a) != len(b) {
		return false
	}
	for id, va := range a {
		vb, ok := b[id]
		if !ok || va.digest != vb.digest || va.artifact != vb.artifact ||
			va.assurance != vb.assurance {
			return false
		}
	}
	return true
}

// fetchHTTPS is the default FetchFunc: stream the URL to a temp
// file in dest's directory, bounded by the fetch timeout and the
// size limit, then rename into place — atomic, so a torn download
// never sits at the real path looking like a cached artifact.
// Plain HTTPS is §4's phase-0 source (out-of-band by design); the
// hash after the fetch, not the transport, is the trust.
func (s *Store) fetchHTTPS(url, dest string) error {
	client := &http.Client{Timeout: s.cfg.FetchTimeout}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch %s: status %s", url, resp.Status)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".fetch-*")
	if err != nil {
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpPath) }
	if _, err := io.Copy(tmp, io.LimitReader(resp.Body, FetchLimit)); err != nil {
		cleanup()
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("fetch %s: %w", url, err)
	}
	return nil
}

// hashFile streams path through sha256 — streaming, because a
// weight shard dwarfs any buffer the reader might pick.
func hashFile(path string) (string, error) {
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

// ParseEngineBuild extracts the pinned engine's build number from
// the identity config carries ("llama.cpp b1234", "mock-engine b0")
// — the same grammar hello.daemon.engine speaks on the wire; see
// protocol.ParseEngineBuild. The build is a config fact on purpose,
// not something measured at runtime; an identity without one reads
// as build 0, which floors out every model with a positive floor —
// fail-closed, the same direction as every other refusal here (the
// refusal is guild-built mode's: Attached stores skip the floor
// entirely, #83).
func ParseEngineBuild(identity string) int {
	return protocol.ParseEngineBuild(identity)
}
