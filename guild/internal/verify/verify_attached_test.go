package verify_test

import (
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/verify"
	"github.com/mcdonc/inferguild/protocol"
)

// TestAttachedModelVerifiesDeclared pins the attached model's gate:
// a cataloged model whose config words agree verifies at the
// declared rung with an empty digest — nothing was hashed, the
// catalog's word is the whole claim (#539) — and an uncataloged
// model never verifies.
func TestAttachedModelVerifiesDeclared(t *testing.T) {
	f := newFixture(t)
	store, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Models:  []verify.ModelLoc{{ID: "mock-8b-q4"}},
		Log:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	signed := f.mustSign(1, f.entries)
	if err := store.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	digest, assurance, ok := store.Verified("mock-8b-q4")
	if !ok {
		t.Fatal(
			"a cataloged attached model did not verify at the declared rung",
		)
	}
	if digest != "" {
		t.Errorf(
			"declared verification named digest %q — want empty: nothing was hashed",
			digest,
		)
	}
	if assurance != protocol.AssuranceDeclared {
		t.Errorf("assurance = %q, want declared", assurance)
	}

	store2, err := verify.New(verify.Config{
		KeyPath: filepath.Join(f.dir, "guild.pub"),
		Models:  []verify.ModelLoc{{ID: "not-in-catalog"}},
		Log:     discardLogger(),
	})
	if err != nil {
		t.Fatalf("verify.New: %v", err)
	}
	if err := store2.SetCatalog(
		signed.Version,
		signed.Catalog,
		signed.Signature,
	); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	if _, _, ok := store2.Verified("not-in-catalog"); ok {
		t.Error(
			"an uncataloged attached model verified — the intersection gate is not " +
				"fail-closed",
		)
	}
}
