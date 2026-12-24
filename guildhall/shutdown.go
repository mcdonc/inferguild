// shutdown brings the server down in order: the catalog watch and
// the challenge scheduler stop first (nothing left to publish or
// dispatch), the backup loop, the absence sweep, and the surplus
// sweep are cancelled and joined next (an in-flight snapshot or tick
// finishes, or the join gives up after 5s — past that cap, the
// ledger's close itself waits out a still-running VACUUM, which is
// what actually keeps the ledger from closing under a live snapshot;
// an absence tick that outlives the join was already mid-send when
// the cancel landed, and its late writes fail as the logged warnings
// the failure posture promises; a sweep tick that outlives the join
// fails the same way — its late writes warn, and the next boot's
// catch-up finds the bucket already swept or sweeps it once), the
// HTTP server stops taking requests, the nodes are disconnected
// (their in-flight jobs fail client-side, §1.4), the commitment
// tracker stops counting interruptions (the guildhall ended that
// work, not the nodes), banks its last elapsed time (the session
// ends have already fed their churn), and the ledger store closes
// cleanly.
// Every exit path after the store opens funnels through here —
// os.Exit skips defers, so the error path calls this before
// exiting, not a deferred close. Boot failures before this point
// have nothing to shut down: openLedger closes its own store.
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
)

func shutdown(
	watchCancel, challengeCancel, backupCancel, absenceCancel, sweepCancel func(),
	backupDone, absenceDone, sweepDone <-chan struct{},
	srv *http.Server,
	h *hub.Hub,
	tr *reliability.Tracker,
	led *ledger.Store,
) {
	watchCancel()
	challengeCancel()
	backupCancel()
	absenceCancel()
	sweepCancel()
	joins := []struct {
		name string
		done <-chan struct{}
	}{
		{"backup loop", backupDone},
		{"absence sweep", absenceDone},
		{"surplus sweep", sweepDone},
	}
	for _, j := range joins {
		if j.done == nil {
			continue
		}
		select {
		case <-j.done:
		case <-time.After(5 * time.Second):
			fmt.Fprintf(
				os.Stderr,
				"guildhall: shutdown: the %s did not stop in 5s; continuing\n",
				j.name,
			)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: shutdown: %v\n", err)
	}
	// The session ends that follow are the guildhall's, not the
	// nodes': the hub is halting every connection. The tracker stops
	// counting interruptions so a restart does not mark every busy
	// member's node. Elapsed time still banks (Disconnected) — the
	// ad was up until the guildhall went down.
	tr.StopCountingInterruptions()
	h.Close()
	// The tracker banks its last elapsed time after the hub closes —
	// the session ends have already fed their churn — and before the
	// ledger, whose store the final flush writes.
	tr.Close()
	if led != nil {
		if err := led.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "guildhall: ledger close: %v\n", err)
		}
	}
	fmt.Fprintln(os.Stderr, "guildhall: shut down")
}
