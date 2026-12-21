// The hall's catalog read route (#180): GET /catalog serves the
// accepted snapshot — the signed document the boot loaded, watched,
// re-signed, and republished on change. The founder's `guildhall
// catalog list` is its client; before the route existed the founder
// inspected the catalog file by eye. The catalog is the guild's
// public price list (0644 member-side, sent to every node on
// connect), and the route stands on the queue verbs' phase-0
// posture: no operator auth of its own, the loopback or the
// deployment's proxy is the gate — the signing key stays behind it.

package main

import (
	"encoding/json"
	"net/http"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/protocol"
)

// catalogHandler serves GET /catalog: the current snapshot's
// version, signature, and model list, from one atomic read — the
// same halves catalog.update carries, so a concurrent reload cannot
// split a signature from the body it signs. A hall with no catalog
// configured answers 503: the route is up, the Book of Rates is not.
//
// Publicity, reconciled: the catalog's entries are more than the
// foyer shows (the front door names no prices) and less gated than
// /v1/models (that surface sits behind a serving token) — but the
// queue route beside this one already serves unauthenticated drafts
// with suggested prices, file lists, and digests. The route matches
// that phase-0 posture; the loopback or the deployment's proxy is
// the gate, and the answer key never ships (Snapshot returns the
// published view, references stripped).
func catalogHandler(cat *catalog.Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cat == nil {
			http.Error(w, "no catalog configured on this guildhall",
				http.StatusServiceUnavailable)
			return
		}
		version, body, signature := cat.Snapshot()
		if body.Models == nil {
			// An empty Book of Rates is a real list with nothing in
			// it — the raw wire prints [], not null.
			body.Models = []protocol.ModelEntry{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"catalog_version": version,
			"signature":       signature,
			"catalog":         body,
		})
	})
}
