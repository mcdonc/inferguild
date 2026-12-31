package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// ErrNodeOffline is Send's answer when node_id has no live session:
// never registered, disconnected, or the dispatch raced a reconnect.
// The caller treats it as a dispatch failure — reroute or fail the
// client — never as a protocol violation.
var ErrNodeOffline = errors.New("hub: node is not connected")

// StateOffline is the registry state of a node whose connection is
// gone. PROTOCOL.md §1's lifecycle puts offline outside the capacity
// advertisement (active/paused/draining are what a node advertises;
// offline is what the registry concludes).
const StateOffline = "offline"

// Defaults from PROTOCOL.md: capacity cadence 10s (§1.3, advertised
// as welcome.heartbeat_s), native pings every 20s with 3 misses →
// offline (§1.4). The handshake gets a hello within 10s or the dial
// is not a node.
const (
	DefaultHeartbeatS       = 10
	DefaultPingInterval     = 20 * time.Second
	DefaultMaxMisses        = 3
	DefaultHandshakeTimeout = 10 * time.Second

	// defaultReadLimit bounds one inbound frame. The guild's own
	// limit (protocol.MaxFrameBytes) is the hub's default: enough for
	// real advertisements without inviting memory abuse. A frame over
	// the limit fails the connection (websocket.ErrMessageTooBig):
	// the session layer cannot bad_message-reply to bytes it was
	// not given.
	defaultReadLimit = protocol.MaxFrameBytes
)

// Config tunes a Hub. Every timing is injectable so tests run in
// milliseconds instead of PROTOCOL.md's seconds. The zero value is
// completed by defaults in New.
//
// Store is the node-credential persistence hello authenticates
// against and node identities mint into (the member API's
// POST /nodes, #242): Lookup / Mint / Bind / Revoke, see
// internal/identity. When Store is nil,
// Tokens becomes a Store — the phase-0 manual-minting shortcut's
// compat view, kept so existing wiring and tests keep working; an
// empty map authenticates nobody. When Store is set, Tokens is
// ignored.
type Config struct {
	// node_id → token; compat view when Store is nil
	Tokens map[string]string
	// node credentials; default: a view over Tokens
	Store identity.Store
	// the held Book of Rates; nil: no catalog, welcome carries 0 (§4's §1 half)
	Catalog      Catalog
	HeartbeatS   int           // advertised in welcome; default 10
	PingInterval time.Duration // between pings; default 20s
	// per-ping pong deadline; default PingInterval
	PingTimeout time.Duration
	// consecutive missed pings before offline; default 3
	MaxMisses int
	// waiting for hello after upgrade; default 10s
	HandshakeTimeout time.Duration
	// max bytes of one inbound frame; default 1 MiB
	ReadLimit int64
	Now       func() time.Time // clock; default time.Now
	Log       *slog.Logger     // default: discard (main installs one)

	// OnFrame receives every decoded frame the hub does not act on
	// itself — job.reject, stream.*, link.*, error, unknown types:
	// the content-blind hand-off the relay mounts on. Capacity is the
	// hub's own (the registry stores it); a repeat hello or a frame
	// the relay ignores costs one callback. Called on the session's
	// read goroutine: a handler must not block (it stalls that
	// node's frames) and must not call back into the hub.
	OnFrame func(nodeID string, msg protocol.Message)

	// OnChallenge receives every decoded challenge.result (§9, #90)
	// after the hub's light wire validation — the challenge
	// scheduler's feed; the verdict is the scheduler's word, never
	// this frame's. nil: the frame is touched and dropped (a
	// guildhall running no probe file). Read straight from Config —
	// set once at New, unlike the Attach-swapped pair — and called on
	// the session's read goroutine: it must not block.
	OnChallenge func(nodeID string, msg *protocol.ChallengeResult)

	// OnCapacity receives every validated capacity advertisement
	// (#270) — the commitment tracker's feed: the ad is the node's
	// claim of capacity, and the tracker measures whether the claim
	// outlived the node. The frame has passed the hub's wire
	// validation (state, rung, slots) when this fires, so the
	// callback sees fact, never garbage. The registry does not always
	// hold the ad first: a stale session's frame still fires the
	// observer even after a successor took the entry over, because
	// updateCapacity no-ops for a non-owning session. The ad is real
	// and the successor re-advertises, so the tracker sees a true
	// frame either way. nil: the frame is validated and nothing else.
	// Read straight from Config — set once at New, unlike the
	// Attach-swapped pair — and called on the session's read
	// goroutine: it must not block (it stalls that node's frames) and
	// must not call back into the hub.
	OnCapacity func(nodeID string, c *protocol.Capacity)

	// OnProposal receives every decoded model.propose (§11, #119)
	// after the hub's wire validation — the hall's proposal queue's
	// feed; what the hall does with the draft is the queue's word,
	// never this frame's. nil: the frame is touched and dropped (a
	// guildhall holding no proposal queue). Read straight from
	// Config, set once at New, and called on the session's read
	// goroutine: it must not block. The frame is the callback's
	// once dispatched — each frame decodes into a fresh value and
	// the session never reads it again, so the callee may keep or
	// mutate it.
	OnProposal func(nodeID string, msg *protocol.ModelPropose)

	// OnNodeDown is called once for every session that ended after
	// it registered — node death, liveness failure, replacement by
	// a reconnect, hub Close, or a catalog catch-up send that
	// failed on a dead connection after the welcome was out.
	// PROTOCOL.md §1.4: jobs in flight on a dead connection are
	// abandoned, so the relay fails the client streams it had on
	// that node. A replacement fires this for the old session even
	// though the node stays online: the old session's jobs are gone
	// regardless. Hello failures (bad frame, version, auth) never
	// fire it — the session never registered, nothing was routed
	// through it, and a dial that failed auth under a live node's
	// id must not end that node's jobs.
	OnNodeDown func(nodeID string)
}

func (c *Config) setDefaults() {
	if c.Store == nil {
		c.Store = identity.NewMap(c.Tokens)
	}
	if c.HeartbeatS <= 0 {
		c.HeartbeatS = DefaultHeartbeatS
	}
	if c.PingInterval <= 0 {
		c.PingInterval = DefaultPingInterval
	}
	if c.PingTimeout <= 0 {
		c.PingTimeout = c.PingInterval
	}
	if c.MaxMisses <= 0 {
		c.MaxMisses = DefaultMaxMisses
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if c.ReadLimit <= 0 {
		c.ReadLimit = defaultReadLimit
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// Node is a registry snapshot: one node's identity, lifecycle state,
// last capacity advertisement, and when it was last heard from. Get
// and Nodes return deep copies — the Capacity map and slices are
// copies too — so callers cannot race the session that owns the live
// values. State is "" until the first capacity advertisement, a
// protocol.NodeState* while connected, and StateOffline once the
// connection is gone. EngineBuild is the build number hello's
// daemon.engine reported, when its identity names one — a reported
// fact now (§3), floored against nothing (#110).
//
// LastAdvertised (#317) is the restart window's memory: per model,
// when this node last carried it in a capacity advertisement. It
// outlives the advertisement it was learned from — a model that drops
// out of a later frame keeps its timestamp, and a reconnect carries
// the map across — so the router can tell "this node served the model
// moments ago and is restarting or re-verifying" from "no node ever
// served it." It is classification-only: the router never routes on
// it (servesModel and judge read Capacity and State, never this).
type Node struct {
	ID          string
	Connected   bool
	State       string
	LastSeen    time.Time
	EngineBuild int
	Capacity    *protocol.Capacity

	LastAdvertised map[string]time.Time
}

// entry is the registry's live record: the snapshot (node) plus the
// session that owns it, nil once disconnected.
type entry struct {
	node    Node
	session *session
}

// Hub owns the node registry and the /node endpoint. Create with New;
// mount Handler; query Get/Nodes; shut down with Close.
type Hub struct {
	cfg Config
	log *slog.Logger

	mu       sync.Mutex
	closed   bool
	nodes    map[string]*entry     // node_id → entry
	sessions map[*session]struct{} // live sessions, from track to dropSession
	done     sync.WaitGroup        // running session goroutines

	mid atomic.Int64 // message ids for frames this hub sends

	// handlers holds OnFrame/OnNodeDown where session goroutines can
	// read them without a lock. New seeds it from Config; Attach
	// replaces it whole — both stores are atomic pointer swaps, so
	// wiring a relay after New never races a live session.
	handlers atomic.Pointer[handlers]
}

// handlers is the immutable callback pair the sessions consult.
type handlers struct {
	onFrame    func(nodeID string, msg protocol.Message)
	onNodeDown func(nodeID string)
}

func (h *Hub) onChallenge(nodeID string, msg *protocol.ChallengeResult) {
	if cb := h.cfg.OnChallenge; cb != nil {
		cb(nodeID, msg)
	}
}

func (h *Hub) onCapacity(nodeID string, c *protocol.Capacity) {
	if cb := h.cfg.OnCapacity; cb != nil {
		cb(nodeID, c)
	}
}

func (h *Hub) onProposal(nodeID string, msg *protocol.ModelPropose) {
	if cb := h.cfg.OnProposal; cb != nil {
		cb(nodeID, msg)
	}
}

// New builds a Hub, completing cfg's zero fields with the
// PROTOCOL.md-derived defaults.
func New(cfg Config) *Hub {
	cfg.setDefaults()
	h := &Hub{
		cfg:      cfg,
		log:      cfg.Log,
		nodes:    make(map[string]*entry),
		sessions: make(map[*session]struct{}),
	}
	h.handlers.Store(
		&handlers{onFrame: cfg.OnFrame, onNodeDown: cfg.OnNodeDown},
	)
	return h
}

// Attach replaces the frame and node-down handlers. The relay calls
// this from New, because it needs the hub before it can offer the
// callbacks the hub needs — construction order, undone by one atomic
// store. Safe to call while sessions run; sessions load the pair per
// frame, and a swap is visible to the next frame either side reads.
func (h *Hub) Attach(
	onFrame func(nodeID string, msg protocol.Message),
	onNodeDown func(nodeID string),
) {
	h.handlers.Store(&handlers{onFrame: onFrame, onNodeDown: onNodeDown})
}

// Handler serves the /node WebSocket endpoint: one session per dial.
// Mount it at any path — the protocol is scoped by the connection,
// not the URL. Origin checking stays at coder/websocket's secure
// default: daemon is a non-browser dialer and sends no Origin header,
// and token auth in hello — not the browser-origin rule — is this
// protocol's gate.
func (h *Hub) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.isClosed() {
			// Shutting down: refuse the upgrade outright rather than
			// accept a session Close would have to chase.
			http.Error(
				w,
				"guildhall is shutting down",
				http.StatusServiceUnavailable,
			)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			// Accept already answered the handshake with an HTTP
			// error; nothing this layer can add.
			h.log.Debug(
				"node upgrade failed",
				"remote",
				r.RemoteAddr,
				"err",
				err,
			)
			return
		}
		s := newSession(h, conn, r.RemoteAddr)
		if !h.track(s) {
			// Close ran between the pre-check and now: refuse the
			// dial instead of leaving an untracked session behind.
			conn.CloseNow()
			return
		}
		go func() {
			defer h.done.Done()
			s.run()
		}()
	})
}

func (h *Hub) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// track marks s as live before its goroutine exists — inside the same
// mutex critical section Close takes, so a session is either in
// Close's halt snapshot or refused outright; nothing is added while
// Close waits. done.Add rides the same lock: the WaitGroup's Add
// happens-before Wait via the mutex handoff (Add after the goroutine
// could start, unsynchronized, would race Wait's counter read).
func (h *Hub) track(s *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.sessions[s] = struct{}{}
	h.done.Add(1)
	return true
}

// Get returns a deep copy of one node's registry snapshot.
func (h *Hub) Get(id string) (Node, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.nodes[id]
	if !ok {
		return Node{}, false
	}
	return e.node.snapshot(), true
}

// Nodes returns deep copies of every registry entry, sorted by ID.
func (h *Hub) Nodes() []Node {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Node, 0, len(h.nodes))
	for _, e := range h.nodes {
		out = append(out, e.node.snapshot())
	}
	slices.SortFunc(out, func(a, b Node) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// Close disconnects every session and waits for their cleanup: the
// registry shows every node offline when it returns, and dials that
// arrive after it begins are refused. For tests and shutdown.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	sessions := make([]*session, 0, len(h.sessions))
	for s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()
	for _, s := range sessions {
		s.halt()
	}
	h.done.Wait()
}

func (h *Hub) nextMID() string {
	return "gh_" + strconv.FormatInt(h.mid.Add(1), 10)
}

// Send writes one frame to node_id's live session — the dispatch
// half of the relay path. The hub stays content-blind: job.start and
// job.cancel pass through like any other frame, and the caller builds
// the complete message, envelope included (Marshal's checks apply).
// ErrNodeOffline means the node has no live session — the routing
// decision was stale, or the session died before its handshake's
// frames were out. A write error means the connection died
// mid-send. coder/websocket
// serializes writes internally, so Send is safe beside the ping loop
// and the session's own replies.
//
// The frame waits for the session's handshake to finish: §1 puts
// welcome first, and register runs before the welcome is written,
// so a dispatch that finds the entry in that window (a job.cancel
// from a killed job whose node re-dialed, a challenge dispatch
// racing a reconnect) would land ahead of the welcome — the
// daemon's decoder treats any non-welcome first frame as a fatal
// handshake failure, so the frame that jumped the queue kills the
// session it was sent to. The wait ends when the handshake's frames
// are out or the session dies; Send's callers run off the session's
// read goroutine, so the wait never blocks the node's own frames.
//
// The write runs under ctx: a node that accepts the connection and
// stops reading cannot hold the caller past ctx's bound. Callers
// pass a context with a deadline — a bare context.Background
// reintroduces the unbounded block (#508). What the bound does to
// the session depends on where the expiry lands. If it expires
// while a write is in flight, coder/websocket closes the connection
// and the node's cleanup marks it offline — the intended response to
// a stalled node, which liveness would kill anyway. If it expires
// before the write starts, with the frame still waiting on the
// handshake or on the writer's lock, Send returns the context's
// error and leaves the session alone.
func (h *Hub) Send(
	ctx context.Context, nodeID string, msg protocol.Message,
) error {
	h.mu.Lock()
	e, ok := h.nodes[nodeID]
	if !ok || e.session == nil {
		h.mu.Unlock()
		return ErrNodeOffline
	}
	s := e.session
	h.mu.Unlock()
	select {
	case <-s.readyCh:
		return s.send(ctx, msg)
	case <-s.ctx.Done():
		// The handshake died — the connection, a replacement dial,
		// or hub Close. The dispatch decision was stale: offline is
		// the honest answer, same as a node that never registered.
		return ErrNodeOffline
	case <-ctx.Done():
		// The caller's bound ran out while the frame waited on the
		// handshake: the honest answer is the context's own error.
		return ctx.Err()
	}
}

// SendModelDrop delivers the model.drop directive (#473) to every
// connected node bound to member, and reports how many accepted it
// and how many nodes the member holds. The directive tells each node
// to drop the delisted model from its engine config so a restart does
// not re-propose it; the catalog update that follows already stops it
// advertising. A node that is offline, or whose handshake is not yet
// out, is not reached — Send answers ErrNodeOffline for it, and the
// count falls short. The member's total is the identity store's bound
// count, connected or not, so the report reads "reached of total".
// When the identity store cannot be read, the error comes back with
// zero counts: the caller must not report a machine count it could
// not enumerate.
func (h *Hub) SendModelDrop(
	ctx context.Context, member, model string,
) (int, int, error) {
	if h.cfg.Store == nil || member == "" {
		return 0, 0, nil
	}
	bindings, err := h.cfg.Store.List(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf(
			"hub: list the nodes of %s: %w", member, err,
		)
	}
	var nodes []string
	for _, b := range bindings {
		if b.Member == member {
			nodes = append(nodes, b.NodeID)
		}
	}
	return h.sendModelDrop(ctx, nodes, model)
}

// SendModelDropToAll delivers the model.drop directive to every
// connected node in the hall, whichever member holds it (#504): the
// founder pulling an entry no proposal stands behind cannot know
// whose machines serve it, so the directive goes to all of them. The
// counts read as in SendModelDrop, over every binding. New always
// installs a store, so there is no nil-store guard here.
func (h *Hub) SendModelDropToAll(
	ctx context.Context, model string,
) (int, int, error) {
	bindings, err := h.cfg.Store.List(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf(
			"hub: list the nodes for the model drop: %w", err,
		)
	}
	nodes := make([]string, 0, len(bindings))
	for _, b := range bindings {
		nodes = append(nodes, b.NodeID)
	}
	return h.sendModelDrop(ctx, nodes, model)
}

// sendModelDrop is the two scopes' shared send: the directive to
// each node in nodes, counting the accepts. The fan-out runs in
// parallel under the caller's ctx, so one stalled node cannot
// consume the ctx's budget or starve the others: every write starts
// at once and the whole fan-out answers within the bound. A node
// whose write is in flight when the bound expires has its connection
// torn down (#508's intended response); a node still waiting on its
// handshake is not written and not torn down. Healthy nodes' writes
// complete long before the bound.
func (h *Hub) sendModelDrop(
	ctx context.Context, nodes []string, model string,
) (int, int, error) {
	msg := &protocol.ModelDrop{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeModelDrop,
			MID: h.nextMID(), TS: h.cfg.Now().UTC(),
		},
		Model: model,
	}
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		reached int
	)
	for _, id := range nodes {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if err := h.Send(ctx, id, msg); err == nil {
				mu.Lock()
				reached++
				mu.Unlock()
			} else if !errors.Is(err, ErrNodeOffline) {
				h.log.Warn(
					"model.drop: the directive failed to a node",
					"node_id", id, "model", model, "err", err,
				)
			}
		}(id)
	}
	wg.Wait()
	return reached, len(nodes), nil
}

// register installs s as node_id's live session, returning the session
// it replaced (nil if none). A replaced session is halted by the
// caller — reconnect-beats-waiting: a node's new dial takes over
// immediately instead of losing the race to a half-dead connection.
// track owns sessions-set membership; this only owns the node entry.
func (h *Hub) register(s *session) (replaced *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// The restart window's memory (#317) crosses the reconnect: a
	// node that re-dials under the same id keeps the models it last
	// advertised, so the router can answer "restarting" rather than
	// "never" while the fresh session has yet to advertise. The map
	// is cloned so the successor owns it outright.
	var lastAd map[string]time.Time
	if e, ok := h.nodes[s.nodeID]; ok {
		replaced = e.session
		lastAd = copyStringTimeMap(e.node.LastAdvertised)
	}
	h.nodes[s.nodeID] = &entry{
		node: Node{
			ID:             s.nodeID,
			Connected:      true,
			EngineBuild:    s.engineBuild,
			LastAdvertised: lastAd,
		},
		session: s,
	}
	return replaced
}

func (h *Hub) updateCapacity(s *session, c *protocol.Capacity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.nodes[s.nodeID]; ok && e.session == s {
		now := h.cfg.Now()
		e.node.State = c.State
		e.node.Capacity = copyCapacity(c)
		e.node.LastSeen = now
		// The restart window's memory (#317): stamp every model this
		// ad carries. A model absent from a later frame keeps its
		// stamp — the recency window, not an explicit delete, retires
		// it — so a model that briefly drops out (re-verifying) is
		// still remembered as recently served.
		if e.node.LastAdvertised == nil {
			e.node.LastAdvertised = make(map[string]time.Time, len(c.Models))
		}
		for _, ms := range c.Models {
			e.node.LastAdvertised[ms.ID] = now
		}
		pruneAdvertisedMemory(e.node.LastAdvertised)
	}
}

// maxAdvertisedMemory caps how many models' stamps one entry remembers
// (#317). The stamps exist only to answer the restart window's "was
// this model served recently" question; nothing else reads them.
// Without a cap the map would grow for the life of the hub: a daemon
// rotating weight (model ids carrying a version suffix) accumulates a
// stamp per version, and a buggy or hostile node can send frames full
// of distinct model ids without bound. The restart window only asks
// about recent advertisements, so the cap keeps the most recent
// maxAdvertisedMemory stamps and drops older ones. This is a count cap,
// not a time cap, so it interacts with RestartWindow: a node that
// accumulates more distinct ids than this within one window has its
// oldest in-window stamps pruned and those models answer 404 during an
// outage. A node serving more distinct models than this is not a shape
// phase 0 has to answer for.
const maxAdvertisedMemory = 256

// pruneAdvertisedMemory keeps the most recent maxAdvertisedMemory
// stamps and drops the oldest. Called under h.mu from updateCapacity.
// The common case — a node re-advertising its standing models — never
// crosses the cap and returns without sorting. When one frame alone
// carries more than the cap, its stamps share a timestamp and the sort
// is unstable over map order, so the kept subset is arbitrary and
// shifts frame to frame.
func pruneAdvertisedMemory(m map[string]time.Time) {
	if len(m) <= maxAdvertisedMemory {
		return
	}
	type stamp struct {
		model string
		at    time.Time
	}
	all := make([]stamp, 0, len(m))
	for model, at := range m {
		all = append(all, stamp{model, at})
	}
	slices.SortFunc(all, func(a, b stamp) int { return b.at.Compare(a.at) })
	for _, s := range all[maxAdvertisedMemory:] {
		delete(m, s.model)
	}
}

func (h *Hub) touch(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.nodes[s.nodeID]; ok && e.session == s {
		e.node.LastSeen = h.cfg.Now()
	}
}

// dropSession removes s from the hub and marks its node offline —
// unless another session already took the entry over (replaced
// sessions must not clobber their successor: the session-identity
// check is what makes replacement race-free).
func (h *Hub) dropSession(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, s)
	if e, ok := h.nodes[s.nodeID]; ok && e.session == s {
		e.session = nil
		e.node.Connected = false
		e.node.State = StateOffline
	}
}

// snapshot deep-copies a registry Node: the Capacity frame's map and
// slices are copied so no caller can mutate what the next caller
// reads.
func (n Node) snapshot() Node {
	out := n
	out.Capacity = copyCapacity(n.Capacity)
	out.LastAdvertised = copyStringTimeMap(n.LastAdvertised)
	return out
}

func copyCapacity(c *protocol.Capacity) *protocol.Capacity {
	if c == nil {
		return nil
	}
	out := *c
	out.Bench = copyStringFloatMap(c.Bench)
	out.Models = append([]protocol.ModelSlot(nil), c.Models...)
	return &out
}

func copyStringFloatMap(m map[string]float64) map[string]float64 {
	if m == nil {
		return nil
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func copyStringTimeMap(m map[string]time.Time) map[string]time.Time {
	if m == nil {
		return nil
	}
	out := make(map[string]time.Time, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
