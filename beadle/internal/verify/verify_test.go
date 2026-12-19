package verify_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/verify"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// The verify-before-load pins (issue #43): the catalog's signature
// gates everything, a mismatched shard refuses the model, a build
// floor above the pinned engine's build refuses gracefully, the
// digest is the manifest's, and verification is once per download
// — the cache-hit path pinned by a counting hash.

// fixture is one test's world: a guild key, a signed catalog over
// a real small weights file, and a store pinned to the public key.
type fixture struct {
	t       *testing.T
	dir     string
	pub     pemBlock
	priv    ed25519.PrivateKey
	file    string // the weights shard on disk
	sha     string // its real digest
	store   *verify.Store
	hashes  *hashCounter
	entries []protocol.ModelEntry
}

type pemBlock struct{ PEM []byte }

// Weights is the shard's content: bytes that hash fast and mean
// nothing — the models are fake, the machinery is real.
var weights = []byte("fake gguf weights — the hash is the verdict, not the bytes")

// hashCounter counts real hashes: the once-per-download pin needs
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
	h.mu.Unlock()
	return h.inner(path)
}

func (h *hashCounter) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

func newFixture(t *testing.T) *fixture {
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

	f.entries = []protocol.ModelEntry{{
		ID:             "mock-8b-q4",
		Quant:          "q4_0",
		Context:        8192,
		TierMin:        "t1",
		EngineBuildMin: 0,
		Files: []protocol.ModelFile{{
			Name:   "mock-8b-q4.gguf",
			SHA256: f.sha,
			Bytes:  int64(len(weights)),
			URL:    "https://guildhall.example/w/mock-8b-q4.gguf",
		}},
	}}

	f.hashes = &hashCounter{inner: verifyHash}
	store, err := verify.New(verify.Config{
		KeyPath: keyPath,
		Build:   0,
		Models:  []verify.ModelLoc{{ID: "mock-8b-q4", Base: f.file}},
		Hash:    f.hashes.hash,
		Log:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	f.store = store
	return f
}

// assuranceOf reads one model's verified rung: the #84 assertions'
// view of Verified.
func assuranceOf(s *verify.Store, model string) (string, bool) {
	_, _, assurance, ok := s.Verified(model)
	return assurance, ok
}

// accept signs the fixture's current entries at version and hands
// the snapshot to the store, then waits out the worker's pass —
// SetCatalog enqueues, the pass lands asynchronously.
func (f *fixture) accept(version int, entries []protocol.ModelEntry) error {
	doc := catalog.Document{Version: version, Models: entries}
	signed, err := catalog.Sign(doc, f.priv)
	if err != nil {
		f.t.Fatalf("catalog.Sign: %v", err)
	}
	passes := f.store.Passes()
	if err := f.store.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !f.store.WaitPass(ctx, passes) {
		f.t.Fatal("the verification pass never landed")
	}
	return nil
}

// acceptWith is accept against a store other than the fixture's —
// the per-case stores the container-lane test builds.
func (f *fixture) acceptWith(store *verify.Store, version int, entries []protocol.ModelEntry) error {
	doc := catalog.Document{Version: version, Models: entries}
	signed, err := catalog.Sign(doc, f.priv)
	if err != nil {
		f.t.Fatalf("catalog.Sign: %v", err)
	}
	passes := store.Passes()
	if err := store.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err != nil {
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
	if err := f.store.SetCatalog(1, protocol.Catalog{Models: f.entries}, "not-a-signature"); err == nil {
		t.Fatal("an unsigned catalog was accepted")
	}
	// Tampered: the body is flipped after signing — one hash byte in
	// one entry poisons the whole snapshot.
	signed := f.mustSign(1, f.entries)
	tampered := deepCopyEntries(f.entries)
	tampered[0].Files[0].SHA256 = flipHexByte(tampered[0].Files[0].SHA256)
	if err := f.store.SetCatalog(signed.Version, protocol.Catalog{Models: tampered}, signed.Signature); err == nil {
		t.Fatal("a tampered catalog was accepted")
	}
	// Wrong key: a valid signature from a stranger.
	_, stranger, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed = f.mustSignWith(1, f.entries, stranger)
	if err := f.store.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err == nil {
		t.Fatal("a catalog from an unknown key was accepted")
	}
	// The later monotonicity checks sign against these.
	old := f.mustSign(1, f.entries)

	// Nothing verified through the refusals — no load path exists
	// for a model without an accepted catalog behind it.
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model verified with no accepted catalog")
	}
	if n := f.hashes.count(); n != 0 {
		t.Fatalf("%d hashes ran before any catalog was accepted — refused catalogs must not touch files", n)
	}

	// The honest snapshot lands, and the model verifies.
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	digest, artifact, _, ok := f.store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal("the verified catalog did not verify its model")
	}
	if digest == "" || artifact != f.file {
		t.Fatalf("Verified = %q, %q; want a digest and the shard path", digest, artifact)
	}
	// The rung the ad claims for hashed weights: the byte guarantee
	// (#84) — the ad's assurance field reads hash-verified.
	if assurance, _ := assuranceOf(f.store, "mock-8b-q4"); assurance != protocol.AssuranceHashVerified {
		t.Fatalf("assurance = %q, want hash-verified: the weights were hashed against the manifest", assurance)
	}

	// The carry-over pin (§4): a refused catalog leaves the last
	// accepted one in force. A snapshot signed over the honest v1
	// bytes at version 2, then sent with a tampered body and that
	// signature: the signature no longer covers the body — refused,
	// and v1's verification survives untouched.
	before := f.hashes.count()
	honest2 := f.mustSign(2, f.entries)
	tamperedBody := deepCopyEntries(f.entries)
	tamperedBody[0].Files[0].SHA256 = flipHexByte(tamperedBody[0].Files[0].SHA256)
	if err := f.store.SetCatalog(honest2.Version, protocol.Catalog{Models: tamperedBody}, honest2.Signature); err == nil {
		t.Fatal("the tampered v2 was accepted")
	}
	digest2, _, _, ok := f.store.Verified("mock-8b-q4")
	if !ok || digest2 != digest {
		t.Fatalf("after a refused catalog: verified=%v digest=%q, want the accepted v1's %q", ok, digest2, digest)
	}
	if got := f.hashes.count(); got != before {
		t.Fatalf("%d hashes ran for a refused catalog — a refusal touches no files", got-before)
	}

	// Monotonicity: with v2 accepted, the older validly-signed
	// snapshot is a regression — refused. And a same-version,
	// different-bytes snapshot: one of the two lies, and the store
	// cannot tell which — refused.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	if err := f.store.SetCatalog(old.Version, old.Catalog, old.Signature); err == nil {
		t.Fatal("a version regression was accepted")
	}
	tamperedV2 := deepCopyEntries(f.entries)
	tamperedV2[0].Quant = "q8_0"
	resigned := f.mustSign(2, tamperedV2)
	if err := f.store.SetCatalog(resigned.Version, resigned.Catalog, resigned.Signature); err == nil {
		t.Fatal("a same-version different-bytes catalog was accepted")
	}
	digest3, _, _, ok := f.store.Verified("mock-8b-q4")
	if !ok || digest3 != digest {
		t.Fatalf("verified=%v digest=%q after the refusals, want v1's %q", ok, digest3, digest)
	}
}

func TestMismatchedShardRefusesTheModel(t *testing.T) {
	f := newFixture(t)

	// One byte flipped in one shard: the hash refuses the model, and
	// the ad carries nothing for it. (A copy: the fixture's own
	// entries stay honest for the repair half below.)
	corrupt := deepCopyEntries(f.entries)
	corrupt[0].Files[0].SHA256 = flipHexByte(corrupt[0].Files[0].SHA256)
	if err := f.accept(1, corrupt); err != nil {
		t.Fatalf("accept: %v", err) // the catalog itself is signed and fine
	}
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model with a mismatched shard verified")
	}

	// The honest bytes repair it — no restart, just the catalog.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept honest: %v", err)
	}
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("the honest shards did not verify after the refusal")
	}
}

func TestBuildFloorRefusesGracefully(t *testing.T) {
	f := newFixture(t)

	future := deepCopyEntries(f.entries)
	future[0].EngineBuildMin = 9999 // the pinned engine is build 0
	if err := f.accept(1, future); err != nil {
		t.Fatalf("accept: %v", err)
	}
	// Graceful, not fatal: the catalog is accepted, the model alone
	// is refused — never advertised, never a crash.
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model above the pinned engine's build verified")
	}

	// A floor the engine meets is fine — new engine + old quant.
	old := deepCopyEntries(f.entries)
	old[0].EngineBuildMin = 0
	if err := f.accept(2, old); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("a model at the engine's build did not verify")
	}
}

// TestAttachedSkipsTheBuildFloor pins #83's scoping on the beadle
// half: the floor is the pinned llama.cpp bundle's build, and an
// attached node's engine is the member's — so a store configured
// Attached verifies a model whose manifest floors far above build 0.
// The same catalog still refuses on the guild-built fixture above.
func TestAttachedSkipsTheBuildFloor(t *testing.T) {
	f := newAttachedFixture(t)

	future := deepCopyEntries(f.entries)
	future[0].EngineBuildMin = 9999
	if err := f.accept(1, future); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("an attached node refused a model on the guild bundle's floor")
	}
	// An attach config that names a local weights path is still the
	// hash lane (#84): the artifact was hashed, so the ad claims the
	// byte guarantee, not declared.
	if assurance, _ := assuranceOf(f.store, "mock-8b-q4"); assurance != protocol.AssuranceHashVerified {
		t.Fatalf("assurance = %q, want hash-verified: a local artifact was hashed", assurance)
	}
}

// newAttachedFixture is newFixture with the store rebuilt in attach
// mode (#80, #83): same weights, same key, same catalog — only the
// mode differs.
func newAttachedFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	keyPath := filepath.Join(f.dir, "guild.pub")
	store, err := verify.New(verify.Config{
		KeyPath:  keyPath,
		Build:    0,
		Attached: true,
		Models:   []verify.ModelLoc{{ID: "mock-8b-q4", Base: f.file}},
		Hash:     f.hashes.hash,
		Log:      discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	f.store = store
	return f
}

func TestDigestIsTheManifests(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	digest, _, _, _ := f.store.Verified("mock-8b-q4")

	// The digest's domain: name, sha256, size — canonical lines over
	// the manifest's files, sha256'd, "sha256:" prefixed (§3's
	// shape). Computed here from the same bytes the manifest names.
	domain := "mock-8b-q4.gguf\x00" + f.sha + "\x00" + strconv.Itoa(len(weights)) + "\n"
	sum := sha256.Sum256([]byte(domain))
	want := "sha256:" + hex.EncodeToString(sum[:])
	if digest != want {
		t.Fatalf("digest = %q, want %q", digest, want)
	}

	// The same artifact re-signed at another version digests the
	// same: the version is not part of an artifact's identity.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	if d2, _, _, _ := f.store.Verified("mock-8b-q4"); d2 != digest {
		t.Fatalf("digest moved across versions: %q then %q", digest, d2)
	}

	// The guildhall's attestation gate (#44) recomputes the digest
	// from the signed entry with the shared function — the two sides
	// must name the same artifact or the gate refuses what the
	// beadle honestly verified.
	gd, ok := catalog.ManifestDigest(&f.entries[0])
	if !ok || gd != digest {
		t.Fatalf("catalog.ManifestDigest = %q, %v; want the beadle's %q", gd, ok, digest)
	}
}

func TestVerificationIsOncePerDownload(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	first := f.hashes.count()
	if first == 0 {
		t.Fatal("the first verification never hashed the shard")
	}

	// The guildhall republishes on every change (§4): a republish of
	// the same manifest re-verifies nothing — the stamp (path, size,
	// mtime, expected hash) is the cache key.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("republish: %v", err)
	}
	if got := f.hashes.count(); got != first {
		t.Fatalf("%d hashes after a republish of unchanged bytes, want %d — verification is once per download, not per catalog arrival", got, first)
	}

	// A touched shard re-verifies: size changed, stamp misses, hash
	// runs, mismatch refuses. The cache never outlives the bytes.
	if err := os.WriteFile(f.file, append(weights, 'x'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.accept(3, f.entries); err != nil {
		t.Fatalf("accept after touch: %v", err)
	}
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a shard modified after verification stayed verified")
	}
	if got := f.hashes.count(); got == first {
		t.Fatal("a changed shard was not re-hashed")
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
		t.Fatalf("%d hashes on the read path — hashing is once per download, never per request", got-before)
	}
}

func TestFetchFetchesThenVerifies(t *testing.T) {
	dir := t.TempDir()
	sum := sha256.Sum256(weights)
	sha := hex.EncodeToString(sum[:])
	file := filepath.Join(dir, "shard.gguf")

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	keyPath := filepath.Join(dir, "guild.pub")
	if err := os.WriteFile(keyPath, publicPEM(t, pub), 0o644); err != nil {
		t.Fatal(err)
	}

	fetches := 0
	store, err := verify.New(verify.Config{
		KeyPath: keyPath,
		Build:   0,
		Models:  []verify.ModelLoc{{ID: "m", Base: file}},
		Fetch: func(url, dest string) error {
			fetches++
			if url != "https://guildhall.example/w/shard.gguf" {
				t.Errorf("fetch url = %q", url)
			}
			return os.WriteFile(dest, weights, 0o644)
		},
		Log: discardLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	entry := protocol.ModelEntry{
		ID: "m", Quant: "q4_0", Context: 1, TierMin: "t1",
		Files: []protocol.ModelFile{{Name: "shard.gguf", SHA256: sha, Bytes: int64(len(weights)), URL: "https://guildhall.example/w/shard.gguf"}},
	}
	doc := catalog.Document{Version: 1, Models: []protocol.ModelEntry{entry}}
	signed, err := catalog.Sign(doc, priv)
	if err != nil {
		t.Fatal(err)
	}
	// The shard is missing: fetched from the manifest's url, then
	// hashed — fetch, verify, load, in that order. The pass is the
	// worker's; wait it out before reading its results.
	passes := store.Passes()
	if err := store.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err != nil {
		t.Fatalf("accept: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		t.Fatal("the verification pass never landed")
	}
	if fetches != 1 {
		t.Fatalf("%d fetches, want 1", fetches)
	}
	if _, artifact, _, ok := store.Verified("m"); !ok || artifact != file {
		t.Fatalf("verified artifact = %q, %v; want %q", artifact, ok, file)
	}

	// A lying source: the fetched bytes fail the manifest hash and
	// the model refuses — the transport is never the trust.
	bad := entry
	bad.Files[0].SHA256 = flipHexByte(sha)
	doc2 := catalog.Document{Version: 2, Models: []protocol.ModelEntry{bad}}
	signed2, err := catalog.Sign(doc2, priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	passes = store.Passes()
	if err := store.SetCatalog(signed2.Version, signed2.Catalog, signed2.Signature); err != nil {
		t.Fatalf("accept: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if !store.WaitPass(ctx2, passes) {
		t.Fatal("the second pass never landed")
	}
	if _, _, _, ok := store.Verified("m"); ok {
		t.Fatal("fetched bytes that fail the manifest hash verified anyway")
	}
}

// TestAttachedModelVerifiesDeclared pins the declared rung (#84,
// #79's ladder): a path-less URL-mode model has no local artifact,
// so the catalog pass never fetches or hashes — and it still
// verifies, at the catalog's word alone: ok with an empty digest and
// artifact, the ad's assurance field declared. Routing is the
// guildhall's policy floor's call, not this gate's.
func TestAttachedModelVerifiesDeclared(t *testing.T) {
	f := newFixture(t)
	fetched := 0
	store, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Build:   0,
		Models:  []verify.ModelLoc{{ID: "mock-8b-q4", Attached: true}},
		Fetch: func(url, dest string) error {
			fetched++
			return fmt.Errorf("attach mode must never fetch: %s -> %s", url, dest)
		},
		Hash: f.hashes.hash,
		Log:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	signed := f.mustSign(1, f.entries)
	passes := store.Passes()
	if err := store.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !store.WaitPass(ctx, passes) {
		t.Fatal("the verification pass never landed")
	}
	digest, artifact, assurance, ok := store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal("a cataloged attached model did not verify at the declared rung")
	}
	if digest != "" || artifact != "" {
		t.Errorf("declared verification named digest %q artifact %q — want both empty: nothing was hashed or loaded", digest, artifact)
	}
	if assurance != protocol.AssuranceDeclared {
		t.Errorf("assurance = %q, want declared", assurance)
	}
	if fetched != 0 {
		t.Errorf("the verifier fetched %d shard(s) for an attached model — attach mode must never fetch", fetched)
	}

	// The intersection rule (#79): the catalog's word is the whole
	// claim, so an uncataloged attached model still refuses — never
	// advertised, whatever the engine's health says.
	store2, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Build:   0,
		Models:  []verify.ModelLoc{{ID: "not-in-catalog", Attached: true}},
		Fetch:   func(url, dest string) error { return fmt.Errorf("attach mode must never fetch") },
		Hash:    f.hashes.hash,
		Log:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	passes = store2.Passes()
	if err := store2.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if !store2.WaitPass(ctx2, passes) {
		t.Fatal("the second pass never landed")
	}
	if _, _, _, ok := store2.Verified("not-in-catalog"); ok {
		t.Error("an uncataloged attached model verified — the intersection gate is not fail-closed")
	}
}

// TestAttachedContainerVerifiesHashed pins the container lane
// (#89): an attached model that declares which catalog container
// its engine loads (and where it lies) verifies hash-verified —
// the set's manifest digest, no artifact (nothing spawns), and
// never a fetch: the bytes are hashed where they lie, and a missing
// set file is a refusal, not a download.
func TestAttachedContainerVerifiesHashed(t *testing.T) {
	f := newFixture(t)
	snap := filepath.Join(f.dir, "snapshot")
	if err := os.Mkdir(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	index := []byte(`{"model-00001-of-00002.safetensors": {"weight_map": "a stand-in index"}}`)
	shardA := append([]byte(nil), weights...)
	shardB := []byte("the second shard's filler bytes")
	for name, b := range map[string][]byte{
		"model.safetensors.index.json":     index,
		"model-00001-of-00002.safetensors": shardA,
		"model-00002-of-00002.safetensors": shardB,
	} {
		if err := os.WriteFile(filepath.Join(snap, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sha := func(b []byte) string {
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}
	set := protocol.ArtifactSet{Format: "safetensors", Files: []protocol.ModelFile{
		{Name: "model.safetensors.index.json", SHA256: sha(index), Bytes: int64(len(index))},
		{Name: "model-00001-of-00002.safetensors", SHA256: sha(shardA), Bytes: int64(len(shardA))},
		{Name: "model-00002-of-00002.safetensors", SHA256: sha(shardB), Bytes: int64(len(shardB))},
	}}

	fetched := 0
	newStore := func(model string) *verify.Store {
		t.Helper()
		store, err := verify.New(verify.Config{
			KeyPath:  filepath.Join(f.dir, "guild.pub"),
			Build:    0,
			Attached: true,
			Models:   []verify.ModelLoc{{ID: "mock-8b-q4", Base: snap, Container: model}},
			Fetch: func(url, dest string) error {
				fetched++
				return fmt.Errorf("attach mode must never fetch: %s -> %s", url, dest)
			},
			Hash: f.hashes.hash,
			Log:  discardLogger(),
		})
		if err != nil {
			t.Fatalf("verify.New: %v", err)
		}
		return store
	}
	accept := func(store *verify.Store, entries []protocol.ModelEntry) {
		t.Helper()
		doc := catalog.Document{Version: 1, Models: entries}
		signed, err := catalog.Sign(doc, f.priv)
		if err != nil {
			t.Fatalf("catalog.Sign: %v", err)
		}
		passes := store.Passes()
		if err := store.SetCatalog(signed.Version, signed.Catalog, signed.Signature); err != nil {
			t.Fatalf("SetCatalog: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if !store.WaitPass(ctx, passes) {
			t.Fatal("the verification pass never landed")
		}
	}

	// The happy lane: every set file hashed in place, the ad carries
	// the set's digest at the byte rung.
	entries := deepCopyEntries(f.entries)
	entries[0].Artifacts = []protocol.ArtifactSet{set}
	store := newStore("safetensors")
	accept(store, entries)
	digest, artifact, assurance, ok := store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal("a declared container set did not verify")
	}
	want, _ := catalog.FilesDigest(set.Files)
	if digest != want {
		t.Errorf("digest = %q, want the set's manifest digest %q", digest, want)
	}
	if artifact != "" {
		t.Errorf("artifact = %q, want empty: nothing spawns in attach mode", artifact)
	}
	if assurance != protocol.AssuranceHashVerified {
		t.Errorf("assurance = %q, want hash-verified: the declared bytes were hashed", assurance)
	}
	if fetched != 0 {
		t.Errorf("the verifier fetched %d file(s) for a declared container — attach mode must never fetch", fetched)
	}

	// The guildhall's half of the gate: the digest the ad carries is
	// the signed set's, so #44's recomputation answers yes.
	attested, _ := catalog.FilesDigest(entries[0].Artifacts[0].Files)
	if attested != digest {
		t.Errorf("attestation candidate %q does not match the ad's digest %q", attested, digest)
	}

	// A missing set file refuses the model — the container must be
	// on disk, and the fetch that would fill the hole never runs.
	if err := os.Remove(filepath.Join(snap, "model-00002-of-00002.safetensors")); err != nil {
		t.Fatal(err)
	}
	store = newStore("safetensors")
	accept(store, entries)
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("a container with a missing shard verified")
	}
	if fetched != 0 {
		t.Errorf("the missing shard was fetched %d time(s) — attach mode never fetches", fetched)
	}

	// A tampered shard refuses the model.
	if err := os.WriteFile(filepath.Join(snap, "model-00002-of-00002.safetensors"), []byte("substituted bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	store = newStore("safetensors")
	accept(store, entries)
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("a tampered container shard verified")
	}

	// Naming a container the entry does not carry refuses the model:
	// the declaration is the whole lane, and the wrong format is no
	// format at all.
	store = newStore("rad")
	accept(store, entries)
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model verified against a container format its entry does not carry")
	}

	// One-file containers verify the same lane: a .rad container and
	// a second GGUF are hashed in place like the safetensors set.
	rad := []byte("the radiance container's bytes")
	if err := os.WriteFile(filepath.Join(snap, "mock-8b-q4.rad"), rad, 0o644); err != nil {
		t.Fatal(err)
	}
	entries[0].Artifacts = append(entries[0].Artifacts, protocol.ArtifactSet{Format: "rad", Files: []protocol.ModelFile{
		{Name: "mock-8b-q4.rad", SHA256: sha(rad), Bytes: int64(len(rad))},
	}})
	store = newStore("rad")
	accept(store, entries)
	digest, _, assurance, ok = store.Verified("mock-8b-q4")
	if !ok || assurance != protocol.AssuranceHashVerified {
		t.Fatalf("a .rad container did not verify hash-verified (ok=%v assurance=%q)", ok, assurance)
	}
	want, _ = catalog.FilesDigest(entries[0].Artifacts[1].Files)
	if digest != want {
		t.Errorf(".rad digest = %q, want %q", digest, want)
	}
}

// TestAttachedPathLaneNeverFetches pins the honesty rule on the
// plain attached hash lane too: an attach config that names a local
// weights path hashes what lies there, and a missing shard is a
// refusal — never a download that would vouch for weights the
// member's engine never loaded.
func TestAttachedPathLaneNeverFetches(t *testing.T) {
	f := newFixture(t)
	if err := os.Remove(f.file); err != nil {
		t.Fatal(err)
	}
	fetched := 0
	store, err := verify.New(verify.Config{
		KeyPath:  filepath.Join(f.dir, "guild.pub"),
		Build:    0,
		Attached: true,
		Models:   []verify.ModelLoc{{ID: "mock-8b-q4", Base: f.file}},
		Fetch: func(url, dest string) error {
			fetched++
			return fmt.Errorf("attach mode must never fetch: %s -> %s", url, dest)
		},
		Hash: f.hashes.hash,
		Log:  discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	if err := f.acceptWith(store, 1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, _, ok := store.Verified("mock-8b-q4"); ok {
		t.Fatal("an attached model with a missing weights file verified")
	}
	if fetched != 0 {
		t.Errorf("the verifier fetched %d shard(s) on an attached node — attach mode never fetches", fetched)
	}
}

func TestParseEngineBuild(t *testing.T) {
	cases := map[string]int{
		"llama.cpp b1234":        1234,
		"mock-engine b0":         0,
		"llama.cpp b1234 vulkan": 1234,
		"engine":                 0,
		"engine b":               0,
		"engine bx4":             0,
		"":                       0,
	}
	for identity, want := range cases {
		if got := verify.ParseEngineBuild(identity); got != want {
			t.Errorf("ParseEngineBuild(%q) = %d, want %d", identity, got, want)
		}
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
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept v1: %v", err)
	}

	// v2 verifies the model; v3 floors it above the engine's build.
	// Both accepted (their signatures are honest); enqueued back to
	// back so v2's pass can never finish before v3 is queued.
	refusing := deepCopyEntries(f.entries)
	refusing[0].EngineBuildMin = 9999
	v2 := f.mustSign(2, f.entries)
	v3 := f.mustSign(3, refusing)
	passes := f.store.Passes()
	for _, s := range []catalog.Signed{v2, v3} {
		if err := f.store.SetCatalog(s.Version, s.Catalog, s.Signature); err != nil {
			t.Fatalf("accept v%d: %v", s.Version, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Two passes land: v2's (superseded) and v3's (applied).
	if !f.store.WaitPass(ctx, passes+1) {
		t.Fatal("the queued passes never landed")
	}
	if _, _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("the superseded v2's verification outlived the accepted v3's refusal — a stale pass rolled the store back")
	}
	if v := f.store.Generation(); v == 0 {
		t.Fatal("the accepted v3 never moved the generation")
	}
}

func TestWaitWakesOnSet(t *testing.T) {
	f := newFixture(t)
	gen := f.store.Generation()
	done := make(chan bool, 1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- f.store.Wait(ctx, gen) }()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("Wait returned before any catalog landed")
	default:
	}
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("Wait reported ctx end instead of the catalog")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait never woke on the accepted catalog")
	}
	cancel()
}

// --- helpers ---

func (f *fixture) mustSign(version int, entries []protocol.ModelEntry) catalog.Signed {
	return f.mustSignWith(version, entries, f.priv)
}

func (f *fixture) mustSignWith(version int, entries []protocol.ModelEntry, key ed25519.PrivateKey) catalog.Signed {
	signed, err := catalog.Sign(catalog.Document{Version: version, Models: entries}, key)
	if err != nil {
		f.t.Fatalf("catalog.Sign: %v", err)
	}
	return signed
}

func deepCopyEntries(in []protocol.ModelEntry) []protocol.ModelEntry {
	b, err := json.Marshal(in)
	if err != nil {
		panic(err)
	}
	var out []protocol.ModelEntry
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func flipHexByte(s string) string {
	if s == "" {
		return "ff"
	}
	first := s[0]
	if first == '0' {
		return "1" + s[1:]
	}
	return "0" + s[1:]
}

func publicPEM(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	// The guildhall's keygen prints the PKIX PEM; the fixture writes
	// the same shape the catalog loader expects (PUBLIC KEY block,
	// PKIX bytes).
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func verifyHash(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
