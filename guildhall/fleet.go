package main

// The fleet view (#319): the hall's read of its own registry, for
// the members. A member asking "why isn't model X responding" reads
// the node states and the models they advertise here, instead of
// calling the founder. The hub holds the registry in memory, so
// this route is a snapshot of it — no new state, no logging. The
// gate is the members' read, the same posture as the leaderboard
// (#267): any member's token opens it.
//
// This is distinct from the node-identity route (#245, GET /nodes):
// that one is self-scoped, listing the credentials minted against
// the caller's own account. This one is guild-wide, showing every
// connected node, its runtime state, and the models it serves.

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
)

// fleetNodeJSON is one node's wire shape in the fleet view: the id,
// the member it is bound to ("" when unbound), whether it is
// connected, the registry state (active, paused, draining,
// unhealthy, offline), the last time the hall heard from it, and
// the models it advertises with their free slots.
type fleetNodeJSON struct {
	ID        string          `json:"id"`
	Member    string          `json:"member"`
	Connected bool            `json:"connected"`
	State     string          `json:"state"`
	LastSeen  time.Time       `json:"last_seen"`
	Models    []fleetSlotJSON `json:"models"`
}

// fleetSlotJSON is one advertised model's wire shape: the id and
// the free slots. Slots are engine-level, not per-model (#82), so
// every model one node serves carries the same free count, and the
// advertisement holds no total — the view shows the free count
// alone, never "N of M".
type fleetSlotJSON struct {
	ID        string `json:"id"`
	SlotsFree int    `json:"slots_free"`
}

func fleetHandler(
	nodes func() []hub.Node,
	memberOf func(context.Context, string) string,
	catalogIDs func() []string,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed",
				http.StatusMethodNotAllowed)
			return
		}
		out := make([]fleetNodeJSON, 0)
		for _, n := range nodes() {
			row := fleetNodeJSON{
				ID:        n.ID,
				Member:    memberOf(req.Context(), n.ID),
				Connected: n.Connected,
				State:     n.State,
				LastSeen:  n.LastSeen,
				Models:    []fleetSlotJSON{},
			}
			if n.Capacity != nil {
				for i := range n.Capacity.Models {
					ms := &n.Capacity.Models[i]
					row.Models = append(row.Models, fleetSlotJSON{
						ID:        ms.ID,
						SlotsFree: ms.SlotsFree,
					})
				}
			}
			out = append(out, row)
		}
		ids := catalogIDs()
		if ids == nil {
			ids = []string{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"nodes":   out,
			"catalog": ids,
		})
	})
}

func mountFleetRoute(
	mux *http.ServeMux, h *hub.Hub, s *memberSurface,
	store identity.Store, cat *catalog.Service,
) {
	catIDs := func() []string { return nil }
	if cat != nil {
		catIDs = catalogIDsOf(cat)
	}
	view := fleetHandler(
		h.Nodes,
		func(ctx context.Context, nodeID string) string {
			_, member, _, err := store.Lookup(ctx, nodeID)
			if err != nil && s != nil {
				// A fault is not an empty binding: the row keeps the
				// member blank for this tick, and the fault is the
				// operator's signal (#412).
				s.log.Warn("fleet view: the node binding lookup failed",
					"node", nodeID, "err", err)
			}
			return member
		},
		catIDs,
	)
	if g := memberGateOf(s); g != nil {
		view = g(view)
	}
	mux.Handle("GET /fleet", view)
}
