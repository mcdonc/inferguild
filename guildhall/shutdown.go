// shutdown brings the server down in order: the catalog watch and
// the challenge scheduler stop first (nothing left to publish or
// dispatch), the backup loop is cancelled and joined next (an
// in-flight snapshot finishes, or the join gives up after 5s — past
// that cap, the ledger's close itself waits out a still-running
// VACUUM, which is what actually keeps the ledger from closing under
// a live snapshot), the absence sweep is cancelled beside them (a
// tick mid-shutdown would write absence rows to a closing store),
// the HTTP server stops taking requests, the nodes are disconnected
// (their in-flight jobs fail client-side, §1.4), and the ledger
// store closes cleanly.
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
)

func shutdown(
	watchCancel, challengeCancel, backupCancel, absenceCancel func(),
	backupDone <-chan struct{},
	srv *http.Server,
	h *hub.Hub,
	led *ledger.Store,
) {
	watchCancel()
	challengeCancel()
	backupCancel()
	absenceCancel()
	if backupDone != nil {
		select {
		case <-backupDone:
		case <-time.After(5 * time.Second):
			fmt.Fprintf(
				os.Stderr,
				"guildhall: shutdown: the backup loop did not stop in 5s; continuing\n",
			)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: shutdown: %v\n", err)
	}
	h.Close()
	if led != nil {
		if err := led.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "guildhall: ledger close: %v\n", err)
		}
	}
	fmt.Fprintln(os.Stderr, "guildhall: shut down")
}
