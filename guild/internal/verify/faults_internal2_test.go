package verify

import "testing"

// sameVerified's mismatches: a different rung moves the world, and
// so does a different model count.
func TestSameVerifiedMismatch(t *testing.T) {
	a := map[string]verification{"m": {assurance: "t1"}}
	if sameVerified(a, map[string]verification{
		"m": {assurance: "t2"},
	}) {
		t.Fatal("different assurances called the same")
	}
	if sameVerified(a, map[string]verification{}) {
		t.Fatal("different counts called the same")
	}
	if !sameVerified(a, map[string]verification{
		"m": {assurance: "t1"},
	}) {
		t.Fatal("identical worlds called different")
	}
}
