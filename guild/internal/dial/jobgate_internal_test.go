package dial

import "testing"

func TestJobGateDoubleRelease(t *testing.T) {
	g := &jobGate{}
	g.release() // running is zero: the underflow guard
	if g.running != 0 {
		t.Fatalf("underflow: %d", g.running)
	}
}
