package ledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The store's transaction-internal fault paths (issue #438): the
// arms a dead context cannot reach, because the transaction's begin
// fails first. Each fault below is installed on a healthy seeded
// store — a trigger that refuses one write, a dropped table that
// fails one read, a row with a REAL groats sum — and the act that
// crosses it reports the fault, with the store still consistent.

// installFault installs one refusing trigger or table change.
func installFault(t *testing.T, s *Store, ddl string) {
	t.Helper()
	if _, err := s.db.Exec(ddl); err != nil {
		t.Fatalf("install fault (%s): %v", ddl, err)
	}
}

// dropTable removes a table the act reads, so the read itself fails.
func dropTable(t *testing.T, s *Store, table string) {
	t.Helper()
	// Foreign keys off for the drop: the children still hold rows
	// that reference the table being removed.
	installFault(t, s, "PRAGMA foreign_keys=OFF; DROP TABLE "+table)
}

func mustErr(t *testing.T, name string, err error, marker string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: the fault was not reported", name)
	}
	if marker != "" && !strings.Contains(err.Error(), marker) {
		t.Fatalf("%s: fault %q does not carry %q", name, err, marker)
	}
}

// refuseInsert refuses inserts on one table.
func refuseInsert(table, marker string) string {
	return "CREATE TRIGGER refuse_" + table + "_ins BEFORE INSERT ON " +
		table + " BEGIN SELECT RAISE(ABORT, 'fault: " + marker + "'); END"
}

// refuseUpdate refuses updates on one table.
func refuseUpdate(table, marker string) string {
	return "CREATE TRIGGER refuse_" + table + "_upd BEFORE UPDATE ON " +
		table + " BEGIN SELECT RAISE(ABORT, 'fault: " + marker + "'); END"
}

// refuseDelete refuses deletes on one table.
func refuseDelete(table, marker string) string {
	return "CREATE TRIGGER refuse_" + table + "_del BEFORE DELETE ON " +
		table + " BEGIN SELECT RAISE(ABORT, 'fault: " + marker + "'); END"
}

// TestBoxRefusesBrokenWrites: the open path's ensureBox arms — the
// box member insert and the three credential sweeps — each refuse
// through a trigger, and the reopen reports it.
func TestBoxRefusesBrokenWrites(t *testing.T) {
	faults := []struct {
		ddl    string
		marker string
	}{
		{refuseInsert("members", "member insert"),
			"ensure the common box"},
		{refuseDelete("member_tokens", "token sweep"),
			"sweep the box's member tokens"},
		{refuseDelete("api_keys", "key sweep"),
			"sweep the box's api keys"},
		{refuseDelete("node_tokens", "node sweep"),
			"sweep the box's nodes"},
	}
	for _, f := range faults {
		s, path := openInternal(t)
		// The sweeps delete per row, so the box needs a row of each
		// kind for its trigger to fire.
		installFault(t, s,
			"INSERT INTO member_tokens (token_hash, member, issued) "+
				"VALUES ('bt_box', '"+BoxMember+"', 'x')")
		installFault(t, s,
			"INSERT INTO api_keys (token_hash, member, label, issued) "+
				"VALUES ('ak_box', '"+BoxMember+"', 'app', 'x')")
		installFault(t, s,
			"INSERT INTO node_tokens (node_id, token, member, issued) "+
				"VALUES ('nt_box', 'nt_box', '"+BoxMember+"', 'x')")
		installFault(t, s, f.ddl)
		if err := s.Close(); err != nil {
			t.Fatalf("close before reopen: %v", err)
		}
		_, err := Open(context.Background(), path)
		mustErr(t, "reopen with "+f.marker, err, f.marker)
	}
}

// TestInvitationActsRefuseBrokenWrites: the draft insert, the cosign
// update, and the grant update each refuse through a trigger.
func TestInvitationActsRefuseBrokenWrites(t *testing.T) {
	ctx := context.Background()

	s := seedWide(t)
	_, err := s.DraftInvitation(
		ctx, "dee", "dee@example.com", "why", "ada",
	)
	if err != nil {
		t.Fatalf("draft: %v", err)
	}
	installFault(t, s, refuseInsert("invitations", "draft"))
	_, err = s.DraftInvitation(ctx, "eve", "eve@example.com", "why", "ada")
	mustErr(t, "draft insert", err, "draft invitation")

	s = seedWide(t)
	inv, err := s.DraftInvitation(
		ctx, "dee", "dee@example.com", "why", "ada",
	)
	if err != nil {
		t.Fatalf("draft: %v", err)
	}
	installFault(t, s, refuseUpdate("invitations", "cosign"))
	_, err = s.CosignInvitation(ctx, inv.ID, "brin")
	mustErr(t, "cosign update", err, "cosign invitation")

	s = seedWide(t)
	inv3, derr := s.DraftInvitation(
		ctx, "dee", "dee@example.com", "why", "ada",
	)
	if derr != nil {
		t.Fatalf("draft: %v", derr)
	}
	if _, cerr := s.CosignInvitation(ctx, inv3.ID, "brin"); cerr != nil {
		t.Fatalf("cosign: %v", cerr)
	}
	minted, merr := s.MintInvitation(
		ctx, inv3.ID, "inv_F", time.Now().Add(time.Hour),
	)
	if merr != nil {
		t.Fatalf("mint: %v", merr)
	}
	installFault(t, s, refuseUpdate("invitations", "grant"))
	err = s.GrantInvitation(ctx, minted.ID, "hash_f")
	mustErr(t, "grant update", err, "grant invitation")

	// The self-executed invitation's validation: every field must
	// arrive filled.
	s = seedWide(t)
	_, err = s.SelfExecuteInvitation(
		ctx, "", "e@example.com", "why", "ada", "inv_X",
		wideNow.Add(time.Hour),
	)
	mustErr(t, "self-execute empty", err, "needs invitee")
}

// TestMemberReadsRefuseBrokenTables: the acts that read the members
// table directly report a missing or unreadable table.
func TestMemberReadsRefuseBrokenTables(t *testing.T) {
	ctx := context.Background()

	s := seedWide(t)
	dropTable(t, s, "invitations")
	_, err := s.Grants(ctx)
	mustErr(t, "grants read", err, "grants")
	_, _, err = s.AddressOf(ctx, "ada")
	mustErr(t, "address grants read", err, "address for ada")

	s = seedWide(t)
	dropTable(t, s, "members")
	err = s.Elevate(ctx, "brin", "why")
	mustErr(t, "elevate read", err, "elevate brin")
	_, err = s.Gift(ctx, "brin", "cy", 5, "hi", 0)
	mustErr(t, "gift read", err, "gift: member brin")
	err = s.SetSweepOptOut(ctx, "brin", "why")
	mustErr(t, "opt-out read", err, "sweep opt-out: member brin")
	err = s.ClearSweepOptOut(ctx, "cy", "back")
	mustErr(t, "opt-in read", err, "sweep opt-in: member cy")
	err = s.SetDrawCap(ctx, "brin", 500, "why")
	mustErr(t, "draw cap read", err, "draw cap: member brin")
	err = s.SetFloor(ctx, "brin", -10)
	mustErr(t, "floor read", err, "floor: member brin")
	err = s.GrantRedeemed(ctx, 1, "zed", "h", 0)
	mustErr(t, "redeem gate read", err, "redeem: member zed")

	// The sweep's member read: members as a view whose name column
	// is an integer, so the list scans fail.
	sweepFault := SweepOpts{
		Day:      SweepDay(wideNow.Add(48*time.Hour), 24*time.Hour),
		Interval: "24h0m0s", Now: wideNow.Add(48 * time.Hour),
	}
	s = seedWide(t)
	installFault(t, s,
		"CREATE TABLE members_copy AS SELECT name FROM members")
	dropTable(t, s, "members")
	installFault(t, s,
		"CREATE VIEW members AS SELECT name, 'x' AS created, "+
			"0 AS elevated, NULL AS disabled, 0 AS system FROM gone")
	_, err = s.Sweep(ctx, sweepFault)
	mustErr(t, "sweep member list", err, "members")

	s = seedWide(t)
	installFault(t, s,
		"CREATE TABLE members_copy AS SELECT name FROM members")
	dropTable(t, s, "members")
	installFault(t, s,
		"CREATE VIEW members AS SELECT name, 5 AS created, "+
			"0 AS elevated, NULL AS disabled FROM members_copy")
	_, err = s.Sweep(ctx, sweepFault)
	mustErr(t, "sweep member read", err, "member")
}

// TestRedeemRefusesBrokenWrites: the redeem transaction's inner
// writes — member insert, disabled clear, token insert, invitation
// grant — each refuse through a trigger.
func TestRedeemRefusesBrokenWrites(t *testing.T) {
	ctx := context.Background()
	redeemable := func(t *testing.T) (*Store, int64, string) {
		s := seedWide(t)
		inv, err := s.DraftInvitation(
			ctx, "dee", "dee@example.com", "why", "ada",
		)
		if err != nil {
			t.Fatalf("draft: %v", err)
		}
		if _, err := s.CosignInvitation(ctx, inv.ID, "brin"); err != nil {
			t.Fatalf("cosign: %v", err)
		}
		minted, err := s.MintInvitation(
			ctx, inv.ID, "inv_R", time.Now().Add(time.Hour),
		)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return s, minted.ID, "h_" + inv.Code
	}

	s, id, hash := redeemable(t)
	installFault(t, s, refuseInsert("members", "member insert"))
	err := s.GrantRedeemed(ctx, id, "dee", hash, 0)
	mustErr(t, "redeem member insert", err, "redeem member dee")

	s, id, hash = redeemable(t)
	// The re-admission path: the invitee stands disabled, so the
	// grant's mark-clear matches a row. The disable only marks a
	// member whose credentials it actually swept, so dee needs one.
	if err := s.EnsureMember(ctx, "dee"); err != nil {
		t.Fatalf("ensure dee: %v", err)
	}
	installFault(t, s,
		"INSERT INTO member_tokens (token_hash, member, issued) "+
			"VALUES ('h_dee', 'dee', 'x')")
	if _, _, _, _, err := s.DisableMember(ctx, "dee"); err != nil {
		t.Fatalf("disable dee: %v", err)
	}
	installFault(t, s,
		"CREATE TRIGGER refuse_clear BEFORE UPDATE ON members "+
			"WHEN NEW.disabled = '' "+
			"BEGIN SELECT RAISE(ABORT, 'fault: clear'); END")
	err = s.GrantRedeemed(ctx, id, "dee", hash, 0)
	mustErr(t, "redeem disabled clear", err, "redeem member dee")

	s, id, hash = redeemable(t)
	installFault(t, s, refuseInsert("member_tokens", "token insert"))
	err = s.GrantRedeemed(ctx, id, "dee", hash, 0)
	mustErr(t, "redeem token insert", err, "redeem token")

	s, id, hash = redeemable(t)
	installFault(t, s, refuseUpdate("invitations", "grant"))
	err = s.GrantRedeemed(ctx, id, "dee", hash, 0)
	mustErr(t, "redeem grant", err, "grant invitation")
}

// TestDisableRefusesBrokenWrites: the disable transaction's three
// credential sweeps and the mark each refuse through a trigger.
func TestDisableRefusesBrokenWrites(t *testing.T) {
	ctx := context.Background()

	seedKeys := func(t *testing.T, s *Store, member string) {
		t.Helper()
		installFault(t, s,
			"INSERT INTO api_keys (token_hash, member, label, issued) "+
				"VALUES ('k_"+member+"', '"+member+"', 'app', 'x')")
	}

	s := seedWide(t)
	installFault(t, s, refuseDelete("member_tokens", "token delete"))
	_, _, _, _, err := s.DisableMember(ctx, "cy")
	mustErr(t, "disable token delete", err, "disable cy")

	s = seedWide(t)
	seedKeys(t, s, "cy")
	installFault(t, s, refuseDelete("api_keys", "key delete"))
	_, _, _, _, err = s.DisableMember(ctx, "cy")
	mustErr(t, "disable key delete", err, "disable cy")

	s = seedWide(t)
	installFault(t, s, refuseDelete("node_tokens", "node delete"))
	_, _, _, _, err = s.DisableMember(ctx, "brin")
	mustErr(t, "disable node delete", err, "disable brin")

	s = seedWide(t)
	installFault(t, s,
		"INSERT INTO sessions (id_hash, member, issued, expires) "+
			"VALUES ('s_cy', 'cy', 'x', '2099-01-01T00:00:00.000000000Z')")
	installFault(t, s, refuseDelete("sessions", "session delete"))
	_, _, _, _, err = s.DisableMember(ctx, "cy")
	mustErr(t, "disable session delete", err, "disable cy")

	s = seedWide(t)
	installFault(t, s, refuseUpdate("members", "mark"))
	_, _, _, _, err = s.DisableMember(ctx, "cy")
	mustErr(t, "disable mark", err, "mark cy disabled")
}

// TestElevateRefusesBrokenWrites: the elevate update and the event
// insert each refuse through a trigger.
func TestElevateRefusesBrokenWrites(t *testing.T) {
	ctx := context.Background()

	s := seedWide(t)
	installFault(t, s, refuseUpdate("members", "elevate"))
	err := s.Elevate(ctx, "cy", "why")
	mustErr(t, "elevate update", err, "elevate cy")

	s = seedWide(t)
	installFault(t, s, refuseInsert("member_events", "event"))
	err = s.Elevate(ctx, "cy", "why")
	mustErr(t, "elevate event", err, "elevate cy")
}

// TestDrawRefusesBrokenStates: the draw transaction's reads and
// writes, each faulted once — a dropped cap table, a REAL sum the
// scan refuses, and refusing inserts.
func TestDrawRefusesBrokenStates(t *testing.T) {
	ctx := context.Background()

	s := seedWide(t)
	dropTable(t, s, "draw_cap")
	_, err := s.Draw(ctx, "brin", 1, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw cap read", err, "draw")

	// A REAL groats row under the member's draw sum: the sum scans
	// into an int64 and refuses.
	s = seedWide(t)
	installFault(t, s,
		"INSERT INTO journal (ts, debit, credit, groats, kind) "+
			"VALUES ('2026-06-07T00:00:00Z', 'ada', 'brin', 1.5, 'draw')")
	_, err = s.Draw(ctx, "brin", 1, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw sum scan", err, "draws for brin")

	// The same REAL row under the box's balance: one credit leg only,
	// so the two sums differ and the result stays fractional.
	s = seedWide(t)
	installFault(t, s,
		"INSERT INTO journal (ts, debit, credit, groats, kind) "+
			"VALUES ('2026-06-07T00:00:00Z', 'ada', '"+BoxMember+
			"', 1.5, 'earn')")
	_, err = s.Draw(ctx, "brin", 1, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw box scan", err, "box balance")

	// A refusing member read: the members table is a view whose
	// created column is an integer.
	s = seedWide(t)
	installFault(t, s,
		"CREATE TABLE members_copy AS SELECT name FROM members")
	dropTable(t, s, "members")
	installFault(t, s,
		"CREATE VIEW members AS SELECT name, 5 AS created, "+
			"0 AS elevated, NULL AS disabled FROM members_copy")
	_, err = s.Draw(ctx, "brin", 1, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw member read", err, "draw: member brin")

	// The refused draw's event insert.
	s = seedWide(t)
	installFault(t, s, refuseInsert("member_events", "event"))
	_, err = s.Draw(ctx, "brin", 1_000_000, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw refusal event", err, "")

	// The refused draw's refusal count.
	s = seedWide(t)
	dropTable(t, s, "member_events")
	_, err = s.Draw(ctx, "brin", 1_000_000, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw refusal count", err, "refusal count for brin")

	// The healthy draw's append.
	s = seedWide(t)
	installFault(t, s, refuseInsert("journal", "append"))
	_, err = s.Draw(ctx, "brin", 1, 24*time.Hour, wideNow, 500)
	mustErr(t, "draw append", err, "draw brin")

	// The draw cap's own writes.
	s = seedWide(t)
	installFault(t, s, refuseInsert("draw_cap", "cap"))
	err = s.SetDrawCap(ctx, "brin", 500, "why")
	mustErr(t, "draw cap write", err, "draw cap brin")

	s = seedWide(t)
	installFault(t, s, refuseInsert("member_events", "event"))
	err = s.SetDrawCap(ctx, "brin", 500, "why")
	mustErr(t, "draw cap event", err, "")
}

// TestDrawRefusedRendersItsReason: the refusal's Error renders the
// underlying reason, the sentence the member reads.
func TestDrawRefusedRendersItsReason(t *testing.T) {
	boom := errors.New("over the cap")
	refused := &DrawRefused{Reason: boom}
	if refused.Error() != "over the cap" {
		t.Fatalf("Error = %q, want the reason verbatim", refused.Error())
	}
}

// TestGiftRefusesBrokenStates: the gift's balance scan and floor
// read each refuse.
func TestGiftRefusesBrokenStates(t *testing.T) {
	ctx := context.Background()

	s := seedWide(t)
	installFault(t, s,
		"INSERT INTO journal (ts, debit, credit, groats, kind) "+
			"VALUES ('2026-06-07T00:00:00Z', 'ada', 'brin', 1.5, 'earn')")
	_, err := s.Gift(ctx, "brin", "cy", 1, "hi", 0)
	mustErr(t, "gift balance scan", err, "balance for brin")

	s = seedWide(t)
	dropTable(t, s, "floors")
	_, err = s.Gift(ctx, "brin", "cy", 1, "hi", 0)
	mustErr(t, "gift floor read", err, "floor for brin")
}

// TestReversalRefusesBrokenStates: the reversal's reads, its
// once-gate race, and its append.
func TestReversalRefusesBrokenStates(t *testing.T) {
	ctx := context.Background()

	// A spend entry to reverse.
	seedSpend := func(t *testing.T, s *Store) {
		t.Helper()
		installFault(t, s,
			"INSERT INTO journal (ts, debit, credit, groats, kind, job) "+
				"VALUES ('2026-06-07T00:00:00Z', 'ada', 'brin', 10, "+
				"'spend', 'j_spend')")
	}

	s := seedWide(t)
	seedSpend(t, s)
	dropTable(t, s, "journal")
	_, err := s.Reverse(ctx, "j_spend")
	mustErr(t, "reversal read", err, "reversal: reading job j_spend")

	// The once-gate's second read: a reversal-suffixed row whose
	// scan fails.
	s = seedWide(t)
	seedSpend(t, s)
	installFault(t, s,
		"INSERT INTO journal (ts, debit, credit, groats, kind, job) "+
			"VALUES ('2026-06-07T00:00:00Z', 'ada', 'brin', 1.5, "+
			"'spend', 'j_spend"+reversalJobSuffix+"')")
	_, err = s.Reverse(ctx, "j_spend")
	mustErr(t, "reversal gate scan", err, "checking job j_spend")

	// The once-gate's race: the index refuses the insert the gate
	// let through. A unique index over the kind column stands in
	// for the lost race window.
	s = seedWide(t)
	seedSpend(t, s)
	installFault(t, s,
		"INSERT INTO journal (ts, debit, credit, groats, kind, job) "+
			"VALUES ('2026-06-07T00:00:00Z', 'ada', 'brin', 10, "+
			"'reversal', 'j_other')")
	installFault(t, s,
		"CREATE UNIQUE INDEX race_reversal ON journal(kind) "+
			"WHERE kind = 'reversal'")
	_, err = s.Reverse(ctx, "j_spend")
	mustErr(t, "reversal race", err, "already reversed")

	// The append itself.
	s = seedWide(t)
	seedSpend(t, s)
	installFault(t, s, refuseInsert("journal", "append"))
	_, err = s.Reverse(ctx, "j_spend")
	mustErr(t, "reversal append", err, "reversal: appending")
}

// TestSweepRefusesBrokenStates: the sweep's log read, its plan's
// reads, its log row, and its opt-out writes.
func TestSweepRefusesBrokenStates(t *testing.T) {
	ctx := context.Background()
	// A fresh day: the seed already swept wideNow's day, and the log
	// read answers "already swept" before the plan runs.
	opts := SweepOpts{
		Day:      SweepDay(wideNow.Add(48*time.Hour), 24*time.Hour),
		Interval: "24h0m0s", SliceBP: 1000,
		Now: wideNow.Add(48 * time.Hour),
	}

	s := seedWide(t)
	dropTable(t, s, "sweep_log")
	_, err := s.Sweep(ctx, opts)
	mustErr(t, "sweep log read", err, "log read")

	s = seedWide(t)
	dropTable(t, s, "journal")
	_, err = s.Sweep(ctx, opts)
	mustErr(t, "sweep replay", err, "sweep")

	s = seedWide(t)
	dropTable(t, s, "sweep_opt_out")
	_, err = s.Sweep(ctx, opts)
	mustErr(t, "sweep opt-outs read", err, "sweep")

	s = seedWide(t)
	installFault(t, s, refuseInsert("sweep_log", "log"))
	_, err = s.Sweep(ctx, opts)
	mustErr(t, "sweep log row", err, "log row")

	s = seedWide(t)
	installFault(t, s, refuseInsert("sweep_opt_out", "opt-out"))
	err = s.SetSweepOptOut(ctx, "brin", "away")
	mustErr(t, "opt-out write", err, "sweep opt-out brin")

	s = seedWide(t)
	installFault(t, s, refuseInsert("member_events", "event"))
	err = s.SetSweepOptOut(ctx, "brin", "away")
	mustErr(t, "opt-out event", err, "")

	s = seedWide(t)
	installFault(t, s, refuseDelete("sweep_opt_out", "opt-in"))
	err = s.ClearSweepOptOut(ctx, "cy", "back")
	mustErr(t, "opt-in delete", err, "sweep opt-in cy")

	s = seedWide(t)
	installFault(t, s, refuseInsert("member_events", "event"))
	err = s.ClearSweepOptOut(ctx, "cy", "back")
	mustErr(t, "opt-in event", err, "")

	// The overflow guard: a balance near the integer ceiling with a
	// slice rate makes the surplus exceed the slice product, and the
	// plan skips the line instead of overflowing.
	s = seedWide(t)
	installFault(t, s,
		"INSERT INTO journal (ts, debit, credit, groats, kind) "+
			"VALUES ('2026-06-07T00:00:00Z', 'ada', 'brin', "+
			"9223372036854775807, 'earn')")
	if _, err := s.Sweep(ctx, opts); err != nil {
		t.Fatalf("sweep with a ceiling balance: %v", err)
	}
}

// TestProposalActsRefuseBrokenWrites: the decide update, its
// event, and the provenance write (#473), plus the reads of a
// corrupt files column.
func TestProposalActsRefuseBrokenWrites(t *testing.T) {
	ctx := context.Background()

	s := seedWide(t)
	installFault(t, s, refuseUpdate("model_proposals", "decide"))
	_, err := s.DecideProposal(
		ctx, "brin", "wide-8b-q4", ProposalApproved, "ok", "", wideNow,
	)
	mustErr(t, "decide update", err, "decide proposal")

	s = seedWide(t)
	installFault(t, s, refuseInsert("member_events", "event"))
	_, err = s.DecideProposal(
		ctx, "brin", "wide-8b-q4", ProposalApproved, "ok", "", wideNow,
	)
	mustErr(t, "decide event", err, "record event")

	// The provenance write (#473) rides the same transaction: a
	// refused insert fails the whole decide, and the approval row
	// stays pending with it.
	s = seedWide(t)
	installFault(t, s, refuseInsert("catalog_ownership", "provenance"))
	_, err = s.DecideProposal(
		ctx, "brin", "wide-8b-q4", ProposalApproved, "ok",
		"wide-8b-q4", wideNow,
	)
	mustErr(t, "decide provenance", err, "provenance")
	pending, err := s.PendingProposal(ctx, "brin", "wide-8b-q4")
	if err != nil || pending == nil {
		t.Fatalf("the refused decide left the row: %v %v", pending, err)
	}

	s = seedWide(t)
	installFault(t, s, "UPDATE model_proposals SET files = 'not json'")
	_, err = s.PendingProposal(ctx, "brin", "wide-8b-q4")
	mustErr(t, "pending proposal read", err, "")
	_, err = s.PendingProposalsForModel(ctx, "wide-8b-q4")
	mustErr(t, "pending for model read", err, "")
	_, err = s.ProposalsFor(ctx, "brin")
	mustErr(t, "proposals for read", err, "")
}

// TestMeteredRefusesNegativeNodeCounts: the node's own report is
// audited for sign before the row lands.
func TestMeteredRefusesNegativeNodeCounts(t *testing.T) {
	ctx := context.Background()
	s := seedWide(t)
	neg := int64(-1)
	err := s.InsertMetered(ctx, Metered{
		Job: "j_neg", Member: "brin", Node: "n_1", Model: "m_1",
		NodeOutput: &neg,
	})
	mustErr(t, "negative node counts", err, "non-negative")
}

// TestBackupRefusesBrokenTrees: the snapshot and restore paths'
// filesystem refusals, each against a scratch tree.
func TestBackupRefusesBrokenTrees(t *testing.T) {
	ctx := context.Background()
	s := seedWide(t)
	dir := t.TempDir()

	// The snapshot dir is a file.
	file := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	_, err := s.Snapshot(ctx, file)
	mustErr(t, "snapshot dir is a file", err, "not a directory")

	// A dead context fails the VACUUM INTO.
	s = seedWide(t)
	dead, cancel := deadCtx()
	defer cancel()
	_, err = s.Snapshot(dead, t.TempDir())
	mustErr(t, "snapshot dead context", err, "snapshot")

	// Restore's destination stat fails with a non-existence error.
	good, err := s.Snapshot(ctx, dir)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	err = Restore(ctx, good, filepath.Join(file, "under-a-file"))
	mustErr(t, "restore dest under a file", err, "restore destination")

	// The snapshot cannot be opened.
	secret := filepath.Join(dir, "secret.db")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.Chmod(secret, 0o000); err != nil {
		t.Fatalf("chmod secret: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(secret, 0o600) })
	err = Restore(ctx, secret, filepath.Join(dir, "out.db"))
	mustErr(t, "restore unreadable snapshot", err, "restore")

	// The destination cannot be created: its parent is missing.
	err = Restore(ctx, good, filepath.Join(dir, "gone", "out.db"))
	mustErr(t, "restore unmakeable dest", err, "restore destination")

	// The copy fails: the snapshot is a directory.
	err = Restore(ctx, dir, filepath.Join(dir, "out2.db"))
	mustErr(t, "restore from a directory", err, "restore")

	// Prune's glob is malformed: the directory name carries the
	// metacharacters.
	bracket := filepath.Join(dir, "x[")
	if err := os.Mkdir(bracket, 0o755); err != nil {
		t.Fatalf("mkdir bracket: %v", err)
	}
	err = PruneSnapshots(bracket, 1)
	mustErr(t, "prune malformed glob", err, "prune")

	// Prune's remove fails: the entry is a non-empty directory
	// shaped like a snapshot.
	pruneDir := t.TempDir()
	stale := filepath.Join(pruneDir, snapshotName(
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	))
	if err := os.Mkdir(stale, 0o755); err != nil {
		t.Fatalf("mkdir stale: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(stale, "x"), []byte("x"), 0o644,
	); err != nil {
		t.Fatalf("write inside stale: %v", err)
	}
	// A second, ordinary snapshot: with keep 1 the directory is the
	// entry the prune tries to remove.
	keep := filepath.Join(pruneDir, snapshotName(
		time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	))
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatalf("write keep: %v", err)
	}
	err = PruneSnapshots(pruneDir, 1)
	mustErr(t, "prune unremovable entry", err, "prune")
}
