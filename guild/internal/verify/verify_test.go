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

type fixture struct {
	t       *testing.T
	dir     string
	pub     pemBlock
	priv    ed25519.PrivateKey
	file    string
	sha     string
	store   *verify.Store
	hashes  *hashCounter
	entries []protocol.ModelEntry

	keyPath   string
	stampPath string
}

type pemBlock struct{ PEM []byte }

var weights = []byte(
	"fake gguf weights — the hash is the verdict, not the bytes",
)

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

func (f *fixture) models() []verify.ModelLoc {
	return []verify.ModelLoc{{
		ID:        "mock-8b-q4",
		Base:      f.dir,
		Container: "gguf",
	}}
}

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

func assuranceOf(s *verify.Store, model string) (string, bool) {
	_, assurance, ok := s.Verified(model)
	return assurance, ok
}

func (f *fixture) accept(version int, entries []protocol.ModelEntry) error {
	return f.acceptOn(f.store, version, entries)
}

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

	if err := f.store.SetCatalog(
		1,
		protocol.Catalog{Models: f.entries},
		"not-a-signature",
	); err == nil {
		t.Fatal("an unsigned catalog was accepted")
	}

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

	old := f.mustSign(1, f.entries)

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

	corrupt := deepCopyEntries(f.entries)
	corrupt[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		corrupt[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.accept(1, corrupt); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model with a mismatched container file verified")
	}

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

	domain := "mock-8b-q4.gguf\x00" + f.sha + "\x00" + strconv.Itoa(
		len(weights),
	) + "\n"
	sum := sha256.Sum256([]byte(domain))
	want := "sha256:" + hex.EncodeToString(sum[:])
	if digest != want {
		t.Fatalf("digest = %q, want %q", digest, want)
	}

	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	if d2, _, _ := f.store.Verified("mock-8b-q4"); d2 != digest {
		t.Fatalf("digest moved across versions: %q then %q", digest, d2)
	}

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
