package memberapi

import "time"

// Fleet is GET /fleet's whole answer (#319): every node in the
// registry and the catalog's model list, the spine the grouped
// view reads. The fleet is guild-wide — every connected node, its
// state, and the models it serves.
type Fleet struct {
	Nodes   []FleetNode `json:"nodes"`
	Catalog []string    `json:"catalog"`
}

// FleetNode is one node's wire shape in the fleet view: the id,
// the member it is bound to ("" when unbound), whether it is
// connected, the registry state (active, paused, draining,
// unhealthy, offline), the last time the hall heard from it, and
// the models it advertises with their free slots.
type FleetNode struct {
	ID        string       `json:"id"`
	Member    string       `json:"member"`
	Connected bool         `json:"connected"`
	State     string       `json:"state"`
	LastSeen  time.Time    `json:"last_seen"`
	Models    []FleetModel `json:"models"`
}

// FleetModel is one advertised model's wire shape: the id and the
// free slots. Slots are engine-level, not per-model (#82), so
// every model one node serves carries the same free count, and the
// advertisement holds no total — the view shows the free count
// alone, never "N of M".
type FleetModel struct {
	ID        string `json:"id"`
	SlotsFree int    `json:"slots_free"`
}
