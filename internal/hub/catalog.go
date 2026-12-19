package hub

import (
	"github.com/mcdonc/inferguild/protocol"
)

// Catalog is the guildhall's held Book of Rates as the hub sees it
// (§4): welcome carries its version (§1), and its full signed body
// goes to every node on connect and on change. Snapshot is one
// call — version, body, and signature come from the same instant,
// so a concurrent reload cannot split a welcome from the
// catalog.update that follows it. Version 0 means no catalog. The
// catalog service (internal/catalog) implements it; the hub stays
// blind to how the body is held, signed, or reloaded.
type Catalog interface {
	// Snapshot returns the current publishable catalog: version,
	// body, and signature.
	Snapshot() (version int, cat protocol.Catalog, signature string)
}

// PublishCatalog sends the current catalog to every connected node
// whose handshake is complete — §4's on-change half, and the whole
// point of "catalogs are small": a full snapshot republished, not
// a delta to compute. The catalog service's OnChange wires here
// (main does it). A session that dies mid-send is logged, not
// failed: its node's reconnect handshake gets the same catalog
// with its welcome. Sessions still in their handshake are skipped:
// their welcome and on-connect update are built from a fresh
// Snapshot on the session's own goroutine, so the version the
// welcome names and the body that follows it stay in order — a
// publish interleaved ahead of them could deliver the new version
// before the welcome that names it. The skip has one accepted
// window: a publish landing between a handshake's Snapshot read
// and its ready close leaves that node on the pre-publish catalog
// until the next change or its next reconnect.
func (h *Hub) PublishCatalog() {
	c := h.cfg.Catalog
	if c == nil {
		return
	}
	version, cat, sig := c.Snapshot()
	if version <= 0 {
		return
	}
	msg := &protocol.CatalogUpdate{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCatalogUpdate,
			MID: h.nextMID(), TS: h.cfg.Now().UTC(),
		},
		CatalogVersion: version,
		Signature:      sig,
		Catalog:        cat,
	}
	h.mu.Lock()
	sessions := make([]*session, 0, len(h.nodes))
	for _, e := range h.nodes {
		if e.session != nil && e.session.ready() {
			sessions = append(sessions, e.session)
		}
	}
	h.mu.Unlock()
	for _, s := range sessions {
		if err := s.send(msg); err != nil {
			h.log.Debug(
				"catalog publish failed",
				"node_id",
				s.nodeID,
				"version",
				version,
				"err",
				err,
			)
		}
	}
}
