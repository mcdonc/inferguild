// Package account is the guildhall's account surface (issue #55):
// the ledger's read for the machine the CLI runs on. DESIGN's
// model-picker table fixes the boundary — balance, floor, and
// earnings live here, not in /v1/models. The member browser page
// that once shared the projection is retracted (#158): the member
// reads their numbers through the member API's tab
// (GET /account/tab, #157) and `guild tab` renders them.
//
// GET /account/status is the machine route, authenticated with the
// node token (#20 — the credential the CLI finds on the linked
// node it runs on; a member token never travels to a node). The
// member resolves through the node's binding in the identity
// store, the same binding the credit leg reads. The JSON carries
// the ledger numbers alone — the CLI's serving block is the
// daemon's own, read locally.
//
// The route renders the projection, built once per request:
// balances replayed from the append-only journal through the sqlc
// query layer (#32) — no stored balance is read, because none
// exists. A guildhall without a ledger refuses with 503: numbers
// it cannot derive are numbers it must not invent, and a
// zero-filled answer would read as a paid-up account.
//
// The route shows only the authenticated node's own member's
// numbers — the member the node token's binding names is the only
// account the route can reach, and there is no parameter that
// could name another.

package account

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// Surface is the account surface's dependencies, wired once at
// boot from the pieces runServer already holds.
type Surface struct {
	Nodes        identity.Store
	Ledger       *ledger.Store
	Hub          *hub.Hub
	FloorDefault int64 // the assembly's number, for members without a floors row
}

// Invites is one member's invitation eligibility, computed by the
// guildhall from the rulebook (#117) — the badges are facts, not
// math the member does. The refusals carry the reason, so a "no"
// badge says what would change it. The tab carries it (#158: the
// page that rendered the badges is gone).
type Invites struct {
	CanInvite bool   `json:"can_invite"`
	CanCosign bool   `json:"can_cosign"`
	NotInvite string `json:"not_invite,omitempty"` // why not, when it is no
	NotCosign string `json:"not_cosign,omitempty"`
}

// NodeView is one linked node's row: who it is and where it
// stands. State is the capacity advertisement the registry holds
// (protocol.NodeState*), or hub.StateOffline for a linked node with
// no live session — connected-but-idle and linked-but-never-dialed
// both land there, which is the truth either way.
type NodeView struct {
	ID        string   `json:"id"`
	Connected bool     `json:"connected"`
	State     string   `json:"state"`
	Models    []string `json:"models"`
	Queue     int      `json:"queue_depth"`
}

// View is the projection: one member's numbers plus the nodes that
// member's account links. The status route encodes the ledger
// numbers alone (see statusBody); the node inventory stays out of
// its wire shape — it scales with the guild, and the CLI's serving
// block is the daemon's own.
type View struct {
	Member   string     `json:"member"`
	Balance  int64      `json:"balance"`
	Floor    int64      `json:"floor"`
	Earnings int64      `json:"earnings"`
	Nodes    []NodeView `json:"nodes"`
	// Address is the mailbox on file (#128): the latest self-
	// executed change, else the invitation's attested word, else
	// empty — an absent address reads as absent, not as a zero.
	Address string `json:"address,omitempty"`
}

// ViewOf builds the view for one member: the ledger's three
// numbers and the member's linked nodes with their serving states.
// The floor is the one in force — the member's own floors row when
// it has one, the guildhall's default when it does not, the same
// resolution the relay's floor gate applies before dispatch (#34),
// so what the member sees is what the gate enforces.
func (s *Surface) ViewOf(member string) (View, error) {
	v := View{Member: member}
	if s.Ledger == nil {
		return v, fmt.Errorf(
			"account: no ledger is open (--ledger names no store)",
		)
	}
	bal, err := s.Ledger.Balance(member)
	if err != nil {
		return v, fmt.Errorf("account: balance for %s: %w", member, err)
	}
	v.Balance = bal
	floor := s.FloorDefault
	if f, ok, err := s.Ledger.Floor(member); err != nil {
		return v, fmt.Errorf("account: floor for %s: %w", member, err)
	} else if ok {
		floor = f
	}
	v.Floor = floor
	earn, err := s.Ledger.Earnings(member)
	if err != nil {
		return v, fmt.Errorf("account: earnings for %s: %w", member, err)
	}
	v.Earnings = earn
	if addr, ok, aerr := s.Ledger.AddressOf(member); aerr != nil {
		return v, fmt.Errorf("account: address for %s: %w", member, aerr)
	} else if ok {
		v.Address = addr
	}
	v.Nodes = s.memberNodes(member)
	return v, nil
}

// memberNodes joins the identity store's bindings (every linked
// node, persisted — the registry forgets at boot) with the hub's
// registry (the live serving state). A node bound to another member
// never appears; a node bound to nobody never appears.
func (s *Surface) memberNodes(member string) []NodeView {
	bindings, err := s.Nodes.List()
	if err != nil {
		// An unreadable store lists no nodes; the numbers stand. A
		// view that carried half a member's inventory as if it were
		// whole would lie more quietly than one that carries none —
		// and the route's auth seam (Lookup) fails the same broken
		// file loudly at the 401 the next request earns.
		return []NodeView{}
	}
	out := []NodeView{}
	for _, b := range bindings {
		if b.Member != member {
			continue
		}
		n := NodeView{ID: b.NodeID, State: hub.StateOffline, Models: []string{}}
		if reg, ok := s.Hub.Get(b.NodeID); ok {
			n.Connected = reg.Connected
			n.State = reg.State
			if c := reg.Capacity; c != nil {
				for _, m := range c.Models {
					n.Models = append(n.Models, m.ID)
				}
				n.Queue = c.Queue.Depth
			}
		}
		out = append(out, n)
	}
	return out
}

// statusBody is the ledger numbers' wire shape — the status
// route's answer, sized to what its one consumer reads. The node
// inventory stays out: it scales with the guild, and the CLI's
// serving block is the daemon's own.
type statusBody struct {
	Member   string `json:"member"`
	Balance  int64  `json:"balance"`
	Floor    int64  `json:"floor"`
	Earnings int64  `json:"earnings"`
}

// StatusHandler serves GET /account/status — the CLI's skin,
// authenticated with the node token (#20). The node's member
// binding names the account; an unbound node has no numbers to see.
func (s *Surface) StatusHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(
				w,
				"GET /account/status only",
				http.StatusMethodNotAllowed,
			)
			return
		}
		nodeID, ok := nodeAuth(w, req, s.Nodes)
		if !ok {
			return
		}
		_, member, _ := s.Nodes.Lookup(nodeID)
		if member == "" {
			http.Error(
				w,
				"node is not linked to a member account",
				http.StatusForbidden,
			)
			return
		}
		v, err := s.ViewOf(member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(
			statusBody{
				Member:   v.Member,
				Balance:  v.Balance,
				Floor:    v.Floor,
				Earnings: v.Earnings,
			},
		)
	})
}

// nodeAuth authenticates the request's node credential (#20): the
// node id in X-Guild-Node, its token as the Authorization header's
// GuildNode scheme — a separate scheme, so a member token pasted
// where a node token belongs fails here, not somewhere it might be
// mistaken for node identity. The store's value is a fingerprint of
// the token (#244); identity.Matches compares it, constant-time,
// and every failure is the same 401 (no oracle): unknown node,
// empty token, and wrong token are indistinguishable from the
// outside.
func nodeAuth(
	w http.ResponseWriter,
	req *http.Request,
	store identity.Store,
) (string, bool) {
	nodeID := req.Header.Get("X-Guild-Node")
	scheme, rest, _ := strings.Cut(req.Header.Get("Authorization"), " ")
	tok := strings.TrimSpace(rest)
	if !strings.EqualFold(scheme, "GuildNode") || nodeID == "" {
		w.Header().Set("WWW-Authenticate", `GuildNode realm="guildhall"`)
		http.Error(w, "unknown node or bad token", http.StatusUnauthorized)
		return "", false
	}
	want, _, ok := store.Lookup(nodeID)
	if !ok || !identity.Matches(tok, want) {
		w.Header().Set("WWW-Authenticate", `GuildNode realm="guildhall"`)
		http.Error(w, "unknown node or bad token", http.StatusUnauthorized)
		return "", false
	}
	return nodeID, true
}
