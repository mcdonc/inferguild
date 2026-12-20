// Package hub is the guildhall's node session layer (issue #8): the
// /node WebSocket endpoint daemon dials, hello/welcome session setup
// with the N−1 version rule and phase-0 token auth, the in-memory node
// registry, and liveness tracking via native WebSocket pings.
//
// This is the first real behavior on top of package protocol — it
// speaks protocol.Message frames only, through protocol.Decode and
// protocol.Marshal. Routing, jobs, the catalog push, and TLS are
// deliberately absent (their own subissues); the registry here is the
// surface those subissues build on.
//
// Scope notes a reviewer will want pinned: unknown message types are
// ignored without reply (PROTOCOL.md, Conventions: forward
// compatibility); known types the phase-0 hub does not act on
// (link.*, job.*, stream.*) are ignored the same way until their
// subissues land. A bad frame gets error{code: "bad_message"} but does
// not kill the session — the peer may recover. Session-level failures
// (unsupported_version, auth_failed) reply the error frame and close.
// Tokens are bearer secrets: never logged, never echoed (pinned by
// tests).
package hub

//
// The package lives at the repository root's internal/ tree (moved
// from guildhall/internal/hub by issue #12): Go's internal rule would
// otherwise forbid the daemon's acceptance tests from importing it,
// and the phase-0 contract they pin — a real hub and a real dialer
// in one process — is exactly the two-sides-of-one-wire guarantee
// the protocol exists to make. Runtime imports stay a guildhall
// concern by convention; the visibility Go enforces is
// module-internal either way.
