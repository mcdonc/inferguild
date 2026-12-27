package ledger_test

import (
	"context"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestLeaderboardRanksGroatsReleased(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "carol", "dave", "dev")

	now := time.Now().UTC()
	earn(t, s, "alice", 400)
	day := ledger.SweepDay(now, 24*time.Hour)
	if _, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 10000, KeepBack: 0,
		Now: now,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	earn(t, s, "bob", 300)
	earn(t, s, "carol", 200)
	earn(t, s, "dave", 100)

	if _, err := s.Gift(ctx, "bob", "carol", 100, "thanks", -100); err != nil {
		t.Fatalf("gift bob→carol: %v", err)
	}
	if _, err := s.Gift(ctx, "carol", "bob", 40, "back", -100); err != nil {
		t.Fatalf("gift carol→bob: %v", err)
	}
	if _, err := s.Gift(
		ctx,
		"bob",
		ledger.BoxMember,
		50,
		"box",
		-100,
	); err != nil {
		t.Fatalf("gift bob→box: %v", err)
	}
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "dave", Credit: "alice", Groats: 100, Kind: "spend",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}

	rows, err := s.Leaderboard(ctx, ledger.LeaderboardWindow, time.Now().UTC())
	if err != nil {
		t.Fatalf("Leaderboard: %v", err)
	}
	want := []ledger.LeaderboardRow{
		{Member: "alice", Released: 400},
		{Member: "bob", Released: 110},
		{Member: "dave", Released: 0},
		{Member: "dev", Released: 0},
		{Member: "carol", Released: -60},
	}
	if len(rows) != len(want) {
		t.Fatalf("board has %d rows, want %d: %+v", len(rows), len(want), rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, rows[i], want[i])
		}
	}
}

func TestLeaderboardWindowFadesOldCirculation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "dev")
	earn(t, s, "alice", 200)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 10000, KeepBack: 0,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	before, err := s.Leaderboard(ctx,
		ledger.LeaderboardWindow, sweepNow.Add(-time.Hour))
	if err != nil {
		t.Fatalf("Leaderboard before: %v", err)
	}
	for _, r := range before {
		if r.Released != 0 {
			t.Errorf("%s released %d before the sweep, want 0", r.Member, r.Released)
		}
	}
	atEdge, err := s.Leaderboard(ctx,
		ledger.LeaderboardWindow, sweepNow.Add(ledger.LeaderboardWindow))
	if err != nil {
		t.Fatalf("Leaderboard at the edge: %v", err)
	}
	for _, r := range atEdge {
		if r.Member == "alice" && r.Released != 200 {
			t.Errorf("alice released %d at the window's edge, want 200", r.Released)
		}
	}
	past, err := s.Leaderboard(ctx, ledger.LeaderboardWindow,
		sweepNow.Add(ledger.LeaderboardWindow).Add(time.Hour))
	if err != nil {
		t.Fatalf("Leaderboard past: %v", err)
	}
	if len(past) != 3 {
		t.Fatalf("board has %d rows, want 3: %+v", len(past), past)
	}
	for _, r := range past {
		if r.Released != 0 {
			t.Errorf("%s released %d past the window, want 0", r.Member, r.Released)
		}
	}
}

func TestLeaderboardExcludesVoidedReleases(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "dev")
	earn(t, s, "alice", 100)

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: ledger.BoxMember, Groats: 100,
		Kind: "sweep", Voided: true,
	}); err != nil {
		t.Fatalf("append voided sweep: %v", err)
	}
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "bob", Credit: ledger.BoxMember, Groats: 30, Kind: "sweep",
	}); err != nil {
		t.Fatalf("append sweep: %v", err)
	}
	rows, err := s.Leaderboard(ctx, ledger.LeaderboardWindow, time.Now().UTC())
	if err != nil {
		t.Fatalf("Leaderboard: %v", err)
	}
	want := []ledger.LeaderboardRow{
		{Member: "bob", Released: 30},
		{Member: "alice", Released: 0},
		{Member: "dev", Released: 0},
	}
	if len(rows) != len(want) {
		t.Fatalf("board has %d rows, want %d: %+v", len(rows), len(want), rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, rows[i], want[i])
		}
	}
}

func TestLeaderboardZeroSum(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "carol", "dev")
	earn(t, s, "alice", 400)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 10000, KeepBack: 0,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	earn(t, s, "bob", 300)
	earn(t, s, "carol", 200)
	if _, err := s.Gift(ctx, "bob", "carol", 100, "thanks", -100); err != nil {
		t.Fatalf("gift bob→carol: %v", err)
	}
	if _, err := s.Gift(ctx, "carol", "bob", 40, "back", -100); err != nil {
		t.Fatalf("gift carol→bob: %v", err)
	}
	if _, err := s.Gift(
		ctx,
		"bob",
		ledger.BoxMember,
		50,
		"box",
		-100,
	); err != nil {
		t.Fatalf("gift bob→box: %v", err)
	}
	replay, err := s.ReplayBalances(ctx)
	if err != nil {
		t.Fatalf("ReplayBalances: %v", err)
	}
	var sum int64
	for _, bal := range replay {
		sum += bal
	}
	if sum != 0 {
		t.Errorf("balances sum to %d after the board's acts, want 0", sum)
	}
}
