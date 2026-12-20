package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/pause"
)

// waitShutdown owns main's exit. Each Run's outcome is forwarded
// as it lands: a Run that returns on its own is a configuration
// error (both loops otherwise run until cancelled), and it must
// cancel the other side at once — the dialer never returns while
// it is healthy, so waiting for both before acting would hang the
// exit path.
//
// A signal drains (§1.5): the dialer advertises draining, rejects
// new jobs, and finishes its in-flight ones — the engine stays up
// until the dialer is done, because those jobs generate on it; only
// then does cancel() stop the supervisor.
// The bound keeps a wedged drain from hanging the exit.
func waitShutdown(
	sig <-chan os.Signal,
	d drainer,
	cancel context.CancelFunc,
	dialDone, engDone <-chan error,
) error {
	results := make(chan error, 2)
	for _, ch := range []<-chan error{engDone} {
		go func(ch <-chan error) { results <- <-ch }(ch)
	}

	remaining := 1 // the engine; the dialer is waited for directly
	var firstErr error
	var timeout <-chan time.Time
	for remaining > 0 {
		select {
		case err := <-dialDone:
			// The dialer is gone — drained after a signal (nil), or
			// failed on its own. Either way the engine has nothing
			// left to serve: stop it.
			if err != nil && !errors.Is(err, context.Canceled) &&
				firstErr == nil {
				firstErr = err
			}
			cancel()
		case err := <-results:
			remaining--
			if err != nil && !errors.Is(err, context.Canceled) &&
				firstErr == nil {
				firstErr = err
				cancel()
				timeout = time.After(10 * time.Second)
			}
		case <-sig:
			// §1.5: drain, don't drop. The bound covers a drain that
			// cannot finish; past it the engine dies with the dialer.
			d.Drain()
			sig = nil // swallow later signals; draining from here
			timeout = time.After(dial.DefaultDrainWait + 5*time.Second)
		case <-timeout:
			if firstErr != nil {
				return firstErr
			}
			return fmt.Errorf(
				"shutdown timed out with %d component(s) still running",
				remaining+1,
			)
		}
	}
	return firstErr
}

// drainer is what a signal does to the dialer (§1.5): ask it to
// drain. An interface so waitShutdown's test can observe the ask
// without a live guildhall.
type drainer interface {
	Drain()
}

// wirePause installs the pause authority's effects (#22): what a
// transition does to the dialer's job path and the engine
// supervisor. A pause pokes the advertisement first — §1.3's
// on-change half, so `paused` reaches the guildhall within moments
// and any job.start that raced the flip is rejected — then waits
// (bounded by drainWait, the grace period) for in-flight jobs, then
// stops guild serving. A resume opens the job gate and lets the
// supervisor's startup
// path re-prove the node before the advertisement may say active
// again. Auto pauses carry the probe's reason and auto flag, so
// the supervisor knows to keep measuring; manual pauses park the
// probe (stickiness).
func wirePause(
	auth *pause.Authority,
	d *dial.Dialer,
	sup *engine.Supervisor,
	drainWait time.Duration,
) {
	if drainWait <= 0 {
		drainWait = dial.DefaultDrainWait
	}
	auth.SetEffects(func(k pause.Kind, reason string) {
		if k == pause.KindActive {
			d.ResumeJobs()
			sup.Resume()
			return
		}
		d.Notify()
		d.PauseJobs(drainWait)
		sup.Pause(reason, k == pause.KindAuto)
	})
}
