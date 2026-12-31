package engine_test

import (
	"context"
	"sync"
)

// stubVerifier blesses exactly the models its map carries; set and
// clear move the verified set the way an accepted catalog does.
type stubVerifier struct {
	mu   sync.Mutex
	ok   map[string]bool
	gen  uint64
	wait chan struct{}
}

func newStubVerifier(models ...string) *stubVerifier {
	v := &stubVerifier{
		ok:   map[string]bool{},
		wait: make(chan struct{}),
	}
	for _, m := range models {
		v.ok[m] = true
	}
	return v
}

func (v *stubVerifier) Verified(model string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.ok[model]
}

func (v *stubVerifier) set(model string, ok bool) {
	v.mu.Lock()
	if ok {
		v.ok[model] = true
	} else {
		delete(v.ok, model)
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
