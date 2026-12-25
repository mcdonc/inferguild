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

// fleetHandler serves GET /fleet (#319): the fleet, the nodes as
// the registry holds them, plus the catalog's model list — the
// spine a model-grouped read groups on, so a cataloged model with
// no serving node is visible as absent. The three reads are seams,
// not concrete types, so the handler is testable without a live
// hub: the nodes, the node-to-member binding, and the catalog ids.
func fleetHandler(
	nodes func() []hub.Node,
	memberOf func(nodeID string) string,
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
				Member:    memberOf(n.ID),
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

// mountFleetRoute wires the fleet view's route (#319): the handler
// over the hub's registry, the node bindings, and the catalog,
// behind the member-token gate — the fleet is the members' read. A
// nil surface (the dev loop's --auth=false) leaves the route
// unauthenticated, the phase-0 posture the lanes run on. A nil
// catalog (none configured) is an empty spine — an honest nothing.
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
		func(nodeID string) string {
			_, member, _ := store.Lookup(nodeID)
			return member
		},
		catIDs,
	)
	if g := memberGateOf(s); g != nil {
		view = g(view)
	}
	mux.Handle("GET /fleet", view)
}
