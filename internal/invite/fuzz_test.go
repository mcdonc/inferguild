package invite

// Fuzz targets for the invite code and email parsers (issue #291).
// The code is read aloud from a mail that degraded to a hand-off,
// and the email travels in the attestation and the mail's To
// header: both are strings that arrive from the world, and a
// validation panic is a crash reachable from signup. The invariant
// both parsers pin: an answer — true, false, or a sentence — never
// a panic. The code parser pins a second invariant with it: a code
// it accepts is drawn from the mint's alphabet alone, character
// for character, so the check and the mint cannot drift apart
// (the L drift, issue #367's find).

import (
	"strings"
	"testing"
)

func FuzzCodeAndEmail(f *testing.F) {
	f.Add("")
	f.Add("inv_23456789AB")
	f.Add("inv_23456789Ab")
	f.Add("inv_0000000000")
	f.Add("inv_")
	f.Add("invite")
	f.Add("inv_23456789AB extra")
	f.Add("inv_L2345678AB")
	f.Add("inv_2345678ABL")
	f.Add("inv_23I456789A")
	f.Add("inv_23O456789A")
	f.Add("member@example.com")
	f.Add("member@sub.example.com")
	f.Add("@example.com")
	f.Add("member@")
	f.Add("member@@example.com")
	f.Add("member name@example.com")
	f.Add("member@exa\x00mple.com")
	f.Add(strings.Repeat("a", 200) + "@example.com")
	f.Fuzz(func(t *testing.T, s string) {

		_ = ValidCode(s)

		if ValidCode(s) {
			if len(s) != len("inv_")+10 ||
				!strings.HasPrefix(s, "inv_") {
				t.Fatalf("ValidCode(%q) accepted; not the minted length "+
					"or prefix", s)
			}
			for _, r := range s[len("inv_"):] {
				if !strings.ContainsRune(alphabet, r) {
					t.Fatalf("ValidCode(%q) accepted; %q is outside the "+
						"mint's alphabet", s, r)
				}
			}
		}

		_ = ValidEmail(s)
	})
}
