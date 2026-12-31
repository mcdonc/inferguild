package verify_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
	store   *verify.Store
	entries []protocol.ModelEntry

	keyPath string
}

type pemBlock struct{ PEM []byte }

func newFixture(t *testing.T) *fixture {
	return newFixtureWithLog(t, discardLogger())
}

func newFixtureWithLog(t *testing.T, log *slog.Logger) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, dir: dir}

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

	f.entries = []protocol.ModelEntry{{
		ID:      "mock-8b-q4",
		Quant:   "q4_0",
		Context: 8192,
		TierMin: "t1",
	}}

	store, err := verify.New(verify.Config{
		KeyPath: keyPath,
		Models:  f.models(),
		Log:     log,
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	f.store = store
	return f
}

func (f *fixture) models() []verify.ModelLoc {
	return []verify.ModelLoc{{
		ID:      "mock-8b-q4",
		Quant:   "q4_0",
		Context: 8192,
	}}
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
	// The store applies synchronously: the snapshot answers before
	// SetCatalog returns (#539).
	return store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	)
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
	tampered[0].Quant = "q8_0"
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
	if _, ok := f.store.Cataloged("mock-8b-q4"); ok {
		t.Fatal("a refused catalog left an entry behind")
	}

	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	digest, assurance, ok := f.store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal("the accepted catalog did not verify its model")
	}
	if digest != "" || assurance != protocol.AssuranceDeclared {
		t.Fatalf(
			"Verified = (%q, %q); want the declared rung with an empty digest",
			digest, assurance,
		)
	}

	// A refused catalog leaves the accepted one in force: no entry
	// of the refused one is trusted.
	honest2 := f.mustSign(2, f.entries)
	tamperedBody := deepCopyEntries(f.entries)
	tamperedBody[0].Quant = "q8_0"
	if err := f.store.SetCatalog(
		honest2.Version,
		protocol.Catalog{Models: tamperedBody},
		honest2.Signature,
	); err == nil {
		t.Fatal("the tampered v2 was accepted")
	}
	if _, ok := f.store.Cataloged("mock-8b-q4"); !ok {
		t.Fatal("the refused catalog displaced the accepted entry")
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
	tamperedV2[0].Context = 4096
	resigned := f.mustSign(2, tamperedV2)
	if err := f.store.SetCatalog(
		resigned.Version,
		protocol.Catalog{Models: tamperedV2},
		resigned.Signature,
	); err == nil {
		t.Fatal("a same-version different-bytes catalog was accepted")
	}
	if _, ok := f.store.Cataloged("mock-8b-q4"); !ok {
		t.Fatal("the refused snapshots displaced the accepted entry")
	}
	if err := f.store.SetCatalog(0, protocol.Catalog{}, ""); err == nil {
		t.Fatal("version zero was accepted")
	}
}

func TestVersionGatesRefuse(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	// A regression and a same-version rebroadcast with different
	// bytes both refuse; the accepted snapshot stays in force.
	if err := f.accept(1, f.entries); err == nil {
		t.Fatal("a regression was accepted")
	}
	resigned := f.mustSign(2, nil)
	if err := f.store.SetCatalog(
		resigned.Version, resigned.Catalog, resigned.Signature,
	); err == nil {
		t.Fatal("a same-version different-bytes catalog was accepted")
	}
	if _, ok := f.store.Cataloged("mock-8b-q4"); !ok {
		t.Fatal("the refused rebroadcast displaced the accepted entry")
	}
}

func TestWordContradictionRefusesTheModel(t *testing.T) {
	f := newFixture(t)

	contradicting := deepCopyEntries(f.entries)
	contradicting[0].Quant = "q8_0"
	if err := f.accept(1, contradicting); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("a model whose config words contradict the entry verified")
	}

	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept honest: %v", err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("the matching words did not verify after the refusal")
	}
}

func TestEveryVerifiedModelAnswersDeclared(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	digest, assurance, ok := f.store.Verified("mock-8b-q4")
	if !ok || assurance != protocol.AssuranceDeclared || digest != "" {
		t.Fatalf(
			"verified = (%q, %q, %v), want (\"\", declared, true)",
			digest, assurance, ok,
		)
	}
}

func TestUnconfiguredModelStaysUnverified(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, _, ok := f.store.Verified("other-model"); ok {
		t.Fatal("a model the config does not carry verified")
	}
}

func TestCatalogedIsTheAcceptanceSnapshot(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	e, ok := f.store.Cataloged("mock-8b-q4")
	if !ok || e.ID != "mock-8b-q4" || e.Quant != "q4_0" {
		t.Fatalf("Cataloged = (%+v, %v), want the fixture's entry", e, ok)
	}
	if err := f.accept(2, nil); err != nil {
		t.Fatalf("accept empty: %v", err)
	}
	if _, ok := f.store.Cataloged("mock-8b-q4"); ok {
		t.Fatal("the emptied snapshot kept an entry")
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

func TestGenerationMovesOnlyWhenTheSetMoves(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatalf("accept: %v", err)
	}
	gen := f.store.Generation()
	// A republish whose word checks answer the same is a moveless
	// pass: the gates' world did not change.
	if err := f.accept(2, f.entries); err != nil {
		t.Fatalf("accept v2: %v", err)
	}
	if got := f.store.Generation(); got != gen {
		t.Fatalf("generation moved for an unchanged set: %d → %d", gen, got)
	}
	// A word contradiction flips the set: the model leaves it.
	contradicting := deepCopyEntries(f.entries)
	contradicting[0].Quant = "q8_0"
	if err := f.accept(3, contradicting); err != nil {
		t.Fatalf("accept v3: %v", err)
	}
	if got := f.store.Generation(); got == gen {
		t.Fatal("the refused model did not move the generation")
	}
}

func TestNoKeyPinnedRefusesNew(t *testing.T) {
	if _, err := verify.New(verify.Config{}); err == nil ||
		!strings.Contains(err.Error(), "no guild key") {
		t.Fatalf("no key: %v", err)
	}
	dir := t.TempDir()
	bad := filepath.Join(dir, "guild.pub")
	if err := os.WriteFile(bad, []byte("not a pem"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := verify.New(verify.Config{KeyPath: bad}); err == nil {
		t.Fatal("garbage key passed")
	}
	// A nil log is replaced, not dereferenced.
	f := newFixture(t)
	store, err := verify.New(verify.Config{
		KeyPath: f.keyPath,
		Models:  f.models(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.PublicKey() == nil {
		t.Fatal("no public key")
	}
}

func TestPublicKeyIsThePinnedKey(t *testing.T) {
	f := newFixture(t)
	if f.store.PublicKey() == nil {
		t.Fatal("no public key")
	}
}
