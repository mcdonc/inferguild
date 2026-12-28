package main

// ledgercheck's own alarm paths (issue #371): the tool is the
// chaos lane's referee, and a referee whose findings never fire is
// theater. Each test seeds a store through the ledger's public API
// with exactly one invariant broken and pins the finding's
// sentence. The clean store pins the quiet path — the summary
// counts and no findings.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// seed opens a fresh store in t's temp dir with both members in
// place, the caller shaping the entries from there.
func seed(t *testing.T) string {
	ctx := context.Background()
	t.Helper()
	path := t.TempDir() + "/ledger.db"
	s, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendEntry(t *testing.T, path string, e ledger.Entry) {
	ctx := context.Background()
	t.Helper()
	s, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Append(ctx, e); err != nil {
		t.Fatal(err)
	}
}

// TestCleanStoreHolds pins the quiet path: gifts and self-dealt
// spends with their metering rows in place, and no finding.
func TestCleanStoreHolds(t *testing.T) {
	ctx := context.Background()
	path := seed(t)
	appendEntry(t, path, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 5, Kind: "gift",
	})
	appendEntry(t, path, ledger.Entry{
		Debit: "bob", Credit: "bob", Groats: 1, Kind: "spend", Job: "j_1",
	})
	s, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertMetered(ctx, ledger.Metered{
		Job: "j_1", Member: "bob", Node: "n_1", Model: "mock-8b-q4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	err = check(ctx, path)
	if err != nil {
		t.Fatalf("a clean store failed: %v", err)
	}
}

// TestSpendWithoutMeteredRowFails pins the pairing's strict
// direction: a spend entry whose job has no metering row was posted
// from nowhere — the terminal path writes the row first, so the
// entry cannot legally exist without it. Metered answers (nil, nil)
// for an absent row, not an error, so the check must read the row
// itself, not only the error.
func TestSpendWithoutMeteredRowFails(t *testing.T) {
	path := seed(t)
	appendEntry(t, path, ledger.Entry{
		Debit: "alice", Credit: "alice", Groats: 1, Kind: "spend", Job: "j_9",
	})

	err := check(context.Background(), path)
	if err == nil {
		t.Fatal("a spend entry with no metering row passed the check")
	}
	var fs *findings
	if !errors.As(err, &fs) {
		t.Fatalf("check returned %T, want *findings", err)
	}
	if len(fs.list) != 1 {
		t.Fatalf("findings %v, want exactly the spend-pairing one", fs.list)
	}
	if !strings.Contains(fs.list[0], "j_9") ||
		!strings.Contains(fs.list[0], "no metering row") {
		t.Fatalf("finding %q does not name the spend pairing", fs.list[0])
	}
}

// TestBoxOverdrawnFails pins the box bound at every prefix: a raw
// draw entry that takes the box below zero is a finding, whatever
// the store's own draw verb would have refused.
func TestBoxOverdrawnFails(t *testing.T) {
	path := seed(t)
	appendEntry(t, path, ledger.Entry{
		Debit: ledger.BoxMember, Credit: "alice", Groats: 100, Kind: "draw",
	})

	err := check(context.Background(), path)
	if err == nil {
		t.Fatal("an overdrawn box passed the check")
	}
	var fs *findings
	if !errors.As(err, &fs) {
		t.Fatalf("check returned %T, want *findings", err)
	}
	if len(fs.list) != 1 {
		t.Fatalf("findings %v, want exactly the box one", fs.list)
	}
	if !strings.Contains(fs.list[0], "the box holds -100") {
		t.Fatalf("finding %q does not name the box overdraft", fs.list[0])
	}
}

// TestUnopenableStoreFails pins the loudest path: a file that is
// not a store at all is a refusal, not a crash. (A path that names
// nothing is not the case — Open creates a fresh store there — so
// the fixture plants garbage bytes.)
func TestUnopenableStoreFails(t *testing.T) {
	path := t.TempDir() + "/not-a-ledger.db"
	if err := os.WriteFile(path, []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := check(context.Background(), path); err == nil {
		t.Fatal("a garbage store passed the check")
	}
}

// TestFindingsErrorRenders pins both shapes of the collected
// verdict: the quiet one reads "consistent", and a loud one counts
// itself.
func TestFindingsErrorRenders(t *testing.T) {
	quiet := &findings{}
	if got := quiet.Error(); got != "ledgercheck: consistent" {
		t.Fatalf("quiet Error = %q", got)
	}
	if quiet.err() != nil {
		t.Fatalf("quiet err = %v, want nil", quiet.err())
	}
	loud := &findings{}
	loud.add("first")
	loud.add("second")
	if loud.err() == nil {
		t.Fatal("loud err = nil, want the findings")
	}
	if got := loud.Error(); !strings.Contains(got, "2") {
		t.Fatalf("loud Error = %q, want the count", got)
	}
}

// rawInsert plants a row the store's own API would refuse, the
// fault the referee exists to catch.
func rawInsert(t *testing.T, path, sql string) {
	t.Helper()
	s, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB().Exec(sql); err != nil {
		t.Fatalf("plant %q: %v", sql, err)
	}
}

// TestUnreadableJournalFails pins the read's own refusal: a REAL
// groats row the scan cannot take answers "does not read", not a
// crash.
func TestUnreadableJournalFails(t *testing.T) {
	path := seed(t)
	appendEntry(t, path, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 5, Kind: "gift",
	})
	rawInsert(t, path,
		"INSERT INTO journal (ts, debit, credit, groats, kind) "+
			"VALUES ('2026-06-07', 'alice', 'bob', 5.5, 'gift')")
	err := check(context.Background(), path)
	if err == nil {
		t.Fatal("an unreadable journal passed the check")
	}
	if !strings.Contains(err.Error(), "journal does not read") {
		t.Fatalf("refusal %q does not name the journal read", err)
	}
}

// TestUnreadableMeteredRowFails pins the pairing's error side: a
// spend whose metering row exists but cannot read is a finding,
// the same sentence as the absent row.
func TestUnreadableMeteredRowFails(t *testing.T) {
	path := seed(t)
	appendEntry(t, path, ledger.Entry{
		Debit: "alice", Credit: "alice", Groats: 1, Kind: "spend", Job: "j_c",
	})
	rawInsert(t, path,
		"INSERT INTO metered_jobs (job, member, node, model, prompt, "+
			"output, node_prompt, node_output, node_cached, created, "+
			"sharpened, token) "+
			"VALUES ('j_c', 'alice', 'n_1', 'm', 'NaN', 1, NULL, NULL, "+
			"NULL, 'x', 0, '')")
	err := check(context.Background(), path)
	if err == nil {
		t.Fatal("an unreadable metered row passed the check")
	}
	var fs *findings
	if !errors.As(err, &fs) {
		t.Fatalf("check returned %T, want *findings", err)
	}
	if len(fs.list) != 1 || !strings.Contains(fs.list[0], "no metering row") {
		t.Fatalf("findings %v, want the spend-pairing one", fs.list)
	}
}

// TestOverflowingBalanceFails pins the projection's error side:
// entries the fold sums without trouble, but whose SQL sum crosses
// the integer ceiling, are a finding on the member's Balance read.
func TestOverflowingBalanceFails(t *testing.T) {
	path := seed(t)
	for i := 0; i < 2; i++ {
		appendEntry(t, path, ledger.Entry{
			Debit: "alice", Credit: "bob", Groats: 6_000_000_000_000_000_000,
			Kind: "gift",
		})
	}
	err := check(context.Background(), path)
	if err == nil {
		t.Fatal("an overflowing balance passed the check")
	}
	var fs *findings
	if !errors.As(err, &fs) {
		t.Fatalf("check returned %T, want *findings", err)
	}
	found := false
	for _, f := range fs.list {
		if strings.Contains(f, "Balance") {
			found = true
		}
	}
	if !found {
		t.Fatalf("findings %v, want the Balance read's overflow", fs.list)
	}
}

// TestVoidedBurnFoldsOnce pins the void rule: a burned entry's
// credit leg never lands, and the burned total counts it — the
// quiet path, with the burn in the summary.
func TestVoidedBurnFoldsOnce(t *testing.T) {
	path := seed(t)
	appendEntry(t, path, ledger.Entry{
		Debit: "alice", Credit: "alice", Groats: 5, Kind: "spend",
		Job: "j_v", Voided: true,
	})
	s, err := ledger.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InsertMetered(context.Background(), ledger.Metered{
		Job: "j_v", Member: "alice", Node: "n_1", Model: "mock-8b-q4",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := check(context.Background(), path); err != nil {
		t.Fatalf("a voided burn failed the check: %v", err)
	}
}
