package engine

import (
	"context"

	"github.com/mcdonc/inferguild/protocol"
)

type stubGate struct{}

func (stubGate) Verified(string) (string, string, string, bool) {
	return "sha256:stub", "/w", protocol.AssuranceHashVerified, true
}

func (stubGate) Generation() uint64 { return 0 }

func (stubGate) Wait(ctx context.Context, _ uint64) bool {
	<-ctx.Done()
	return false
}
