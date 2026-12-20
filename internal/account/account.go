// Package account is the guildhall's account surface (issue #55):
// the ledger's read skins, beside the CLI the beadle ships.
// DESIGN's model-picker table fixes the boundary — balance, floor,
// earnings, and serving state live here, not in /v1/models. Two
// routes, two credential kinds, one projection:
//
//   - GET /account is the account page, authenticated with the
//     member key (#53's Bearer gate — the same gate the OpenAI
//     surface uses; the browser sign-in of phase 1 will replace the
//     pasted key, not the route). It renders the member's numbers
//     and their linked nodes (#20) with each node's serving state.
//   - GET /account/status is its machine twin, authenticated with
//     the node token (#20 — the credential the CLI finds on the
//     linked node it runs on; a member key never travels to a
//     node). The member resolves through the node's binding in the
//     identity store, the same binding the credit leg reads. The
//     JSON carries the ledger numbers alone — the CLI's serving
//     block is the beadle's own, read locally, and the node
//     inventory is the page's to render; a route whose body scales
//     with the guild keeps that scaling where the reader is.
//
// Both routes render the same projection, built once per request:
// balances replayed from the append-only journal through the sqlc
// query layer (#32) — no stored balance is read, because none
// exists — and serving states read from the hub's registry, the
// capacity advertisements the nodes themselves advertised (§3). A
// guildhall without a ledger refuses both with 503: numbers it
// cannot derive are numbers it must not invent, and a zero-filled
// page would read as a paid-up account.
//
// The page shows only the authenticated member's own numbers — the
// member the credential names is the only account either route can
// reach, and there is no parameter that could name another.

package account

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
)

// Surface is the account surface's dependencies, wired once at
// boot from the pieces runServer already holds. Keys nil (the dev
// loop's -auth=false) means the page is never mounted — no key
// store, no skin for member keys; the status route needs only the
// identity store and stands on its own.
type Surface struct {
	Keys         *memberkey.File
	Nodes        identity.Store
	Ledger       *ledger.Store
	Hub          *hub.Hub
	FloorDefault int64 // the assembly's number, for members without a floors row
	// InvitesOf is the invitation rulebook's word on what this
	// member may do (#117): server-computed, so the page never
	// shows a raw percentage. Nil leaves the invitations section
	// off the page — the ledgerless shapes that mint none.
	InvitesOf func(member string) Invites
}

// Invites is one member's invitation eligibility, computed by the
// guildhall from the rulebook (#117) — the badges are facts, not
// math the member does. The refusals carry the reason, so a "no"
// badge says what would change it.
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

// View is the whole projection: one member's numbers plus the
// nodes that member's account links. The page renders it as HTML;
// the status route encodes the ledger half alone (see statusBody).
type View struct {
	Member      string     `json:"member"`
	Balance     int64      `json:"balance"`
	Floor       int64      `json:"floor"`
	Earnings    int64      `json:"earnings"`
	Nodes       []NodeView `json:"nodes"`
	Invitations *Invites   `json:"invitations,omitempty"`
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
			"account: no ledger is open (-ledger names no store)",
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
	v.Nodes = s.memberNodes(member)
	if s.InvitesOf != nil {
		inv := s.InvitesOf(member)
		v.Invitations = &inv
	}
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
		// page that rendered half a member's inventory as if it were
		// whole would lie more quietly than one that renders none —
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
// serving block is the beadle's own.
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
// GuildNode scheme — a separate scheme, so a member key pasted
// where a node token belongs fails here, not somewhere it might be
// mistaken for node identity. Comparison is constant-time, and
// every failure is the same 401 (no oracle): unknown node, empty
// token, and wrong token are indistinguishable from the outside.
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
	if !ok || subtle.ConstantTimeCompare([]byte(tok), []byte(want)) != 1 {
		w.Header().Set("WWW-Authenticate", `GuildNode realm="guildhall"`)
		http.Error(w, "unknown node or bad token", http.StatusUnauthorized)
		return "", false
	}
	return nodeID, true
}

// PageHandler serves GET /account — the page skin, authenticated
// with the member key exactly as the OpenAI surface is (#53): one
// Bearer gate, one fixed 401, no oracle.
func (s *Surface) PageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET /account only", http.StatusMethodNotAllowed)
			return
		}
		tok, ok := memberkey.Bearer(req)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall"`)
			http.Error(
				w,
				"invalid or missing member key",
				http.StatusUnauthorized,
			)
			return
		}
		member, ok := s.Keys.Lookup(tok)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall"`)
			http.Error(
				w,
				"invalid or missing member key",
				http.StatusUnauthorized,
			)
			return
		}
		v, err := s.ViewOf(member)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(Render(v)))
	})
}

// Render draws the page: the member's numbers and one row
// per linked node. Everything user-derived is HTML-escaped — member
// names and node ids come from the operator and the linking flow.
func Render(v View) string {
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html>\n<head>\n<meta charset=\"utf-8\">\n")
	b.WriteString(
		"<title>guildhall — " + html.EscapeString(v.Member) + "</title>\n",
	)
	b.WriteString("</head>\n<body>\n<h1>guild status</h1>\n<dl>\n")
	fmt.Fprintf(&b, "<dt>member</dt><dd>%s</dd>\n", html.EscapeString(v.Member))
	fmt.Fprintf(&b, "<dt>balance</dt><dd>%d groats</dd>\n", v.Balance)
	fmt.Fprintf(&b, "<dt>floor</dt><dd>%d groats</dd>\n", v.Floor)
	fmt.Fprintf(&b, "<dt>earnings</dt><dd>%d groats</dd>\n", v.Earnings)
	b.WriteString("</dl>\n")
	if v.Invitations != nil {
		renderInvites(&b, v.Invitations)
	}
	b.WriteString("<h2>nodes</h2>\n<table>\n")
	b.WriteString(
		"<tr><th>node</th><th>state</th><th>models</th><th>queue</th></tr>\n",
	)
	for _, n := range v.Nodes {
		fmt.Fprintf(
			&b,
			"<tr><td>%s</td><td>%s</td><td>%s</td><td>%d</td></tr>\n",
			html.EscapeString(n.ID),
			html.EscapeString(n.State),
			html.EscapeString(strings.Join(n.Models, ", ")),
			n.Queue,
		)
	}
	b.WriteString("</table>\n</body>\n</html>\n")
	return b.String()
}

// renderInvites draws the eligibility badges (#117): the two
// server-computed answers and, for each no, the reason the
// rulebook gave — the page shows facts, the ledger holds the math.
func renderInvites(b *strings.Builder, inv *Invites) {
	b.WriteString("<h2>invitations</h2>\n<dl>\n")
	b.WriteString("<dt>can invite</dt><dd>")
	if inv.CanInvite {
		b.WriteString("yes")
	} else {
		b.WriteString("no — " + html.EscapeString(inv.NotInvite))
	}
	b.WriteString("</dd>\n<dt>can cosign</dt><dd>")
	if inv.CanCosign {
		b.WriteString("yes")
	} else {
		b.WriteString("no — " + html.EscapeString(inv.NotCosign))
	}
	b.WriteString("</dd>\n</dl>\n")
}
