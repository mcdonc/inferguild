package engine

import (
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

func TestEqualModelIdentity(t *testing.T) {
	a := []protocol.ModelSlot{{ID: "m", Digest: "d"}}
	if !equalModelIdentity(a, a) {
		t.Fatal("identical slots differ")
	}
	if equalModelIdentity(a, []protocol.ModelSlot{
		{ID: "m", Digest: "d"}, {ID: "m2", Digest: "d"},
	}) {
		t.Fatal("length mismatch passed")
	}
	if equalModelIdentity(a, []protocol.ModelSlot{{ID: "m", Digest: "x"}}) {
		t.Fatal("digest mismatch passed")
	}
	if equalModelIdentity(a, []protocol.ModelSlot{{ID: "x", Digest: "d"}}) {
		t.Fatal("id mismatch passed")
	}
}
