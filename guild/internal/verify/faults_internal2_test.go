package verify

import "testing"

// sameVerified's mismatches: a lost vouch moves the world, and so
// does a different model count.
func TestSameVerifiedMismatch(t *testing.T) {
	a := map[string]bool{"m": true}
	if sameVerified(a, map[string]bool{"m": false}) {
		t.Fatal("a lost vouch called the same")
	}
	if sameVerified(a, map[string]bool{}) {
		t.Fatal("different counts called the same")
	}
	if !sameVerified(a, map[string]bool{"m": true}) {
		t.Fatal("identical worlds called different")
	}
}
