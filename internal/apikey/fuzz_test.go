package apikey

// Fuzz target for the presented-key path (issue #291). The API key
// arrives in an Authorization header from an untrusted client and
// routes by its sk_ prefix: IsToken gates the lookup, CheckLabel
// guards the label the metering row carries, the store resolves the
// key by its SHA-256 hash. Every failure is the same 401, and none
// is a crash — the invariant the target pins. The seed store holds
// one real-shaped key, so the lookup's hit path runs too. The test
// is internal because the store's entry shape is unexported.

import (
	"strings"
	"testing"
)

// fuzzKey is a seed's presented key and its storage hash: the sk_
// prefix over 64 hex characters, the shape Mint produces.
const (
	fuzzKey = "sk_" +
		"fc42ccf1f1d9432a136cb8c3c1b238c290a631cbdb6a452b03f91aa450f91f81"
	fuzzKeyHash = "e9be4d26ad43c56cd22a80457d627fb6" +
		"dc83e32ad209e06d3d6b766baf7c0c37"
)

// TestFuzzSeedKeyResolves pins the seed store's hit path: the seed
// key resolves to its member and label, so the corpus's hit case is
// the pair the store actually holds. A mistyped constant fails here,
// not silently in the corpus.
func TestFuzzSeedKeyResolves(t *testing.T) {
	member, label, ok := fuzzStore().Lookup(fuzzKey)
	if !ok || member != "demo" || label != "laptop" {
		t.Fatalf("Lookup(fuzzKey) = (%q, %q, %v), want (demo, laptop, true)",
			member, label, ok)
	}
}

// fuzzStore is the seed store: the one key, resolved to its member
// and label.
func fuzzStore() *Map {
	return NewMap(map[string]entry{
		fuzzKeyHash: {Member: "demo", Label: "laptop"},
	})
}

// FuzzPresented feeds arbitrary strings through the presented-key
// path: prefix routing, label validation, hash fingerprinting, and
// store lookup.
func FuzzPresented(f *testing.F) {
	f.Add("")
	f.Add(" ")
	f.Add(fuzzKey)
	f.Add("Bearer " + fuzzKey)
	f.Add("sk_short")
	f.Add("mt_" + strings.Repeat("f", 64))
	f.Add(strings.Repeat("l", MaxLabel+1))
	f.Add("label\x00with-control")
	f.Add("\x00sk_" + fuzzKey)
	f.Fuzz(func(t *testing.T, s string) {
		// The routing word: only the sk_ prefix is an API key.
		_ = IsToken(s)
		// The label check answers: nil, or a sentence naming the
		// fault — never a panic.
		_ = CheckLabel(s)
		// The fingerprint is the storage form: 64 hex characters.
		fp := Fingerprint(s)
		if len(fp) != 64 {
			t.Fatalf("Fingerprint(%q) = %q, want 64 characters", s, fp)
		}
		// The seed store resolves its one key and nothing else:
		// a hit names the member and the label, a miss names
		// nobody.
		member, label, ok := fuzzStore().Lookup(s)
		if ok && (member != "demo" || label != "laptop") {
			t.Fatalf("Lookup(%q) = (%q, %q), want the seed's member and "+
				"label", s, member, label)
		}
	})
}
