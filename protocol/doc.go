// Package protocol holds the wire message types shared by the beadle
// and the guildhall — the Go implementation of the contract in
// docs/PROTOCOL.md.
//
// The package is the v1 surface of that contract: every message embeds
// Envelope (v, type, mid, ts), Marshal and Decode move frames across
// the wire, and the forward-compatibility rules — ignore unknown
// fields, ignore unknown message types, N−1 version acceptance — are
// pinned by tests, not assumed. Transport, handlers, and policy live
// elsewhere.
package protocol
