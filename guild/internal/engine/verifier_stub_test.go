package engine_test

import (
	"context"
	"sync"

	"github.com/mcdonc/inferguild/protocol"
)

type stubVerifier struct {
	mu sync.Mutex
	ok map[string]string

	rung map[string]string
	gen  uint64
	wait chan struct{}
}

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

func (v *stubVerifier) setRung(model, rung string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.rung[model] = rung
	v.gen++
	close(v.wait)
	v.wait = make(chan struct{})
}

func (v *stubVerifier) Verified(
	model string,
) (digest, assurance string, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	d, ok := v.ok[model]
	rung := v.rung[model]
	if rung == "" {
		rung = protocol.AssuranceHashVerified
	}
	return d, rung, ok
}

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
