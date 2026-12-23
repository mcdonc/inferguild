package ledger_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// openStore opens a fresh store in a temp dir and closes it when the
// test ends.
func openStore(t *testing.T) *ledger.Store {
	t.Helper()
	s, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// storePath names a ledger file the test opens and reopens itself.
func storePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "ledger.db")
}

// TestMembersPersistAcrossReopen pins the store's first duty: the
// file is the ledger. A member seeded once is there on reopen, and
// EnsureMember is idempotent — the relay's per-request "dev" naming
// must not grow duplicate rows.
func TestMembersPersistAcrossReopen(t *testing.T) {
	path := storePath(t)
	s, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := s.EnsureMember("dev"); err != nil {
			t.Fatalf("EnsureMember #%d: %v", i, err)
		}
	}
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	names, err := s2.Members()
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	// Creation order, not name order: dev was seeded first.
	if fmt.Sprint(names) != "[dev alice]" {
		t.Fatalf("Members after reopen = %v; want [dev alice]", names)
	}
}

// TestFloors pins the floor rules of issue #32: a floor is negative
// or zero, it lives on a member that exists, it can change (the assembly
// moves it), and absence is a distinct fact the caller resolves
// against its own default.
func TestFloors(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"dev", "alice"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if err := s.SetFloor("alice", -5); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	g, ok, err := s.Floor("alice")
	if err != nil || !ok || g != -5 {
		t.Fatalf("Floor(alice) = %d, %v, %v; want -5, true, nil", g, ok, err)
	}
	// No floor row for dev: the caller applies the config default.
	if g, ok, err := s.Floor("dev"); err != nil || ok || g != 0 {
		t.Fatalf("Floor(dev) = %d, %v, %v; want 0, false, nil", g, ok, err)
	}
	// The assembly moves a floor.
	if err := s.SetFloor("alice", -10); err != nil {
		t.Fatalf("SetFloor again: %v", err)
	}
	if g, _, _ := s.Floor("alice"); g != -10 {
		t.Fatalf("Floor after move = %d; want -10", g)
	}
	// A floor above zero is a minimum balance, not a limit.
	if err := s.SetFloor("alice", 1); err == nil {
		t.Fatal("SetFloor(+1) succeeded; a floor is negative or zero")
	}
	// A floor on a ghost member is an operator typo, not a row.
	if err := s.SetFloor("ghost", -5); err == nil {
		t.Fatal("SetFloor on an unknown member succeeded")
	}
}

// TestFlagFloorExhausted pins #261's flag: the gate routes a member's
// exhaustion to the assembly as a member event, deduped per streak so
// a stuck member does not write one row per request. The flag ensures
// the member first — the gate can reject a first-timer the members
// table does not know yet, and the event's foreign key would otherwise
// refuse the row.
func TestFlagFloorExhausted(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}

	// The flag lands as a member event carrying its detail.
	if err := s.FlagFloorExhausted(
		"alice", "balance -2100, floor -2000",
	); err != nil {
		t.Fatalf("FlagFloorExhausted: %v", err)
	}
	events, err := s.Events("alice")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(events) != 1 || events[0].Kind != ledger.EventFloorExhausted ||
		events[0].Detail != "balance -2100, floor -2000" {
		t.Fatalf("events = %+v; want one floor_exhausted with the detail", events)
	}

	// Deduped per streak: a second reject with nothing else in between
	// writes no second row.
	if err := s.FlagFloorExhausted(
		"alice", "balance -2200, floor -2000",
	); err != nil {
		t.Fatalf("FlagFloorExhausted again: %v", err)
	}
	if events, _ := s.Events("alice"); len(events) != 1 {
		t.Fatalf("events after a second flag = %d; want 1 (deduped)", len(events))
	}

	// A first-timer the members table does not know is ensured by the
	// flag, not refused by the foreign key.
	if err := s.FlagFloorExhausted(
		"newbie", "balance 0, floor -2000",
	); err != nil {
		t.Fatalf("FlagFloorExhausted on an unknown member: %v", err)
	}
	if ev, err := s.Events("newbie"); err != nil || len(ev) != 1 {
		t.Fatalf("newbie events = %v (err %v); want the flag to land", ev, err)
	}

	// Once another event stands between, the next streak flags afresh.
	if err := s.RecordAddress("alice", "alice@example.com"); err != nil {
		t.Fatalf("RecordAddress: %v", err)
	}
	if err := s.FlagFloorExhausted(
		"alice", "balance -2300, floor -2000",
	); err != nil {
		t.Fatalf("FlagFloorExhausted after the address change: %v", err)
	}
	events, _ = s.Events("alice")
	flags := 0
	for _, e := range events {
		if e.Kind == ledger.EventFloorExhausted {
			flags++
		}
	}
	if flags != 2 {
		t.Fatalf("floor_exhausted events = %d; want 2 (re-flagged "+
			"after the address)", flags)
	}

	// An empty member is refused, not flagged.
	if err := s.FlagFloorExhausted("", "whatever"); err == nil {
		t.Fatal("FlagFloorExhausted on an empty member succeeded")
	}
}

// TestAppendBalancesAndZeroSum pins the accounting core: an entry
// moves groats from debit to credit, a same-account entry moves
// nothing (the self-dealing shape #35 posts), and the sum of all
// balances stays zero — mutual credit has no minting sink.
func TestAppendBalancesAndZeroSum(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.Append(ledger.Entry{
		Debit:  "alice",
		Credit: "bob",
		Groats: 5,
		Kind:   "spend",
		Job:    "j1",
		Node:   "n_1",
		Model:  "m1",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit:  "bob",
		Credit: "alice",
		Groats: 3,
		Kind:   "earn",
		Job:    "j2",
		Node:   "n_1",
		Model:  "m1",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	for _, tc := range []struct {
		member string
		want   int64
	}{
		{"alice", -2}, {"bob", 2},
	} {
		if got, err := s.Balance(tc.member); err != nil || got != tc.want {
			t.Fatalf(
				"Balance(%s) = %d, %v; want %d, nil",
				tc.member,
				got,
				err,
				tc.want,
			)
		}
	}
	// The self-dealing shape: both legs on one account. The entry
	// exists for audit; the balance does not move.
	if _, err := s.Append(ledger.Entry{
		Debit:  "alice",
		Credit: "alice",
		Groats: 4,
		Kind:   "spend",
		Job:    "j3",
		Node:   "n_1",
		Model:  "m1",
	}); err != nil {
		t.Fatalf("Append same-account: %v", err)
	}
	if got, _ := s.Balance("alice"); got != -2 {
		t.Fatalf("Balance(alice) after same-account entry = %d; want -2", got)
	}
	// Zero is representable — a metered job that delivered nothing
	// still posts its entry (the schema's CHECK is groats >= 0, and
	// the zero-sum keeps holding).
	if _, err := s.Append(ledger.Entry{
		Debit:  "alice",
		Credit: "bob",
		Groats: 0,
		Kind:   "spend",
		Job:    "j4",
		Node:   "n_1",
		Model:  "m1",
	}); err != nil {
		t.Fatalf("Append zero: %v", err)
	}
	for _, tc := range []struct {
		member string
		want   int64
	}{
		{"alice", -2}, {"bob", 2},
	} {
		if got, _ := s.Balance(tc.member); got != tc.want {
			t.Fatalf(
				"Balance(%s) after zero entry = %d; want %d",
				tc.member,
				got,
				tc.want,
			)
		}
	}
	zeroSum(t, s)
}

// zeroSum asserts the invariant over every member the store knows.
func zeroSum(t *testing.T, s *ledger.Store) {
	t.Helper()
	names, err := s.Members()
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	var sum int64
	for _, m := range names {
		bal, err := s.Balance(m)
		if err != nil {
			t.Fatalf("Balance(%s): %v", m, err)
		}
		sum += bal
	}
	if sum != 0 {
		t.Fatalf("sum of balances = %d; want 0 (no minting sink)", sum)
	}
}

// TestAppendRefusesMalformedEntries pins the validation in front of
// the database's own: missing members, a missing kind, and a
// negative amount never reach SQL.
func TestAppendRefusesMalformedEntries(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	for name, e := range map[string]ledger.Entry{
		"empty debit":  {Debit: "", Credit: "alice", Groats: 1, Kind: "spend"},
		"empty credit": {Debit: "alice", Credit: "", Groats: 1, Kind: "spend"},
		"empty kind":   {Debit: "alice", Credit: "alice", Groats: 1, Kind: ""},
		"negative":     {Debit: "alice", Credit: "alice", Groats: -1, Kind: "spend"},
		"ghost member": {Debit: "alice", Credit: "ghost", Groats: 1, Kind: "spend"},
	} {
		if _, err := s.Append(e); err == nil {
			t.Errorf("Append accepted a %s entry", name)
		}
	}
}

// TestAppendRefusesSecondEntryForJob pins the journal's per-job
// idempotency (#34): the relay's terminal funnel is single-shot per
// job, and a double-post must refuse — the entry is the billing
// record, and a second one for the same job would double-bill.
// Entries without a job are exempt: the index is partial, and
// manual adjustments carry no job.
func TestAppendRefusesSecondEntryForJob(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.Append(ledger.Entry{
		Debit:  "alice",
		Credit: "bob",
		Groats: 1,
		Kind:   "spend",
		Job:    "j1",
	}); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit:  "alice",
		Credit: "bob",
		Groats: 1,
		Kind:   "spend",
		Job:    "j1",
	}); err == nil {
		t.Fatal("second append for the same job: want refusal, got nil")
	}
	if _, err := s.Append(
		ledger.Entry{Debit: "alice", Credit: "bob", Groats: 1, Kind: "void"},
	); err != nil {
		t.Fatalf("jobless append: %v", err)
	}
}

// TestVoidedEntryBurnsCredit pins #36's accounting: a voided
// entry moves the debit leg and not the credit leg — the member
// pays, the counterparty earns nothing, and the replayed balances
// sum dips below zero by exactly the voided groats. The burn is
// honest: no minting sink absorbs it (DESIGN's "All balances sum
// to ≈ 0" — the ≈ is the voided credit).
func TestVoidedEntryBurnsCredit(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.Append(
		ledger.Entry{Debit: "alice", Credit: "bob", Groats: 5, Kind: "spend"},
	); err != nil {
		t.Fatalf("honest append: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit:  "alice",
		Credit: "bob",
		Groats: 3,
		Kind:   "spend",
		Voided: true,
	}); err != nil {
		t.Fatalf("voided append: %v", err)
	}
	if got, err := s.Balance("alice"); err != nil || got != -8 {
		t.Fatalf(
			"Balance(alice) = %d, %v; want −8 — both debit legs stand",
			got,
			err,
		)
	}
	if got, err := s.Balance("bob"); err != nil || got != 5 {
		t.Fatalf(
			"Balance(bob) = %d, %v; want 5 — the voided credit earned nothing",
			got,
			err,
		)
	}
	bals, err := s.ReplayBalances()
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	var sum int64
	for _, v := range bals {
		sum += v
	}
	if sum != -3 {
		t.Fatalf(
			"replay sums to %d, want −3 — the burn dips the supply by the voided groats",
			sum,
		)
	}
	es, err := s.Entries()
	if err != nil || len(es) != 2 {
		t.Fatalf("Entries = %v (err %v), want two", es, err)
	}
	if es[0].Voided || !es[1].Voided {
		t.Fatalf(
			"voided flags = %v, %v; want false then true",
			es[0].Voided,
			es[1].Voided,
		)
	}
}

// TestRandomizedProjectionEqualsReplay is issue #32's headline pin:
// after a randomized entry sequence, the SQL projection (Balance)
// and the from-scratch replay agree to the groat — and the replay
// still agrees after a close/reopen, which is the
// storage-engine-swappable-by-replay property itself.
func TestRandomizedProjectionEqualsReplay(t *testing.T) {
	path := storePath(t)
	s, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	members := []string{"alice", "bob", "carol", "dave"}
	for _, m := range members {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	rng := rand.New(rand.NewPCG(32, 32))
	const n = 500
	var burned int64
	for i := 0; i < n; i++ {
		e := ledger.Entry{
			Debit:  members[rng.IntN(len(members))],
			Credit: members[rng.IntN(len(members))],
			Groats: int64(rng.IntN(1000)),
			Kind:   "spend",
			Job:    fmt.Sprintf("job-%d", i),
			Node:   "n_1",
			Model:  "m1",
			// A quarter of the entries carry #36's voided credit:
			// the projection-vs-replay equivalence must hold under
			// burns, and the sum must dip by exactly the burned
			// groats.
			Voided: rng.IntN(4) == 0,
		}
		if e.Voided {
			burned += e.Groats
		}
		if _, err := s.Append(e); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	replay, err := s.ReplayBalances()
	if err != nil {
		t.Fatalf("ReplayBalances: %v", err)
	}
	var sum int64
	for _, m := range members {
		bal, err := s.Balance(m)
		if err != nil {
			t.Fatalf("Balance(%s): %v", m, err)
		}
		if bal != replay[m] {
			t.Fatalf(
				"projection disagrees with replay: %s: %d vs %d",
				m,
				bal,
				replay[m],
			)
		}
		sum += bal
	}
	if sum != -burned {
		t.Fatalf(
			"sum of balances = %d; want −%d — the voided credits, burned",
			sum,
			burned,
		)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	replay2, err := s2.ReplayBalances()
	if err != nil {
		t.Fatalf("ReplayBalances after reopen: %v", err)
	}
	if !maps.Equal(replay, replay2) {
		t.Fatalf("replay after reopen differs: %v vs %v", replay, replay2)
	}
}

// TestOpenRefusesDSNMetacharacters pins the path guard: the path is
// interpolated into a file: DSN, and '?', '#', or '%' would
// silently address the wrong file — a wrong ledger, not an error.
func TestOpenRefusesDSNMetacharacters(t *testing.T) {
	for _, name := range []string{"wei?rd.db", "ha#sh.db", "pct%2F.db"} {
		if _, err := ledger.Open(filepath.Join(t.TempDir(), name)); err == nil {
			t.Errorf(
				"Open accepted %q; want a refusal — DSN metacharacters must not pass "+
					"silently",
				name,
			)
		}
	}
}

// TestMeteredRows pins the audit pairing of PROTOCOL.md §6: the
// gateway's count and the node's report share one row, the node's
// report may be absent (nil, not zero), a job gets exactly one row,
// and an unknown job reads back as absent rather than an error.
func TestMeteredRows(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	reported := int64(9001)
	if err := s.InsertMetered(ledger.Metered{
		Job: "job-1", Member: "dev", Node: "n_1", Model: "m1",
		Prompt: 10, Output: 20, NodePrompt: &reported,
	}); err != nil {
		t.Fatalf("InsertMetered: %v", err)
	}
	got, err := s.Metered("job-1")
	if err != nil || got == nil {
		t.Fatalf("Metered(job-1) = %v, %v; want a row", got, err)
	}
	if got.Prompt != 10 || got.Output != 20 || got.NodePrompt == nil ||
		*got.NodePrompt != 9001 ||
		got.NodeOutput != nil {
		t.Fatalf(
			"Metered(job-1) = %+v; want the counts as written (node output absent)",
			got,
		)
	}
	// A job with no report keeps nil, not a zero.
	if err := s.InsertMetered(ledger.Metered{
		Job:    "job-2",
		Member: "dev",
		Node:   "n_1",
		Model:  "m1",
		Prompt: 1,
		Output: 2,
	}); err != nil {
		t.Fatalf("InsertMetered: %v", err)
	}
	got, err = s.Metered("job-2")
	if err != nil || got == nil || got.NodePrompt != nil ||
		got.NodeOutput != nil {
		t.Fatalf("Metered(job-2) = %+v, %v; want nil node counts", got, err)
	}
	// One row per job: the terminal paths must not double-post.
	if err := s.InsertMetered(
		ledger.Metered{Job: "job-2", Member: "dev", Node: "n_1", Model: "m1"},
	); err == nil {
		t.Fatal("InsertMetered accepted a second row for job-2")
	}
	// An unknown job is absent, not an error.
	if got, err := s.Metered("job-404"); err != nil || got != nil {
		t.Fatalf("Metered(job-404) = %v, %v; want nil, nil", got, err)
	}
	// Malformed rows never reach SQL.
	for name, m := range map[string]ledger.Metered{
		"empty job":    {Member: "dev", Node: "n", Model: "m"},
		"ghost member": {Job: "job-3", Member: "ghost", Node: "n", Model: "m"},
		"negative": {Job: "job-4", Member: "dev", Node: "n", Model: "m",
			Prompt: -1},
	} {
		if err := s.InsertMetered(m); err == nil {
			t.Errorf("InsertMetered accepted a %s row", name)
		}
	}
}

// TestEarningsMatchesJournal pins the account surface's earnings
// number (#55): every non-voided credit leg the member holds,
// summed — a projection over the journal alone, agreeing with what
// a replay of the credit legs adds up to. A voided credit earns
// nothing (the burn), and a member with no entries has earned 0.
func TestEarningsMatchesJournal(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	appends := []ledger.Entry{
		{Debit: "alice", Credit: "bob", Groats: 5, Kind: "spend"},
		{Debit: "alice", Credit: "bob", Groats: 3, Kind: "spend", Voided: true},
		{Debit: "bob", Credit: "alice", Groats: 2, Kind: "spend"},
		{Debit: "dev", Credit: "bob", Groats: 4, Kind: "spend"},
		// A self-dealt job: the entry exists for audit, the balance
		// nets to nothing, and the credit leg still counts as earned.
		{Debit: "bob", Credit: "bob", Groats: 6, Kind: "spend"},
	}
	for i, e := range appends {
		if _, err := s.Append(e); err != nil {
			t.Fatalf("append #%d: %v", i, err)
		}
	}
	// The replay is the definition; Earnings must agree with it.
	replay, err := s.ReplayBalances()
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	es, err := s.Entries()
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	earned := make(map[string]int64)
	for _, e := range es {
		if !e.Voided {
			earned[e.Credit] += e.Groats
		}
	}
	for _, m := range []string{"alice", "bob", "dev"} {
		got, err := s.Earnings(m)
		if err != nil {
			t.Fatalf("Earnings(%s): %v", m, err)
		}
		if got != earned[m] {
			t.Errorf(
				"Earnings(%s) = %d, want %d — the credit legs the replay counts",
				m,
				got,
				earned[m],
			)
		}
		if bal, err := s.Balance(m); err != nil || bal != replay[m] {
			t.Errorf(
				"Balance(%s) = %d, %v; replay says %d",
				m,
				bal,
				err,
				replay[m],
			)
		}
	}
	// bob's numbers, stated: 5 + 4 + 6 earned (the voided 3 earns
	// nothing), balance 5 + 4 + 6 − 2 = 13.
	if got, _ := s.Earnings("bob"); got != 15 {
		t.Errorf("Earnings(bob) = %d, want 15", got)
	}
	// The balance nets the self-dealt entry to nothing and pays the
	// debit leg: 5 + 4 − 2 = 7.
	if got, _ := s.Balance("bob"); got != 7 {
		t.Errorf("Balance(bob) = %d, want 7", got)
	}
	// No member, no numbers: an empty name is refused, not zero.
	if _, err := s.Earnings(""); err == nil {
		t.Error("Earnings(\"\") = nil error, want a refusal")
	}
}

// TestMaxJobNum pins the relay's restart-seed source (#214): the
// largest job-id number the store carries, taken as a numeric max
// across metered_jobs and journal together, so a relay seeded above
// it never re-mints a job id a previous process already recorded.
func TestMaxJobNum(t *testing.T) {
	s := openStore(t)
	if got, err := s.MaxJobNum(); err != nil || got != 0 {
		t.Fatalf("MaxJobNum() = %d, %v on an empty store; want 0, nil",
			got, err)
	}
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	mustMetered := func(job string) {
		t.Helper()
		if err := s.InsertMetered(ledger.Metered{
			Job: job, Member: "dev", Node: "n_x", Model: "m-q4",
			Prompt: 1, Output: 0,
		}); err != nil {
			t.Fatalf("InsertMetered(%s): %v", job, err)
		}
	}
	mustMetered("j_3")
	mustMetered("j_11") // lexicographic order would rank 11 under 3
	if got, err := s.MaxJobNum(); err != nil || got != 11 {
		t.Fatalf("MaxJobNum() = %d, %v; want 11 — the numeric max, "+
			"not the lexicographic one", got, err)
	}
	// A journal entry carrying a larger number lifts the seed: the
	// max reads both tables, so a job id that only ever reached the
	// journal still counts.
	if _, err := s.Append(ledger.Entry{
		Debit: "dev", Credit: "dev", Groats: 1, Kind: "spend", Job: "j_27",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if got, err := s.MaxJobNum(); err != nil || got != 27 {
		t.Fatalf("MaxJobNum() = %d, %v; want 27 — the journal counts too",
			got, err)
	}
}
