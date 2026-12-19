package engine_test

import (
	"context"
	"sync"

	"github.com/mcdonc/inferguild/protocol"
)

// stubVerifier is the tests' stand-in for verify.Store (#43): the
// same fail-closed gate, with the verified set under test control.
// A model absent from the set is refused — no digest, no artifact,
// never advertised, never spawned — exactly the shape an unsigned
// catalog, a refused build floor, or a mismatched shard produces
// through the real store.
type stubVerifier struct {
	mu sync.Mutex
	ok map[string]string // model → manifest digest
	// model → the verified rung (#84); absent reads hash-verified
	rung map[string]string
	gen  uint64
	wait chan struct{}
}

// newStubVerifier verifies exactly the named models, each with a
// fixed stub digest.
func newStubVerifier(models ...string) *stubVerifier {
	v := &stubVerifier{
		ok:   map[string]string{},
		rung: map[string]string{},
		wait: make(chan struct{}),
	}
	for _, m := range models {
		v.ok[m] = "sha256:stub-" + m
	}
	return v
}

// setRung pins model's verified rung — the declared-attached shape
// the real store answers for a path-less URL-mode model.
func (v *stubVerifier) setRung(model, rung string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.rung[model] = rung
	v.gen++
	close(v.wait)
	v.wait = make(chan struct{})
}

// Verified is the interface's read half: pure cache lookup. The
// stub's models verify at the hash rung unless setRung named another
// — the rung the real store derives per lane.
func (v *stubVerifier) Verified(
	model string,
) (digest, artifact, assurance string, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	d, ok := v.ok[model]
	rung := v.rung[model]
	if rung == "" {
		rung = protocol.AssuranceHashVerified
	}
	return d, "/weights/" + model, rung, ok
}

// set moves the verified set and broadcasts — SetCatalog's shape:
// acceptance and refusal both land here, waiters re-check.
func (v *stubVerifier) set(model, digest string) {
	v.mu.Lock()
	if digest == "" {
		delete(v.ok, model)
	} else {
		v.ok[model] = digest
	}
	v.gen++
	close(v.wait)
	v.wait = make(chan struct{})
	v.mu.Unlock()
}

func (v *stubVerifier) Generation() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.gen
}

func (v *stubVerifier) Wait(ctx context.Context, gen uint64) bool {
	v.mu.Lock()
	if v.gen > gen {
		v.mu.Unlock()
		return true
	}
	ch := v.wait
	v.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-ch:
		return true
	}
}
