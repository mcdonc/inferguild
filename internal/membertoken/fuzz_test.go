package membertoken_test

// Fuzz target for the presented-token path (issue #291). The member
// token arrives in an Authorization header from an untrusted
// client: Bearer extracts it, the store resolves it by its SHA-256
// hash. Every failure is the same 401, and none is a crash — the
// invariant the target pins. The seed store holds one real-shaped
// token, so the lookup's hit path runs too.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/membertoken"
)

// fuzzToken is a seed's presented token and its storage hash: the
// mt_ prefix over 64 hex characters, the shape Mint produces.
const (
	fuzzToken = "mt_" +
		"7ea9a34ed6ad7df3f01aebdc5ea33b5dc6092ac2662522b7ee7228605cf2052a"
	fuzzTokenHash = "53bb0807896fa7e6ad7ef1f3edc74d98" +
		"f91cefb725d57e30b91c356cbbb62320"
)

// TestFuzzSeedTokenResolves pins the seed store's hit path: the seed
// token resolves to its member, so the corpus's hit case is the pair
// the store actually holds. A mistyped constant fails here, not
// silently in the corpus.
func TestFuzzSeedTokenResolves(t *testing.T) {
	member, ok := fuzzStore().Lookup(fuzzToken)
	if !ok || member != "demo" {
		t.Fatalf("Lookup(fuzzToken) = (%q, %v), want (demo, true)",
			member, ok)
	}
}

// fuzzStore is the seed store: the one token, resolved to its
// member.
func fuzzStore() *membertoken.Map {
	return membertoken.NewMap(map[string]string{fuzzTokenHash: "demo"})
}

// FuzzPresented feeds arbitrary strings through the presented-key
// path: header extraction, hash fingerprinting, and store lookup.
func FuzzPresented(f *testing.F) {
	f.Add("")
	f.Add(" ")
	f.Add(fuzzToken)
	f.Add("Bearer " + fuzzToken)
	f.Add("bearer " + fuzzToken)
	f.Add("BEARER  " + fuzzToken + "  ")
	f.Add("Basic " + fuzzToken)
	f.Add("Bearer")
	f.Add("Bearer ")
	f.Add("mt_short")
	f.Add("sk_" + strings.Repeat("f", 64))
	f.Add("\x00Bearer " + fuzzToken)
	f.Fuzz(func(t *testing.T, s string) {
		req := httptest.NewRequest(http.MethodGet, "http://hall.invalid/", nil)
		req.Header.Set("Authorization", s)
		tok, ok := membertoken.Bearer(req)
		if ok && strings.TrimSpace(tok) == "" {
			t.Fatalf("Bearer(%q) accepted an empty token", s)
		}
		// The fingerprint is the storage form: 64 hex characters,
		// the file's and the ledger's key.
		fp := membertoken.Fingerprint(s)
		if len(fp) != 64 {
			t.Fatalf("Fingerprint(%q) = %q, want 64 characters", s, fp)
		}
		// The seed store resolves its one token and nothing
		// else: a hit names the member, a miss names nobody.
		member, ok := fuzzStore().Lookup(s)
		if ok && member != "demo" {
			t.Fatalf("Lookup(%q) = %q, want the seed's member", s, member)
		}
	})
}
