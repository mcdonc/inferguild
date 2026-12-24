package verify_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// The container lane's pins (#89): the catalog's signature gates
// everything, a mismatched file refuses the model, the digest is
// the manifest's canonical domain, and hashing is once per
// container — the cache-hit path pinned by a counting hash.

// fixture is one test's world: a guild key, a signed catalog over
// a real small weights file, and a store whose model declares the
// gguf container the file lies in (#89's hash lane).
type fixture struct {
	t       *testing.T
	dir     string
	pub     pemBlock
	priv    ed25519.PrivateKey
	file    string // the weights file on disk, inside dir
	sha     string // its real digest
	store   *verify.Store
	hashes  *hashCounter
	entries []protocol.ModelEntry
	// keyPath is the pinned guild key and stampPath the stamp
	// cache's file: reborn (#308) rebuilds a store over the same
	// world, so a test that restarts the daemon shape reads these.
	keyPath   string
	stampPath string
}

type pemBlock struct{ PEM []byte }

// Weights is the shard's content: bytes that hash fast and mean
// nothing — the models are fake, the machinery is real.
var weights = []byte(
	"fake gguf weights — the hash is the verdict, not the bytes",
)

// hashCounter counts real hashes: the once-per-container pin needs
// the count, not a stub verdict.
type hashCounter struct {
	mu     sync.Mutex
	n      int
	inner  func(string) (string, error)
	misses int
}

func (h *hashCounter) hash(path string) (string, error) {
	h.mu.Lock()
	h.n++
	defer h.mu.Unlock()
	sum, err := h.inner(path)
	if err != nil {
		h.misses++
	}
	return sum, err
}

func (h *hashCounter) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func newFixture(t *testing.T) *fixture {
	return newFixtureWithLog(t, discardLogger())
}

func newFixtureWithLog(t *testing.T, log *slog.Logger) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, dir: dir}

	f.file = filepath.Join(dir, "mock-8b-q4.gguf")
	if err := os.WriteFile(f.file, weights, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(weights)
	f.sha = hex.EncodeToString(sum[:])

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.priv = priv
	f.pub = pemBlock{PEM: publicPEM(t, pub)}
	keyPath := filepath.Join(dir, "guild.pub")
	if err := os.WriteFile(keyPath, f.pub.PEM, 0o644); err != nil {
		t.Fatal(err)
	}
	f.keyPath = keyPath
	f.stampPath = filepath.Join(dir, "verify-stamps.json")

	f.entries = []protocol.ModelEntry{{
		ID:      "mock-8b-q4",
		Quant:   "q4_0",
		Context: 8192,
		TierMin: "t1",
		Files: []protocol.ModelFile{{
			Name:   "mock-8b-q4.gguf",
			SHA256: f.sha,
			Bytes:  int64(len(weights)),
			URL:    "https://guildhall.example/w/mock-8b-q4.gguf",
		}},
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: f.sha,
				Bytes:  int64(len(weights)),
			}},
		}},
	}}

	f.hashes = &hashCounter{inner: verifyHash}
	store, err := verify.New(verify.Config{
		KeyPath:   keyPath,
		Models:    f.models(),
		StampPath: f.stampPath,
		Hash:      f.hashes.hash,
		Log:       log,
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	f.store = store
	return f
}

// models is the fixture's configured model: the gguf container lane
// (#89) over the weights file in dir.
func (f *fixture) models() []verify.ModelLoc {
	return []verify.ModelLoc{{
		ID:        "mock-8b-q4",
		Base:      f.dir,
		Container: "gguf",
	}}
}

// reborn builds a second store over the fixture's world — the same
// weights file, the same pinned key, the same stamp file (#308's
// restart shape): the new lifetime's first pass must cache-hit the
// stamps the old lifetime banked, unless the file moved.
func (f *fixture) reborn(log *slog.Logger) *verify.Store {
	f.t.Helper()
	if log == nil {
		log = discardLogger()
	}
	store, err := verify.New(verify.Config{
		KeyPath:   f.keyPath,
		Models:    f.models(),
		StampPath: f.stampPath,
		Hash:      f.hashes.hash,
		Log:       log,
	})
	if err != nil {
		f.t.Fatalf("verify.New (reborn): %v", err)
	}
	return store
}

// assuranceOf reads one model's verified rung: the #84 assertions'
// view of Verified.
func assuranceOf(s *verify.Store, model string) (string, bool) {
	_, assurance, ok := s.Verified(model)
	return assurance, ok
}

// accept signs the fixture's current entries at version and hands
// the snapshot to the store, then waits out the worker's pass —
// SetCatalog enqueues, the pass lands asynchronously.
func (f *fixture) accept(version int, entries []protocol.ModelEntry) error {
	return f.acceptOn(f.store, version, entries)
}

// acceptOn is accept against an arbitrary store — the reborn one
// (#308) as often as the fixture's own.
func (f *fixture) acceptOn(
	store *verify.Store,
	version int,
	entries []protocol.ModelEntry,
) error {
	doc := catalog.Document{Version: version, Models: entries}
	signed, err := catalog.Sign(doc, f.priv)
	if err != nil {
		f.t.Fatalf("catalog.Sign: %v", err)
	}
	passes := store.Passes()
	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		f.t.Fatal("the verification pass never landed")
	}
	return nil
}

func TestCatalogSignatureGatesEverything(t *testing.T) {
	f := newFixture(t)

	// Unsigned: the signature field carries no ed25519 prefix.
	if err := f.store.SetCatalog(
		1,
		protocol.Catalog{Models: f.entries},
		"not-a-signature",
	); err == nil {
		t.Fatal("an unsigned catalog was accepted")
	}
	// Tampered: the body is flipped after signing — one hash byte in
	// one entry poisons the whole snapshot.
	signed := f.mustSign(1, f.entries)
	tampered := deepCopyEntries(f.entries)
	tampered[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		tampered[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.store.SetCatalog(
		signed.Version,
		protocol.Catalog{Models: tampered},
		signed.Signature,
	); err == nil {
		t.Fatal("a tampered catalog was accepted")
	}
	// Wrong key: a valid signature from a stranger.
	_, stranger, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed = f.mustSignWith(1, f.entries, stranger)
	if err := f.store.SetCatalog(
		signed.Version,
		protocol.Catalog{Models: f.entries},
		signed.Signature,
	); err == nil {
		t.Fatal("a catalog from an unknown key was accepted")
	}
	// The later monotonicity checks sign against these.
	old := f.mustSign(1, f.entries)

	// Nothing verified through the refusals — no model verifies
	// without an accepted catalog behind it.
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model verified with no accepted catalog")
	}
	if n := f.hashes.count(); n != 0 {
		t.Fatalf(
			"%d hashes ran before any catalog was accepted — refused catalogs must "+
				"not touch files",
			n,
		)
	}

	// The honest snapshot lands, and the model verifies hash-verified
	// with the manifest's digest.
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	digest, _, ok := f.store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal("the verified catalog did not verify its model")
	}
	if digest == "" {
		t.Fatalf("Verified digest = %q; want the container set's digest", digest)
	}
	// The rung the ad claims for hashed weights: the byte guarantee
	// (#84) — the ad's assurance field reads hash-verified.
	if assurance, _ := assuranceOf(
		f.store,
		"mock-8b-q4",
	); assurance != protocol.AssuranceHashVerified {
		t.Fatalf(
			"assurance = %q, want hash-verified: the container was hashed against "+
				"the manifest",
			assurance,
		)
	}

	// The carry-over pin (§4): a refused catalog leaves the last
	// accepted one in force. A snapshot signed over the honest v1
	// bytes at version 2, then sent with a tampered body and that
	// signature: the signature no longer covers the body — refused,
	// and v1's verification survives untouched.
	before := f.hashes.count()
	honest2 := f.mustSign(2, f.entries)
	tamperedBody := deepCopyEntries(f.entries)
	tamperedBody[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		tamperedBody[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.store.SetCatalog(
		honest2.Version,
		protocol.Catalog{Models: tamperedBody},
		honest2.Signature,
	); err == nil {
		t.Fatal("the tampered v2 was accepted")
	}
	digest2, _, ok := f.store.Verified("mock-8b-q4")
	if !ok || digest2 != digest {
		t.Fatalf(
			"after a refused catalog: verified=%v digest=%q, want the accepted v1's %q",
			ok,
			digest2,
			digest,
		)
	}
	if got := f.hashes.count(); got != before {
		t.Fatalf(
			"%d hashes ran for a refused catalog — a refusal touches no files",
			got-before,
		)
	}

	// Monotonicity: with v2 accepted, the older validly-signed
	// snapshot is a regression — refused. And a same-version,
	// different-bytes snapshot: one of the two lies, and the store
	// cannot tell which — refused.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	if err := f.store.SetCatalog(
		old.Version,
		old.Catalog,
		old.Signature,
	); err == nil {
		t.Fatal("a version regression was accepted")
	}
	tamperedV2 := deepCopyEntries(f.entries)
	tamperedV2[0].Quant = "q8_0"
	resigned := f.mustSign(2, tamperedV2)
	if err := f.store.SetCatalog(
		resigned.Version,
		protocol.Catalog{Models: tamperedV2},
		resigned.Signature,
	); err == nil {
		t.Fatal("a same-version different-bytes catalog was accepted")
	}
	digest3, _, ok := f.store.Verified("mock-8b-q4")
	if !ok || digest3 != digest {
		t.Fatalf(
			"verified=%v digest=%q after the refusals, want v1's %q",
			ok,
			digest3,
			digest,
		)
	}
}

func TestMismatchedContainerFileRefusesTheModel(t *testing.T) {
	f := newFixture(t)

	// One byte flipped in one set file: the hash refuses the model,
	// and the ad carries nothing for it. (A copy: the fixture's own
	// entries stay honest for the repair half below.)
	corrupt := deepCopyEntries(f.entries)
	corrupt[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		corrupt[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.accept(1, corrupt); err != nil {
		t.Fatalf("accept: %v", err) // the catalog itself is signed and fine
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model with a mismatched container file verified")
	}

	// The honest bytes repair it — no restart, just the catalog.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept honest: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("the honest bytes did not verify after the refusal")
	}
}

func TestDigestIsTheManifests(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	digest, _, _ := f.store.Verified("mock-8b-q4")

	// The digest's domain: name, sha256, size — canonical lines over
	// the manifest's files, sha256'd, "sha256:" prefixed (§3's
	// shape). Computed here from the same bytes the manifest names.
	domain := "mock-8b-q4.gguf\x00" + f.sha + "\x00" + strconv.Itoa(
		len(weights),
	) + "\n"
	sum := sha256.Sum256([]byte(domain))
	want := "sha256:" + hex.EncodeToString(sum[:])
	if digest != want {
		t.Fatalf("digest = %q, want %q", digest, want)
	}

	// The same container re-signed at another version digests the
	// same: the version is not part of an artifact's identity.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	if d2, _, _ := f.store.Verified("mock-8b-q4"); d2 != digest {
		t.Fatalf("digest moved across versions: %q then %q", digest, d2)
	}

	// The guildhall's attestation gate (#44) recomputes the digest
	// from the signed entry with the shared function — the two sides
	// must name the same container or the gate refuses what the
	// daemon honestly verified.
	gd, ok := catalog.ManifestDigest(&f.entries[0])
	if !ok || gd != digest {
		t.Fatalf(
			"catalog.ManifestDigest = %q, %v; want the daemon's %q",
			gd,
			ok,
			digest,
		)
	}
}

func TestVerificationIsOncePerContainer(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	first := f.hashes.count()
	if first == 0 {
		t.Fatal("the first verification never hashed the container")
	}

	// The guildhall republishes on every change (§4): a republish of
	// the same manifest re-verifies nothing — the stamp (path, size,
	// mtime, expected hash) is the cache key.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("republish: %v", err)
	}
	if got := f.hashes.count(); got != first {
		t.Fatalf(
			"%d hashes after a republish of unchanged bytes, want %d — verification "+
				"is once per container, not per catalog arrival",
			got,
			first,
		)
	}

	// A touched file re-verifies: size changed, stamp misses, hash
	// runs, mismatch refuses. The cache never outlives the bytes.
	if err := os.WriteFile(f.file, append(weights, 'x'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.accept(3, f.entries); err != nil {
		t.Fatalf("accept after touch: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a file modified after verification stayed verified")
	}
	if got := f.hashes.count(); got == first {
		t.Fatal("a changed file was not re-hashed")
	}
}

func TestVerifiedIsAPureCacheRead(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	// The read path the advertisement heartbeat uses: no I/O, so the
	// count the read path observes cannot move — never per request,
	// never per heartbeat.
	before := f.hashes.count()
	for i := 0; i < 50; i++ {
		f.store.Verified("mock-8b-q4")
	}
	if got := f.hashes.count(); got != before {
		t.Fatalf(
			"%d hashes on the read path — hashing is once per container, never per "+
				"request",
			got-before,
		)
	}
}

// TestSupersededPassDropsResults pins the apply-time high-water
// check: two snapshots accepted back to back — the second refusing
// the model — must land as v3's refusal, not as the stale v2's
// verification. FIFO alone would apply v2 last if v3's pass ran
// first; the supersession check is what keeps the newest accepted
// snapshot the one in force.
func TestSupersededPassDropsResults(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}

	refused := deepCopyEntries(f.entries)
	refused[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		refused[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.accept(3, refused); err != nil {
		t.Fatalf("accept v3: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("the newest accepted snapshot's refusal did not hold")
	}
}

func TestWaitWakesOnSet(t *testing.T) {
	f := newFixture(t)
	gen := f.store.Generation()
	done := make(chan struct{})
	go func() {
		f.store.Wait(context.Background(), gen)
		close(done)
	}()

	// The set lands asynchronously; the wait must wake without a
	// timeout's help. A generous outer bound keeps a broken store
	// from hanging the test suite.
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Wait never woke on the verified set's move")
	}
}
