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
