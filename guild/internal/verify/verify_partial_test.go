package verify_test

// The catalog's republish shapes (issue #366's partial-update and
// stamp-replay probes): a newer signed snapshot that drops a model
// takes the model out of service — the Book of Rates governs whole,
// not as a delta over the last one — and a republished manifest
// hash for the same file is a cache miss by construction (the stamp
// carries the hash it verified against), so a stale stamp can never
// vouch the old bytes onto a new manifest.

import (
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

// TestCatalogDroppingAModelRetiresIt pins the whole-snapshot rule
// (§4): the update is the entire Book of Rates, so a newer signed
// catalog without a model retires that model's verification — a
// "partial" update that silently kept serving the old entry would
// be a bypass of the entry gate.
func TestCatalogDroppingAModelRetiresIt(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("the fixture's model did not verify")
	}

	// v2 carries no models at all: the extreme partial update.
	if err := f.accept(2, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal(
			"a model the newer catalog dropped still verifies — the update " +
				"was applied as a delta, not a whole snapshot",
		)
	}
	if _, ok := f.store.Cataloged("mock-8b-q4"); ok {
		t.Fatal("Cataloged still reports the dropped model")
	}

	// And the retirement is not sticky-by-accident: v3 puts the
	// model back and it verifies again, without a re-hash (the
	// bytes never changed).
	before := f.hashes.count()
	if err := f.accept(3, f.entries); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); !ok {
		t.Fatal("the restored entry did not re-verify")
	}
	if got := f.hashes.count(); got != before {
		t.Fatalf(
			"the restore re-hashed (%d → %d) — the bytes and the manifest "+
				"hash are unchanged, the stamp should hold",
			before,
			got,
		)
	}
}

// TestRepublishedManifestHashMissesTheStamp pins the stamp-replay
// guard: a newer catalog naming a different sha256 for the same
// file cannot hit the stamp banked against the old hash — the want
// field is part of the stamp — so the file re-hashes, and the
// mismatch refuses the model.
func TestRepublishedManifestHashMissesTheStamp(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 1 {
		t.Fatalf("the first pass hashed %d times, want 1", n)
	}

	flipped := deepCopyEntries(f.entries)
	flipped[0].Artifacts[0].Files[0].SHA256 = flipHexByte(
		flipped[0].Artifacts[0].Files[0].SHA256,
	)
	if err := f.accept(2, flipped); err != nil {
		t.Fatal(err)
	}
	if n := f.hashes.count(); n != 2 {
		t.Fatalf(
			"the republished manifest hash re-used the old stamp: %d hashes, "+
				"want a fresh 2nd",
			n,
		)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal(
			"the file verified against a manifest hash its bytes do not " +
				"match — a stale stamp replayed onto a new manifest",
		)
	}
}

// TestContainerSwapRefusesTheModel pins the format swap: v2 blesses
// a different container for the id, and the configured lane's
// format is not in the entry — the model refuses rather than
// serving the set the member did not declare.
func TestContainerSwapRefusesTheModel(t *testing.T) {
	f := newFixture(t)
	if err := f.accept(1, f.entries); err != nil {
		t.Fatal(err)
	}

	swapped := deepCopyEntries(f.entries)
	swapped[0].Artifacts = []protocol.ArtifactSet{{
		Format: "rad",
		Files:  swapped[0].Artifacts[0].Files,
	}}
	if err := f.accept(2, swapped); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := f.store.Verified("mock-8b-q4"); ok {
		t.Fatal("the gguf lane verified against a rad-only entry")
	}
}
