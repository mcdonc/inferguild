package verify

import "testing"

// sameVerified's mismatches: a different digest or a different
// rung moves the world, and so does a different model count.
func TestSameVerifiedMismatch(t *testing.T) {
	a := map[string]verification{"m": {digest: "d1", assurance: "t1"}}
	if sameVerified(a, map[string]verification{
		"m": {digest: "d2", assurance: "t1"},
	}) {
		t.Fatal("different digests called the same")
	}
	if sameVerified(a, map[string]verification{
		"m": {digest: "d1", assurance: "t2"},
	}) {
		t.Fatal("different assurances called the same")
	}
	if sameVerified(a, map[string]verification{}) {
		t.Fatal("different counts called the same")
	}
	if !sameVerified(a, map[string]verification{
		"m": {digest: "d1", assurance: "t1"},
	}) {
		t.Fatal("identical worlds called different")
	}
}
