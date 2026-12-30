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
		ctx, "daemon", "qwen3-14b-q4", false, time.Now(),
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
		ctx, "daemon", "qwen3-14b-q4", false, time.Now(),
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

// TestRecordModelDelistedRefusesOwnerList: with the provenance
// table gone, the owner read fails before the delete — the delist
// reports it rather than clear rows it could not see.
func TestRecordModelDelistedRefusesOwnerList(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	dropTable(t, s, "catalog_ownership")
	err := s.RecordModelDelisted(
		ctx, "founder", "qwen3-14b-q4", true, time.Now(),
	)
	mustErr(t, "delist owner list", err, "delist ownership")
}

// TestRecordModelDelistedRefusesOwnerEventInsert: the founder's
// pull of a member's entry writes the owner's event after the
// actor's; a trigger that refuses the second insert fails the act.
func TestRecordModelDelistedRefusesOwnerEventInsert(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	if err := s.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatal(err)
	}
	installFault(t, s,
		"INSERT INTO catalog_ownership (entry_id, member) "+
			"VALUES ('qwen3-14b-q4', 'daemon')")
	installFault(t, s,
		"CREATE TRIGGER refuse_owner_event BEFORE INSERT ON member_events "+
			"WHEN NEW.member = 'daemon' AND NEW.kind = 'model_delisted' "+
			"BEGIN SELECT RAISE(ABORT, 'owner event'); END")
	err := s.RecordModelDelisted(
		ctx, "founder", "qwen3-14b-q4", true, time.Now(),
	)
	mustErr(t, "owner event insert", err, "record delist for daemon")
}

// TestRecordModelDelistedRefusesMemberEnsure: the record ensures the
// actor's members row first (#504); a trigger that refuses the insert
// fails the act before anything else is written.
func TestRecordModelDelistedRefusesMemberEnsure(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	installFault(t, s, refuseInsert("members", "record delist"))
	err := s.RecordModelDelisted(
		ctx, "newcomer", "qwen3-14b-q4", true, time.Now(),
	)
	mustErr(t, "member ensure", err, "record delist: ensure newcomer")
}
