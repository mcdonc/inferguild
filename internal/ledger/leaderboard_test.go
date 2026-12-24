package ledger_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestLeaderboardRanksGroatsReleased pins #267's core: the board
// ranks members by groats released over the window — sweeps and
// gifts out count, gifts in subtract, spends and earns do not, and
// voided entries never count. The common box is a member row but
// not a member: it is never ranked.
func TestLeaderboardRanksGroatsReleased(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "carol", "dave", "dev")
	// Only alice holds a surplus at sweep time, so the sweep
	// releases hers alone: SliceBP 10000 is the full slice,
	// KeepBack 0, and dry members write no entries. The sweep and
	// the gifts stamp the real clock, and the board reads the real
	// clock, so every act sits inside the window.
	now := time.Now().UTC()
	earn(t, s, "alice", 400)
	day := ledger.SweepDay(now, 24*time.Hour)
	if _, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 10000, KeepBack: 0,
		Now: now,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	// The others earn after the sweep, so their funds are gifts
	// and spends, not swept surplus.
	earn(t, s, "bob", 300)
	earn(t, s, "carol", 200)
	earn(t, s, "dave", 100)

	// Bob gifts carol 100 and the box 50, and receives carol's 40
	// back: 100 + 50 − 40 = 110 released. Carol nets 40 given −
	// 100 received = −60. A spend is not a release: dave buys
	// inference and stays at 0.
	if _, err := s.Gift("bob", "carol", 100, "thanks", -100); err != nil {
		t.Fatalf("gift bob→carol: %v", err)
	}
	if _, err := s.Gift("carol", "bob", 40, "back", -100); err != nil {
		t.Fatalf("gift carol→bob: %v", err)
	}
	if _, err := s.Gift("bob", ledger.BoxMember, 50, "box", -100); err != nil {
		t.Fatalf("gift bob→box: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit: "dave", Credit: "alice", Groats: 100, Kind: "spend",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}

	rows, err := s.Leaderboard(ledger.LeaderboardWindow, time.Now().UTC())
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

// TestLeaderboardWindowFadesOldCirculation pins the rolling window:
// releases older than the window stop counting, so standing is
// re-earned. The sweep's Now is fixed at sweepNow; the board is
// read a window after that moment, so the sweep falls out and a
// member whose only release was the sweep falls to zero.
func TestLeaderboardWindowFadesOldCirculation(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "dev")
	earn(t, s, "alice", 200)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 10000, KeepBack: 0,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	// The sweep entry is stamped sweepNow, so the read clocks
	// below pin the window's three edges: before the sweep (an
	// entry in the read clock's future counts nowhere), exactly
	// window later (the start is inclusive, so it still counts),
	// and past that (it fades).
	before, err := s.Leaderboard(
		ledger.LeaderboardWindow, sweepNow.Add(-time.Hour))
	if err != nil {
		t.Fatalf("Leaderboard before: %v", err)
	}
	for _, r := range before {
		if r.Released != 0 {
			t.Errorf("%s released %d before the sweep, want 0", r.Member, r.Released)
		}
	}
	atEdge, err := s.Leaderboard(
		ledger.LeaderboardWindow, sweepNow.Add(ledger.LeaderboardWindow))
	if err != nil {
		t.Fatalf("Leaderboard at the edge: %v", err)
	}
	for _, r := range atEdge {
		if r.Member == "alice" && r.Released != 200 {
			t.Errorf("alice released %d at the window's edge, want 200", r.Released)
		}
	}
	past, err := s.Leaderboard(ledger.LeaderboardWindow,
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

// TestLeaderboardExcludesVoidedReleases pins the void discipline: a
// voided sweep entry never counts as released, because a voided
// credit leg earned nobody anything (#36).
func TestLeaderboardExcludesVoidedReleases(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "dev")
	earn(t, s, "alice", 100)
	// A sweep-shaped entry the assembly voided: the debit stands,
	// the credit leg (the box's) earned nothing, and the release
	// counts nowhere.
	if _, err := s.Append(ledger.Entry{
		Debit: "alice", Credit: ledger.BoxMember, Groats: 100,
		Kind: "sweep", Voided: true,
	}); err != nil {
		t.Fatalf("append voided sweep: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit: "bob", Credit: ledger.BoxMember, Groats: 30, Kind: "sweep",
	}); err != nil {
		t.Fatalf("append sweep: %v", err)
	}
	rows, err := s.Leaderboard(ledger.LeaderboardWindow, time.Now().UTC())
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

// TestLeaderboardZeroSum pins the double-entry invariant the board
// rides on: the board's acts — earns, a sweep, gifts — leave every
// balance summing to zero. The board itself moves nothing; this
// holds the store honest for the projection the board reads.
func TestLeaderboardZeroSum(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "alice", "bob", "carol", "dev")
	earn(t, s, "alice", 400)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 10000, KeepBack: 0,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	// Bob and carol earn after the sweep, so the sweep takes only
	// alice's surplus and the gifts below are funded.
	earn(t, s, "bob", 300)
	earn(t, s, "carol", 200)
	if _, err := s.Gift("bob", "carol", 100, "thanks", -100); err != nil {
		t.Fatalf("gift bob→carol: %v", err)
	}
	if _, err := s.Gift("carol", "bob", 40, "back", -100); err != nil {
		t.Fatalf("gift carol→bob: %v", err)
	}
	if _, err := s.Gift("bob", ledger.BoxMember, 50, "box", -100); err != nil {
		t.Fatalf("gift bob→box: %v", err)
	}
	replay, err := s.ReplayBalances()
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
