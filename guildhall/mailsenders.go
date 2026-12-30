// mailSenders tracks the mail-send goroutines that outlive the
// requests that started them (#453): the invite mail, the
// founder's doorbell, and the verdict mail each run
// mail.SendWithRetry on a goroutine of their own, and the retry
// budget is fifteen minutes. Shutdown cannot wait that long, and
// it cannot abandon them silently either. The tracker roots the
// sends' context, so a cancel wakes the backoff waits instead of
// the process exiting under them, and its WaitGroup lets shutdown
// join them with a cap — the same five seconds the loop joins
// use — and log what was still in flight when the cap hit.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// mailSenders is the senders' shared shape: one context for every
// send (so one cancel reaches all of them), one WaitGroup (so one
// join counts all of them), one count of what is still in flight
// by kind (so the join's timeout line can say what), and one
// stopped flag (so a send that starts after the join closed is
// refused, not abandoned).
type mailSenders struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    *slog.Logger
	wg     sync.WaitGroup
	// mu guards stopped and inflight: the count of sends still
	// running by kind, and whether the join has closed. The stop
	// sets stopped under the lock before it waits, so a start
	// that sneaks past the flag's add happens-before the wait —
	// the WaitGroup's own rule for a positive delta at a zero
	// counter — and every other start is refused.
	mu       sync.Mutex
	stopped  bool
	inflight map[string]int
}

func newMailSenders(log *slog.Logger) *mailSenders {
	ctx, cancel := context.WithCancel(context.Background())
	return &mailSenders{
		ctx: ctx, cancel: cancel, log: log, inflight: map[string]int{},
	}
}

// start runs fn on a new goroutine the shutdown can join. fn gets
// the senders' context: a cancel interrupts the backoff waits
// inside mail.SendWithRetry, so a send parked between attempts
// wakes instead of parking until the process exits. kind names
// what is in flight for the join's timeout line.
//
// After stop, start refuses: a handler that outlived the HTTP
// shutdown's cap can still reach the send doors, and a send
// started there would never be joined. The refusal logs one line
// — the state behind the mail stands, as a failed send would
// leave it.
func (m *mailSenders) start(kind string, fn func(ctx context.Context)) {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		m.log.Warn(
			"shutdown: a mail send started after the join closed; "+
				"refused, the mail does not send",
			"kind", kind,
		)
		return
	}
	m.wg.Add(1)
	m.inflight[kind]++
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			m.inflight[kind]--
			m.mu.Unlock()
		}()
		fn(m.ctx)
	}()
}

// stop cancels the in-flight sends and joins them for up to
// limit. A send parked in a backoff wait wakes on the cancel and
// finishes its loop; a send mid-conversation runs to its own
// deadline — the context bounds the waits between attempts, not
// the attempt. What is still in flight when the limit hit gets one
// warn line: the process exits when shutdown returns, and their
// outcome lines may never print.
func (m *mailSenders) stop(limit time.Duration) {
	m.mu.Lock()
	m.stopped = true
	m.mu.Unlock()
	m.cancel()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-time.After(limit):
	}
	m.mu.Lock()
	kinds := make([]string, 0, len(m.inflight))
	for kind := range m.inflight {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	var parts []string
	for _, kind := range kinds {
		if n := m.inflight[kind]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s (%d)", kind, n))
		}
	}
	m.mu.Unlock()
	m.log.Warn(
		"shutdown: mail sends outlived the join cap; continuing",
		"still sending", strings.Join(parts, ", "),
	)
}
