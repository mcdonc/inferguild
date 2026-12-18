// Package verify is the beadle's half of the trust boundary
// (issue #43, DESIGN: "The beadle loads only what it can verify"):
// it receives the guildhall's signed catalog, checks the ed25519
// signature against the pinned guild key, and — per model — checks
// the build floor, fetches any missing shard, hashes every shard
// against the manifest, and only then hands out the manifest digest
// the capacity advertisement carries (§3: models[].digest is the
// manifest digest of the exact verified artifact in memory).
//
// The refusal rules are §4's MUSTs, all fail-closed: an unsigned or
// wrong-key catalog is refused whole (the last good one stays); a
// model with no catalog entry, a build floor above the pinned
// engine's build, or one mismatched byte in one shard is never
// verified — never advertised, never spawned, never resolvable for
// a job. No code path serves guild-routed traffic from an
// unverified local file; the engine supervisor consults this store
// at every gate (advertisement, spawn, job resolution).
//
// The cost discipline: hashing is once per download, cached —
// never per request, never per heartbeat. Verified() is a pure
// cache read; the hash runs when a catalog arrives (full snapshots
// arrive on connect and on every change) and only for files whose
// stat differs from the verified stamp. A catalog republish of
// unchanged bytes costs stats, not hashes.
package verify

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// FetchLimit bounds one shard's download: real weight shards run
// tens of GB, and the bound exists only to stop a lying URL from
// streaming forever. 128 GB covers every phase-0 quant with room
// to spare.
const FetchLimit = 128 << 30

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
//     Single-file manifests only.
type ModelLoc struct {
	ID     string
	Base   string // spawn mode: the weights path config names (dir anchor)
	Source string // external-engine lane: the local file hashed in place
}

// Config tunes a Store. KeyPath is required — a beadle that cannot
// verify refuses every model, and one with no pinned key could
// never verify anything, so New fails at startup where the operator
// sees it (the tokens-file discipline: a misconfiguration fails
// loudly, not at the first routed job).
type Config struct {
	KeyPath string       // the guild key's public half, PKIX PEM (required)
	Build   int          // the pinned engine's build (hello.daemon.engine's bNNN)
	Models  []ModelLoc   // the configured models' on-disk locations
	Fetch   FetchFunc    // default: HTTPS GET to a temp file, atomic rename
	Hash    HashFunc     // default: streaming sha256; injectable so the cache test can count
	Log     *slog.Logger // default: discard (main installs one)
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
// per-model verification results (digest + loadable artifact), and
// the change broadcast the engine supervisor waits on. Create with
// New; feed with SetCatalog (the dial session's catalog.update
// handler); read with Verified; wait with Wait.
type Store struct {
	cfg Config
	log *slog.Logger
	pub ed25519.PublicKey

	mu       sync.Mutex
	gen      uint64                         // bumps on every verification-outcome move
	waitCh   chan struct{}                  // closed-and-replaced on each gen bump
	version  int                            // the accepted catalog's version; 0: none
	entries  map[string]protocol.ModelEntry // trusted manifests, by model id
	verified map[string]verification        // id → digest/artifact/stamps

	fetch FetchFunc
	hash  HashFunc
}

// verification is one model's passing result: the ad's digest, the
// file the engine child loads, and the stamp each verified shard
// carried — the cache key that keeps re-verification to changed
// files only.
type verification struct {
	digest   string
	artifact string      // manifest files[0]'s resolved path (the child's -m)
	stamps   []fileStamp // parallel to the manifest's files
}

// fileStamp is one verified shard's stat plus the manifest hash it
// verified against. A shard whose path, size, and mtime still
// match, for the same expected hash, was not touched since — it is
// not re-read, let alone re-fetched.
type fileStamp struct {
	path  string
	size  int64
	mtime int64
	want  string // the manifest sha256 this file verified against
}

// New loads the pinned guild key and builds the store. No catalog
// is accepted yet — Verified fails for every model until the first
// signature-checked catalog.update lands.
func New(cfg Config) (*Store, error) {
	if cfg.KeyPath == "" {
		return nil, fmt.Errorf("verify: no guild key pinned — -catalog-key is required (a beadle that cannot verify serves nothing)")
	}
	pub, err := catalog.LoadPublicKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	if cfg.Fetch == nil {
		cfg.Fetch = fetchHTTPS
	}
	if cfg.Hash == nil {
		cfg.Hash = hashFile
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Store{
		cfg:    cfg,
		log:    cfg.Log,
		pub:    pub,
		waitCh: make(chan struct{}),
		fetch:  cfg.Fetch,
		hash:   cfg.Hash,
	}, nil
}

// SetCatalog accepts or refuses one full catalog snapshot (§4's
// catalog.update payload). The signature is checked first, against
// the pinned key: an unsigned catalog, a tampered body, or one from
// an unknown key is refused whole — the previously accepted catalog
// stays in force, and no entry of the refused one is trusted.
//
// An accepted catalog replaces the trusted manifests and re-runs
// each configured model's gate (entry present, build floor, shard
// hashes — the last cached, keyed by file stat and expected hash).
// Acceptance moves the generation only when the verified set
// actually moved: a price edit republishes the catalog but changes
// no digest, so the advertisement is not poked and no child wakes.
func (s *Store) SetCatalog(version int, cat protocol.Catalog, signature string) error {
	signed := catalog.Signed{Version: version, Catalog: cat, Signature: signature}
	if err := catalog.Verify(signed, s.pub); err != nil {
		s.log.Warn("catalog refused",
			"catalog_version", version, "models", len(cat.Models), "err", err)
		return err
	}

	entries := make(map[string]protocol.ModelEntry, len(cat.Models))
	for _, m := range cat.Models {
		entries[m.ID] = m
	}

	// Re-run every configured model's gate. Files are hashed only
	// when a shard's stat differs from the verified stamp for the
	// same expected hash — the once-per-download cache.
	verified := make(map[string]verification, len(s.cfg.Models))
	var served, refused []string
	for _, loc := range s.cfg.Models {
		v, err := s.check(loc, entries)
		if err != nil {
			s.log.Info("model not verified; it will not load or advertise",
				"model", loc.ID, "catalog_version", version, "reason", err)
			refused = append(refused, loc.ID)
			continue
		}
		verified[loc.ID] = v
		served = append(served, loc.ID)
	}

	s.mu.Lock()
	moved := s.version != version || !sameVerified(s.verified, verified)
	s.version = version
	s.entries = entries
	s.verified = verified
	if moved {
		s.gen++
		close(s.waitCh)
		s.waitCh = make(chan struct{})
	}
	s.mu.Unlock()

	s.log.Info("catalog accepted",
		"catalog_version", version, "models", len(entries),
		"verified", strings.Join(served, ","),
		"refused", strings.Join(refused, ","))
	return nil
}

// check runs one model's full gate against the trusted manifests:
// the entry exists, the build floor does not exceed the pinned
// engine's build, and every manifest shard hashes clean. An error
// on any leg names the leg, and the model stays unverified —
// graceful refusal (§4: old engine + new quant = never advertised,
// never a crash).
func (s *Store) check(loc ModelLoc, entries map[string]protocol.ModelEntry) (verification, error) {
	entry, ok := entries[loc.ID]
	if !ok {
		return verification{}, fmt.Errorf("no catalog entry")
	}
	if entry.EngineBuildMin > s.cfg.Build {
		return verification{}, fmt.Errorf("build floor %d above the pinned engine's build %d",
			entry.EngineBuildMin, s.cfg.Build)
	}
	return s.verifyFiles(loc, entry)
}

// verifyFiles resolves, fetches when missing, hashes, and stamps
// every manifest shard. One mismatched byte refuses the model: the
// error names the shard and both digests, and no partial result is
// kept — no partial loads, no "trust the source".
func (s *Store) verifyFiles(loc ModelLoc, entry protocol.ModelEntry) (verification, error) {
	if len(entry.Files) == 0 {
		return verification{}, fmt.Errorf("catalog entry has no files")
	}
	if loc.Source != "" && len(entry.Files) > 1 {
		return verification{}, fmt.Errorf("local source covers one file, the manifest has %d", len(entry.Files))
	}

	var v verification
	stamps := make([]fileStamp, 0, len(entry.Files))
	var lines strings.Builder
	for i, f := range entry.Files {
		path := s.resolve(loc, f.Name, i == 0)
		if err := s.ensure(path, f); err != nil {
			return verification{}, fmt.Errorf("shard %s: %w", f.Name, err)
		}
		sum, err := s.hashUnchanged(path, f)
		if err != nil {
			return verification{}, fmt.Errorf("shard %s: %w", f.Name, err)
		}
		if !strings.EqualFold(sum, f.SHA256) {
			return verification{}, fmt.Errorf("sha256 %s does not match the manifest's %s — one mismatched byte refuses the model",
				sum, f.SHA256)
		}
		st, err := os.Stat(path)
		if err != nil {
			return verification{}, fmt.Errorf("shard %s: %w", f.Name, err)
		}
		stamps = append(stamps, fileStamp{
			path:  path,
			size:  st.Size(),
			mtime: st.ModTime().UnixNano(),
			want:  strings.ToLower(f.SHA256),
		})
		// The digest's canonical domain: name, hash, size — the
		// artifact's identity, not its transport. The URL is
		// deliberately absent: the same bytes from another source are
		// the same artifact.
		fmt.Fprintf(&lines, "%s\x00%s\x00%d\n", f.Name, strings.ToLower(f.SHA256), f.Bytes)
	}
	sum := sha256.Sum256([]byte(lines.String()))
	v.digest = "sha256:" + hex.EncodeToString(sum[:])
	v.artifact = s.resolve(loc, entry.Files[0].Name, true)
	v.stamps = stamps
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
// trusted — the hash after the fetch is the whole verdict.
func (s *Store) ensure(path string, f protocol.ModelFile) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return s.fetch(f.URL, path)
}

// hashUnchanged hashes one shard unless its stat still matches the
// stamp it last verified under, for the same expected hash — the
// cache that keeps verification to once per download. Runs only on
// catalog arrival (§4 republishes on every change); never on the
// read path, never per heartbeat. A cache hit returns the manifest
// hash itself: the stamp is the record that these exact bytes
// already passed against it.
func (s *Store) hashUnchanged(path string, f protocol.ModelFile) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	want := strings.ToLower(f.SHA256)
	if s.stamped(fileStamp{path: path, size: st.Size(), mtime: st.ModTime().UnixNano(), want: want}) {
		return want, nil
	}
	sum, err := s.hash(path)
	if err != nil {
		return "", err
	}
	return sum, nil
}

// stamped reports whether an identical stamp is in the verified
// set — the previous pass's record of a file that hashed clean.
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
// capacity advertisement carries (§3) and the artifact path the
// engine child loads. A pure cache read — no stat, no hash, no I/O
// of any kind — because the advertisement heartbeat reads it every
// ten seconds, and hashing is once per download, not per
// heartbeat. False for a model with no accepted catalog entry, a
// refused build floor, or any unverified shard.
func (s *Store) Verified(model string) (digest, artifact string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.verified[model]
	return v.digest, v.artifact, ok
}

// Generation is the current verification generation: the wait
// token for Wait. A generation passes when a catalog lands and
// moves the verified set.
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
	for {
		s.mu.Lock()
		if s.gen > gen {
			s.mu.Unlock()
			return true
		}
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
// the moved test under SetCatalog's lock. Digests and artifacts
// name the outcome; a refusal list change shows up as an id
// gaining or losing its entry.
func sameVerified(a, b map[string]verification) bool {
	if len(a) != len(b) {
		return false
	}
	for id, va := range a {
		vb, ok := b[id]
		if !ok || va.digest != vb.digest || va.artifact != vb.artifact {
			return false
		}
	}
	return true
}

// fetchHTTPS is the default FetchFunc: stream the URL to a temp
// file in dest's directory, bounded, then rename into place —
// atomic, so a torn download never sits at the real path looking
// like a cached artifact. Plain HTTPS is §4's phase-0 source
// (out-of-band by design); the hash after the fetch, not the
// transport, is the trust.
func fetchHTTPS(url, dest string) error {
	resp, err := http.Get(url)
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
// the identity hello.daemon.engine carries ("llama.cpp b1234",
// "mock-engine b0") — the number engine_build_min floors against
// (ENGINES.md: the build number is engine_build_min). The build is
// a config fact on purpose, not something measured at runtime; an
// identity without one reads as build 0, which floors out every
// model with a positive floor — fail-closed, the same direction as
// every other refusal here.
func ParseEngineBuild(identity string) int {
	// The build token is "b" + digits, whole — the first such field
	// wins. An identity like "llama.cpp b1234 (vulkan)" carries the
	// number as its own word; a suffix after it is honest config,
	// not a different build.
	for _, field := range strings.Fields(identity) {
		if len(field) < 2 || field[0] != 'b' {
			continue
		}
		n, err := strconv.Atoi(field[1:])
		if err == nil && n >= 0 {
			return n
		}
	}
	return 0
}
