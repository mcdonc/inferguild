package catalog

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// DigestPrefix is the capacity ad's digest field's algorithm tag —
// §3's "sha256:..." shape. The wire stays algorithm-labeled: a
// future digest is a new prefix, never a silent change under the
// same string.
const DigestPrefix = "sha256:"

// DefaultWatchInterval is how often the service stats the catalog
// file for the founder's edits. Polling, not inotify: no new
// dependency, works over every filesystem the guildhall runs on,
// and catalogs change by human hands — seconds are the right
// latency class.
const DefaultWatchInterval = 5 * time.Second

// Config tunes a Service. The zero path fields are errors, not
// defaults: an unnamed catalog is a misconfiguration, and an
// unsigned catalog is nothing at all.
type Config struct {
	Path string // the founder-curated catalog file (required)
	// the guild key, ed25519 PKCS#8 PEM, owner-only (required)
	KeyPath       string
	WatchInterval time.Duration // file poll interval; default DefaultWatchInterval
	Log           *slog.Logger  // default: discard (main installs one)
}

// Service is the guildhall's held catalog: the file the founder
// curates, loaded, validated, and signed with the guild key —
// re-signed and re-published whenever the file changes. Create with
// Open; the hub reads Snapshot (welcome's catalog_version and §4's
// publishable body), the relay reads Pricing (the billing seam's
// manifest half), and Run watches the file so an edit reaches
// connected nodes without a guildhall restart.
//
// The service holds two views of the document. The private view is
// the founder's file, #92's answer key included. The published view
// strips the challenge references — a node holding the answers
// could special-case the probes, so the answer key never ships —
// and that stripped body is what Sign covers, what Snapshot hands
// the hub, and what Entries serves. Rates publish with the entry:
// pricing is the public contract; references are not.
type Service struct {
	path     string
	key      ed25519.PrivateKey
	log      *slog.Logger
	interval time.Duration

	// guards cur, priv, and stamp; the seams read under RLock
	mu sync.RWMutex
	// the published view: references stripped, this body is signed
	cur Signed
	// the private view: the founder's entries, answer key included
	priv  []protocol.ModelEntry
	stamp stamp // the loaded file's stat, to notice edits

	onChangeMu sync.Mutex
	onChange   []func()
}

// stamp is the file state a reload keys off.
type stamp struct {
	mtime time.Time
	size  int64
}

// Open loads the catalog file and the guild key, signs the document,
// and returns the service holding the signed snapshot. A bad file,
// a bad key, or a loose key mode fails here — at boot, loudly,
// before any node trusts what this guildhall would publish.
func Open(cfg Config) (*Service, error) {
	if cfg.Path == "" {
		return nil, fmt.Errorf(
			"catalog: no catalog file named — --catalog is required with --catalog-key",
		)
	}
	if cfg.KeyPath == "" {
		return nil, fmt.Errorf(
			"catalog: no key file named — --catalog-key is required with --catalog",
		)
	}
	key, err := LoadPrivateKey(cfg.KeyPath)
	if err != nil {
		return nil, err
	}
	// Stat before load, like Reload: the stamp must never be newer
	// than the content it describes. An edit landing between the
	// stat and the read leaves the stamp older than the bytes, and
	// the next tick reloads them — the other order would stamp new
	// metadata over old content and silently skip the edit.
	st, err := os.Stat(cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("catalog: %s: %w", cfg.Path, err)
	}
	d, err := Load(cfg.Path)
	if err != nil {
		return nil, err
	}
	signed, err := Sign(d, key)
	if err != nil {
		return nil, err
	}
	if cfg.WatchInterval <= 0 {
		cfg.WatchInterval = DefaultWatchInterval
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		path:     cfg.Path,
		key:      key,
		log:      cfg.Log,
		interval: cfg.WatchInterval,
		cur:      signed,
		priv:     d.Models,
		stamp:    stamp{mtime: st.ModTime(), size: st.Size()},
	}, nil
}

// Snapshot returns the current signed catalog: version, body,
// signature — catalog.update's payload halves, from one atomic
// read, so a concurrent reload cannot split a welcome from the
// catalog that follows it. The body is a copy; a caller cannot
// corrupt the published catalog through it.
func (s *Service) Snapshot() (int, protocol.Catalog, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cur.Version, copyCatalog(s.cur.Catalog), s.cur.Signature
}

// Pricing answers the relay's billing seam: the model's manifest
// price and the tok/s ceiling of its performance-class tier — the
// manifest's price in and out halves, the tier table's band top.
// ok is false when the catalog has no entry for the model, and the
// caller falls back to the flag seam.
func (s *Service) Pricing(model string) (protocol.Price, float64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.cur.Catalog.Models {
		if s.cur.Catalog.Models[i].ID == model {
			e := s.cur.Catalog.Models[i]
			// The tier is validated at load (Validate rejects
			// unknown classes), so the lookup is total for the real
			// service; a hand-rolled implementation naming an
			// unknown class reads as ceiling 0 — unjudged, the
			// defensive zero.
			t, _ := TierOf(e.TierMin)
			return e.Price, t.TokSMax, true
		}
	}
	return protocol.Price{}, 0, false
}

// Entries implements the relay's models-list seam (#45): the
// published manifests in curation order, copied, from one atomic
// read — the same snapshot Pricing reads, so the list, the prices,
// and the attestation gate always answer from the same Book of
// Rates.
func (s *Service) Entries() []protocol.ModelEntry {
	_, c, _ := s.Snapshot()
	return c.Models
}

// Advertised answers the relay's attestation gate (#44, §3): is
// this advertised digest the manifest's for that model? The digest
// is recomputed from the signed entry's files at call time — a live
// read, so a republished catalog re-answers the gate for new
// dispatches without a reconnect, the same liveness Pricing has.
// The entry's containers (#89) are candidates too: an attached
// node hashes the artifact set its engine loads, so its ad names
// that set's digest — the same bytes the guild signed, in the
// container the member's engine holds. False when the catalog has
// no entry for the model, or no set in it has files (an entry the
// daemon could never have hashed): a digest naming bytes the guild
// never signed is exactly the claim this gate refuses to route.
func (s *Service) Advertised(model, digest string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.cur.Catalog.Models {
		if s.cur.Catalog.Models[i].ID != model {
			continue
		}
		e := &s.cur.Catalog.Models[i]
		if d, ok := ManifestDigest(e); ok && strings.EqualFold(d, digest) {
			return true
		}
		for k := range e.Artifacts {
			if d, ok := FilesDigest(e.Artifacts[k].Files); ok &&
				strings.EqualFold(d, digest) {
				return true
			}
		}
		return false
	}
	return false
}

// Floor answers the relay's admission gate (#62): the model's
// tier's TokSMin — the slow end of the performance class's expected
// tok/s band, the floor a node's measured decode rate must keep to
// hold its session pins. Live at call time, like the other seam
// reads. ok is false when the catalog has no entry for the model,
// and the gate judges nothing.
func (s *Service) Floor(model string) (float64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.cur.Catalog.Models {
		if s.cur.Catalog.Models[i].ID == model {
			t, ok := TierOf(s.cur.Catalog.Models[i].TierMin)
			if !ok {
				// unreachable for a validated catalog; the defensive zero names no floor
				return 0, false
			}
			return t.TokSMin, true
		}
	}
	return 0, false
}

// Rate answers the relay's per-rung pricing seam (#92): the entry's
// override for the assurance rung — challenge-verified's or hash-
// verified's rate when the founder set one. ok is false when the
// catalog has no entry for the model, or no override for the rung:
// the base Price serves that rung, and the caller falls back to it.
// Read from the published view — rates are the public contract.
func (s *Service) Rate(model, rung string) (protocol.Price, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.cur.Catalog.Models {
		if s.cur.Catalog.Models[i].ID != model {
			continue
		}
		return s.cur.Catalog.Models[i].Rates.Override(rung)
	}
	return protocol.Price{}, false
}

// AssuranceMin answers the relay's entry-minimum seam (#118): the
// model's minimum routing rung — a slot reaches the model only when
// its minted rung is at or above this one, whatever the policy floor
// and the request say. ok is false when the catalog has no entry for
// the model, or the entry names no minimum: the declared rung
// suffices there. Read from the published view, live at call time
// like the other seam reads — the minimum is part of the signed
// body, so a founder weakening it is a new signature and a version
// bump, and the next dispatch judges under the edit already.
func (s *Service) AssuranceMin(model string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.cur.Catalog.Models {
		if s.cur.Catalog.Models[i].ID != model {
			continue
		}
		rung := s.cur.Catalog.Models[i].AssuranceMin
		return rung, rung != ""
	}
	return "", false
}

// ReasoningMin answers the relay's reasoning-budget seam (#114):
// the model's reasoning_min_tokens — the tokens a thinking model
// typically spends in reasoning_content before user-visible
// content, the floor a client's max_tokens should clear. ok is
// false when the catalog has no entry for the model, or the entry
// carries no hint: a straight instruct model answers directly, and
// the gateway leaves its requests alone. Read from the published
// view, live at call time like the other seam reads — the hint is
// part of the signed body, so a founder retuning it is a new
// signature and a version bump, and the next dispatch judges under
// the edit already.
func (s *Service) ReasoningMin(model string) (int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.cur.Catalog.Models {
		if s.cur.Catalog.Models[i].ID != model {
			continue
		}
		hint := s.cur.Catalog.Models[i].ReasoningMinTokens
		return hint, hint > 0
	}
	return 0, false
}

// References answers the scheduler's behavioral seam (#92): the
// model's answer key, keyed by probe id — the canary's expected
// text, or the logprob profile's expected values, per probe.
// Read from the private view: the published catalog never carries
// the answers. ok is false when the entry carries no spec, and
// every probe of the set is judged structurally alone (#90's
// rule). The references are copies; a caller cannot reach the
// held view through them.
func (s *Service) References(
	model string,
) (map[string]protocol.ChallengeReference, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.priv {
		if s.priv[i].ID != model {
			continue
		}
		if s.priv[i].Challenge == nil {
			return nil, false
		}
		out := make(
			map[string]protocol.ChallengeReference,
			len(s.priv[i].Challenge.References),
		)
		for j := range s.priv[i].Challenge.References {
			r := s.priv[i].Challenge.References[j]
			r.Logprobs = append([]float64(nil), r.Logprobs...)
			out[r.Probe] = r
		}
		return out, true
	}
	return nil, false
}

// Band answers the scheduler's tolerance seam (#92): the band the
// model's quant class pins (BandOf). ok is false when the catalog
// has no entry for the model or its quant is unmapped — no band,
// no behavioral verdict, and a reference the scheduler cannot
// judge fails closed.
func (s *Service) Band(model string) (Band, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.priv {
		if s.priv[i].ID == model {
			return BandOf(s.priv[i].Quant)
		}
	}
	return Band{}, false
}

// ManifestDigest is the digest a verified daemon advertises for a
// model (§3's models[].digest): sha256 over the manifest's canonical
// domain — one line per file, name, hash, and size joined with NUL
// and terminated with newline, in manifest order — prefixed
// "sha256:". The URL is deliberately absent: the artifact's
// identity is its bytes, not its transport. ok is false for an
// entry with no files — there is no artifact to name. The daemon
// computes the same digest over the same files at verify time, so
// the guildhall's recomputation here is the check: a digest that
// does not match names bytes the guild never signed. An attached
// node advertising an artifact set (#89) computes the set's digest
// with FilesDigest; Advertised matches either against the signed
// entry.
func ManifestDigest(m *protocol.ModelEntry) (string, bool) {
	if m == nil {
		return "", false
	}
	return FilesDigest(m.Files)
}

// FilesDigest is ManifestDigest's body over any file list: the
// top-level files set and every artifact set's files share the one
// canonical domain — name, hash, size per line, manifest order —
// so a digest names exactly one byte sequence however the entry
// grouped its containers.
func FilesDigest(files []protocol.ModelFile) (string, bool) {
	if len(files) == 0 {
		return "", false
	}
	var lines strings.Builder
	for _, f := range files {
		fmt.Fprintf(
			&lines,
			"%s\x00%s\x00%d\n",
			f.Name,
			strings.ToLower(f.SHA256),
			f.Bytes,
		)
	}
	sum := sha256.Sum256([]byte(lines.String()))
	return DigestPrefix + hex.EncodeToString(sum[:]), true
}

// OnChange registers fn to run after every reload that publishes a
// new snapshot. The hub's publish call lands here (main wires it);
// fn runs on the reloader's goroutine, after the new snapshot is
// readable — a publisher that reads Snapshot sees the change that
// fired it.
func (s *Service) OnChange(fn func()) {
	s.onChangeMu.Lock()
	defer s.onChangeMu.Unlock()
	s.onChange = append(s.onChange, fn)
}

// Run watches the catalog file until ctx ends: every interval it
// stats the file, and a changed mtime or size triggers Reload —
// the founder's edit reaching connected nodes as catalog.update
// without a restart. A failed reload is loud in the log and keeps
// the last good snapshot: a broken file must not blank the Book of
// Rates.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !s.changed() {
				continue
			}
			if _, err := s.Reload(); err != nil {
				s.log.Error(
					"catalog reload failed; last snapshot stands",
					"path",
					s.path,
					"err",
					err,
				)
			}
		}
	}
}

// changed reports whether the file's stat moved since the load.
// mtime plus size is the trigger: a replacement that preserves
// both — a mtime-preserving rename, or an equal-length edit inside
// one mtime tick — stays invisible until one of them moves. Good
// enough for hand edits; a content hash per tick is the heavier
// answer if a founder ever hits the blind spot.
func (s *Service) changed() bool {
	st, err := os.Stat(s.path)
	if err != nil {
		s.log.Error("catalog file stat failed", "path", s.path, "err", err)
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return st.ModTime() != s.stamp.mtime || st.Size() != s.stamp.size
}

// Reload re-reads the catalog file. A changed file is validated,
// re-signed, and swapped in as the current snapshot, and the
// OnChange callbacks fire; the return says whether a new snapshot
// was published. The version is the curation discipline: a catalog
// change is a new version (the founder bumps it), so a reloaded
// document at the same version with different content is refused —
// nodes comparing catalog_version would otherwise miss the change —
// and a version older than the published one is refused too:
// catalogs do not go backward. A reload that fails in any way
// keeps the current snapshot; the error names the file's problem.
func (s *Service) Reload() (bool, error) {
	// Stat before load: the stamp must never be newer than the
	// content it describes. An edit that lands between the stat and
	// the read leaves an older stamp over newer bytes, and the next
	// tick reloads again — the other order could stamp a newer
	// mtime over older bytes and silently skip the edit.
	st, err := os.Stat(s.path)
	if err != nil {
		return false, fmt.Errorf("catalog: %s: %w", s.path, err)
	}
	d, err := Load(s.path)
	if err != nil {
		return false, err
	}

	s.mu.Lock()
	if d.Version < s.cur.Version {
		err := fmt.Errorf(
			"catalog: %s is version %d, older than the published %d — catalogs do "+
				"not go backward",
			s.path,
			d.Version,
			s.cur.Version,
		)
		s.mu.Unlock()
		return false, err
	}
	if d.Version == s.cur.Version {
		if s.sameBytes(d) {
			// Same content at the same version: nothing to publish.
			// The private view still refreshes — a references-only edit
			// changes no published byte (#92's answer key is not part
			// of the signed body), so the founder bumps no version for
			// it. The stamp moves either way, so Run does not re-read
			// the same bytes every tick.
			s.priv = d.Models
			s.stamp = stamp{mtime: st.ModTime(), size: st.Size()}
			s.mu.Unlock()
			s.log.Info(
				"catalog answer key refreshed; the published catalog is unchanged",
				"path",
				s.path,
			)
			return false, nil
		}
		err := fmt.Errorf(
			"catalog: %s changed at version %d without a bump — a catalog change is "+
				"a new version (bump the version)",
			s.path,
			d.Version,
		)
		s.mu.Unlock()
		// The stamp does not move on a refusal: Run re-reads and
		// re-logs this every interval until the founder bumps — loud
		// by design, the error naming the fix.
		return false, err
	}
	signed, err := Sign(d, s.key)
	if err != nil {
		s.mu.Unlock()
		return false, fmt.Errorf("catalog: %s: %w", s.path, err)
	}
	s.cur = signed
	s.priv = d.Models
	s.stamp = stamp{mtime: st.ModTime(), size: st.Size()}
	s.mu.Unlock()

	s.fire()
	return true, nil
}

// sameBytes reports whether d's canonical form is the same bytes
// the current snapshot signed — the honest "no change" check,
// measured in the signature's own domain: the publishable view, so
// a references-only edit (#92) compares equal and refreshes the
// private view without a version bump.
func (s *Service) sameBytes(d Document) bool {
	b, err := canonical(
		d.Version,
		protocol.Catalog{Models: publishable(d.Models)},
	)
	if err != nil {
		return false
	}
	cur, err := canonical(s.cur.Version, s.cur.Catalog)
	if err != nil {
		return false
	}
	return string(b) == string(cur)
}

// fire runs the OnChange callbacks outside the snapshot lock — a
// publisher reads Snapshot in its callback, and the write lock is
// not reentrant.
func (s *Service) fire() {
	s.onChangeMu.Lock()
	fns := make([]func(), len(s.onChange))
	copy(fns, s.onChange)
	s.onChangeMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// copyCatalog deep-copies a catalog body: the entries and their
// file lists, so a Snapshot caller's writes cannot reach the
// published snapshot.
func copyCatalog(c protocol.Catalog) protocol.Catalog {
	if c.Models == nil {
		return protocol.Catalog{}
	}
	out := protocol.Catalog{Models: make([]protocol.ModelEntry, len(c.Models))}
	for i, m := range c.Models {
		out.Models[i] = m
		out.Models[i].Files = append([]protocol.ModelFile(nil), m.Files...)
		// The pointer fields copy deep, or a caller mutating a
		// snapshot would corrupt the held catalog through them —
		// the prices (#92) and the attached containers (#89).
		if m.Rates != nil {
			rates := *m.Rates
			if m.Rates.Challenge != nil {
				p := *m.Rates.Challenge
				rates.Challenge = &p
			}
			if m.Rates.Hash != nil {
				p := *m.Rates.Hash
				rates.Hash = &p
			}
			out.Models[i].Rates = &rates
		}
		if len(m.Artifacts) > 0 {
			art := make([]protocol.ArtifactSet, len(m.Artifacts))
			for k, a := range m.Artifacts {
				art[k] = a
				art[k].Files = append([]protocol.ModelFile(nil), a.Files...)
			}
			out.Models[i].Artifacts = art
		}
	}
	return out
}
