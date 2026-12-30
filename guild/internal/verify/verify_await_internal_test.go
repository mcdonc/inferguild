package verify

import (
	"context"
	"log/slog"
	"testing"
	"time"
)

// TestAwaitRunsPredicateUnderMu pins the atomicity #479's fix
// introduces: await reads the predicate and the wake channel under
// one mu hold. A pass that completes between the predicate and the
// capture used to close a channel await had already moved past, and
// its wakeup was lost — Wait/WaitPass blocked to the deadline and
// returned false although the pass had landed.
//
// The predicate reports whether mu was already held when it ran.
// TryLock fails when the holder is this very goroutine's await, so
// a false means the predicate ran lock-free and the window is open.
func TestAwaitRunsPredicateUnderMu(t *testing.T) {
	s := &Store{
		log:    slog.New(slog.DiscardHandler),
		waitCh: make(chan struct{}),
	}

	held := make(chan bool, 1)
	done := make(chan struct{})
	// The predicate never passes and the wake channel is never closed,
	// so a short deadline ends the await through ctx.Done(): the test
	// does not hang, and the goroutine does not outlive it.
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	go func() {
		defer close(done)
		s.await(ctx, func() bool {
			if s.mu.TryLock() {
				s.mu.Unlock()
				held <- false
			} else {
				held <- true
			}
			return false
		})
	}()

	select {
	case wasHeld := <-held:
		if !wasHeld {
			t.Fatal("await ran the predicate without holding mu — a pass " +
				"landing between the check and the channel capture is " +
				"missed (#479)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("await never ran the predicate")
	}

	<-done
}
