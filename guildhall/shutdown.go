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
// (their in-flight jobs fail client-side, §1.4), the mail senders
// are cancelled and joined (#453: the cancel wakes a send parked
// in its retry backoff, the join caps at the same 5s the loop
// joins use, and one warn line says what was still in flight when
// the cap hit — their outcome lines may never print — and a send
// that starts after the join closed is refused, not abandoned),
// the commitment tracker stops counting interruptions (the
// guildhall ended that work, not the nodes), banks its last
// elapsed time (the session ends have already fed their churn),
// and the ledger store closes cleanly.
// Every exit path after the store opens funnels through here —
// os.Exit skips defers, so the error path calls this before
// exiting, not a deferred close. Boot failures before this point
// have nothing to shut down: openLedger closes its own store.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
)

func shutdown(
	log *slog.Logger,
	watchCancel, challengeCancel, backupCancel, absenceCancel, sweepCancel func(),
	backupDone, absenceDone, sweepDone <-chan struct{},
	senders *mailSenders,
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
			log.Warn("shutdown: the join did not stop in 5s; continuing",
				"what", j.name)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error("shutdown: the HTTP server did not stop cleanly",
			"err", err)
	}
	// The session ends that follow are the guildhall's, not the
	// nodes': the hub is halting every connection. The tracker stops
	// counting interruptions so a restart does not mark every busy
	// member's node. Elapsed time still banks (Disconnected) — the
	// ad was up until the guildhall went down.
	tr.StopCountingInterruptions()
	h.Close()
	// The mail senders (#453): the HTTP handlers and the hub
	// callbacks that start them have both stopped by now, so
	// nothing new can join — and a handler that outlived the
	// HTTP shutdown's own cap is refused, not abandoned: the
	// senders close to new sends at the join. The cancel wakes
	// the sends parked in their retry backoffs; the join caps at
	// the same 5s the loop joins above use, and one warn line says
	// what was still in flight when the cap hit.
	senders.stop(5 * time.Second)
	// The tracker banks its last elapsed time after the hub closes —
	// the session ends have already fed their churn — and before the
	// ledger, whose store the final flush writes.
	tr.Close()
	if led != nil {
		if err := led.Close(); err != nil {
			log.Error("shutdown: the ledger close failed", "err", err)
		}
	}
	log.Info("shut down")
}
