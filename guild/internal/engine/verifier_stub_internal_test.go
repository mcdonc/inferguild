package engine

import (
	"context"

	"github.com/mcdonc/inferguild/protocol"
)

// stubGate is the internal tests' verifier: everything verifies,
// always — the gate is required by validate, and these tests
// exercise other config surfaces (the argv-side RAM-only guard).
// The external package's stubVerifier carries the behavioral
// cases.
type stubGate struct{}

func (stubGate) Verified(string) (string, string, string, bool) {
	return "sha256:stub", "/w", protocol.AssuranceHashVerified, true
}

func (stubGate) Generation() uint64 { return 0 }

func (stubGate) Wait(ctx context.Context, _ uint64) bool {
	<-ctx.Done()
	return false
}
