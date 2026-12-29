package ledger

import (
	"context"
	"testing"
	"time"
)

// The delist's ledger arms (#473): the fault paths the guildhall
// fixture's healthy ledger cannot reach. Each installs a fault on a
// healthy store — a dropped table that fails one read, a trigger
// that refuses one write — and the act that crosses it reports the
// fault. The guildhall delist tests pin the happy path and the
// HTTP refusals; these pin the store's own error arms.

// TestOwnsCatalogEntryRefusesBrokenTable: the provenance count's
// error arm. With the table dropped, the count fails and the read
// reports it.
func TestOwnsCatalogEntryRefusesBrokenTable(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	dropTable(t, s, "catalog_ownership")
	_, err := s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "daemon")
	mustErr(t, "ownership read", err, "ownership of qwen3-14b-q4")
}

// TestRecordModelDelistedRefusesOwnershipDelete: the provenance
// delete's error arm. The delist's transaction deletes the entry's
// ownership rows first; a trigger that refuses the delete fails the
// whole act before the event is written.
func TestRecordModelDelistedRefusesOwnershipDelete(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	if err := s.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	// The provenance row the delete must remove.
	installFault(t, s,
		"INSERT INTO catalog_ownership (entry_id, member) "+
			"VALUES ('qwen3-14b-q4', 'daemon')")
	installFault(t, s,
		refuseDelete("catalog_ownership", "delist ownership"))
	err := s.RecordModelDelisted(
		ctx, "daemon", "qwen3-14b-q4", time.Now(),
	)
	mustErr(t, "delist ownership delete", err, "delist ownership")
}

// TestRecordModelDelistedRefusesEventInsert: the event write's
// error arm. With the ownership delete clear, the event insert is
// the act's next write; a trigger that refuses it fails the delist.
func TestRecordModelDelistedRefusesEventInsert(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	installFault(t, s, refuseInsert("member_events", "record delist"))
	err := s.RecordModelDelisted(
		ctx, "daemon", "qwen3-14b-q4", time.Now(),
	)
	mustErr(t, "delist event insert", err, "record delist")
}

// TestMemberEventsRefusesBrokenTable: the event list's error arm.
// With the table dropped, the list fails and the read reports it.
func TestMemberEventsRefusesBrokenTable(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	dropTable(t, s, "member_events")
	_, err := s.MemberEvents(ctx, "daemon")
	mustErr(t, "events read", err, "events for daemon")
}
