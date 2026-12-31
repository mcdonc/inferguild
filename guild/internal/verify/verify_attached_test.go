package verify_test

import (
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/verify"
)

// TestAttachedModelVerifiesDeclared pins the attached model's gate:
// a cataloged model whose config words agree verifies — nothing
// was hashed, the catalog's word is the whole claim (#539) — and
// an uncataloged model never verifies.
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
	if !store.Verified("mock-8b-q4") {
		t.Fatal(
			"a cataloged attached model did not verify",
		)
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
	if store2.Verified("not-in-catalog") {
		t.Error(
			"an uncataloged attached model verified — the intersection gate is not " +
				"fail-closed",
		)
	}
}
