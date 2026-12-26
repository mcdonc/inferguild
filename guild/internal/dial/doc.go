// Package dial is the daemon's outbound half of PROTOCOL.md §1: it
// dials the guildhall's /node endpoint, performs the hello/welcome
// handshake, advertises capacity on the welcome.heartbeat_s cadence,
// and reconnects with exponential backoff (Conventions: 1s → 30s,
// forever). It is the mirror of internal/hub — one package
// on each side of the same wire.
//
// The same shape as the hub: a Config with every timing injectable
// (tests run in milliseconds), a library Dialer that main wraps
// thinly, and one session per connection. The dialer always dials
// out; the daemon never accepts connections (Conventions: Transport).
// Advertisements flow on the welcome.heartbeat_s cadence and on
// change (Dialer.Notify) — §1.3's both halves. Job admission is
// gated on the endpoint's slot count (§7, #381) — the total, not
// the slots_free the advertisement carries: a job.start beyond it
// is answered job.reject "overloaded" for the gateway to reroute,
// rather than fired at a full engine to become its 429.
//
// Liveness is symmetric by design: the guildhall pings the daemon
// (§1.4 — the daemon answers by reading, which coder/websocket's
// read path does automatically), and the daemon pings the guildhall
// so a silent half-open connection is detected within seconds
// instead of TCP's retransmit timeout (~15 minutes). Without the
// outbound ping, "reconnect forever" would only hold for clean
// closes; a guildhall that vanishes silently would park the daemon
// on a dead socket.
package dial
