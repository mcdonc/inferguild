package ledger_test

// The ledger's economics invariants, property-style (#362): random
// sequences of the money verbs — gift, draw, sweep, reversal, spend
// seeds, absence noise — checked after every step against a naive
// reference model. The model is deliberately dumb: maps and
// if-statements, no SQL, no windows, no triggers. Whatever the store
// does, the model predicts it independently; a disagreement names
// the store, not the test.
//
// The invariants, checked after every operation:
//
//   - Conservation: the balances sum to zero exactly. Draws, gifts,
//     sweeps, and reversals move groats between accounts; nothing
//     mints or burns. (Voided spend seeds burn their credit leg and
//     dip the sum below zero by exactly the burned amount — the
//     store's replay and the model must agree on that number too.)
//   - Projection: every member's Balance, and the whole
//     ReplayBalances map, equal the model.
//   - The box never goes negative: the draw's depth check holds
//     under every sequence.
//   - The draw cap: the store's success or refusal matches the
//     model's prediction, so the window the store sums is the cycle
//     the model buckets, and a cycle's draws never exceed the cap.
//   - The sweep: each interval bucket sweeps at most once, takes
//     only the slice of the surplus above the keep-back, and moves
//     the total it reports.
//   - Earnings: the projection counts spend and earn credits less
//     reversal refunds — never gifts, draws, or sweeps.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// invMembers is the run's member pool. "sponsor" is the earn
// entries' debit leg, never a draw or gift actor, so it starts deep
// in debt and stays there — the pool's members carry the balances
// the verbs move.
var invMembers = []string{"alice", "bob", "carol", "dave", "dev"}

// refModel is the naive reference: every verb's rules restated as
// plain arithmetic on maps. The zero value is a store that just
// opened: the box exists, flagged system, holding nothing.
type refModel struct {
	members      []string        // creation order, the box first
	sys          map[string]bool // system members
	floors       map[string]int64
	caps         map[string]int64
	optOut       map[string]bool
	bals         map[string]int64
	earn         map[string]int64 // spend/earn credits less refunds
	swept        map[string]bool  // interval buckets swept
	sweepTot     map[string]int64 // bucket → groats the sweep moved
	drawn        map[string]int64 // member|cycle → groats drawn
	refusedCycle map[string]bool  // member|cycle → refusal recorded
	refused      map[string]int64 // member → cycles with a refusal
	jobs         map[string]refJob
	reversed     map[string]bool
	burned       int64 // voided spend seeds' credit legs
}

type refJob struct {
	debit, credit string
	groats        int64
	voided        bool
}

func newRefModel() *refModel {
	return &refModel{
		members:      []string{ledger.BoxMember},
		sys:          map[string]bool{ledger.BoxMember: true},
		floors:       map[string]int64{},
		caps:         map[string]int64{},
		optOut:       map[string]bool{},
		bals:         map[string]int64{ledger.BoxMember: 0},
		earn:         map[string]int64{},
		swept:        map[string]bool{},
		sweepTot:     map[string]int64{},
		drawn:        map[string]int64{},
		refusedCycle: map[string]bool{},
		refused:      map[string]int64{},
		jobs:         map[string]refJob{},
		reversed:     map[string]bool{},
	}
}

func (m *refModel) memberExists(name string) bool {
	return slices.Contains(m.members, name)
}

func (m *refModel) capOf(member string, capDefault int64) int64 {
	if c, ok := m.caps[member]; ok {
		return c
	}
	return capDefault
}

// predictGift restates Gift's rules: both members exist, the giver
// is not the box, and the giver's balance clears the floor — the
// member's row when one stands, the caller's default when not.
func (m *refModel) predictGift(
	from, to string, groats int64, floorDefault int64,
) bool {
	if !m.memberExists(from) || !m.memberExists(to) || from == to {
		return false
	}
	if m.sys[from] {
		return false
	}
	floor := floorDefault
	if f, ok := m.floors[from]; ok {
		floor = f
	}
	return m.bals[from] >= floor+groats
}

func (m *refModel) applyGift(from, to string, groats int64) {
	m.bals[from] -= groats
	m.bals[to] += groats
}

// predictDraw restates Draw's rules: the member exists and is not
// the box, the cap binds first, then the box's depth. The cycle is
// the interval bucket.
func (m *refModel) predictDraw(
	member string, amount int64, cycle string, capDefault int64,
) bool {
	if !m.memberExists(member) || m.sys[member] {
		return false
	}
	cap := m.capOf(member, capDefault)
	drawn := m.drawn[member+"|"+cycle]
	if cap <= 0 || cap-drawn < amount {
		return false
	}
	return m.bals[ledger.BoxMember] >= amount
}

func (m *refModel) applyDraw(member string, amount int64, cycle string) {
	m.bals[ledger.BoxMember] -= amount
	m.bals[member] += amount
	m.drawn[member+"|"+cycle] += amount
}

// applySweep restates Sweep's plan: every non-system, non-opted-out
// member with a surplus above the keep-back gives up the slice,
// floored to whole groats; a member whose slice floors to zero gives
// nothing.
func (m *refModel) applySweep(day string, sliceBP, keepBack int64) {
	for _, name := range m.members {
		if m.sys[name] || m.optOut[name] {
			continue
		}
		surplus := m.bals[name] - keepBack
		if surplus <= 0 {
			continue
		}
		swept := surplus * sliceBP / 10000
		if swept <= 0 {
			continue
		}
		m.bals[name] -= swept
		m.bals[ledger.BoxMember] += swept
		m.sweepTot[day] += swept
	}
	m.swept[day] = true
}

// TestLedgerInvariantsAgainstReference drives random verb sequences
// against the store with the model beside them. Deterministic seeds:
// a failure reproduces exactly.
func TestLedgerInvariantsAgainstReference(t *testing.T) {
	for _, seed := range [][2]uint64{{7, 1}, {11, 2}, {23, 3}, {41, 5}} {
		t.Run(fmt.Sprintf("pcg_%d_%d", seed[0], seed[1]), func(t *testing.T) {
			runInvariantSequence(t, rand.New(rand.NewPCG(seed[0], seed[1])))
		})
	}
}

func runInvariantSequence(t *testing.T, rng *rand.Rand) {
	ctx := context.Background()
	t.Helper()
	s := openStore(t)
	model := newRefModel()
	for _, name := range invMembers {
		if err := s.EnsureMember(ctx, name); err != nil {
			t.Fatalf("EnsureMember(%s): %v", name, err)
		}
		model.members = append(model.members, name)
	}
	if err := s.EnsureMember(ctx, "sponsor"); err != nil {
		t.Fatalf("EnsureMember(sponsor): %v", err)
	}
	model.members = append(model.members, "sponsor")
	// Seed balances the way the relay's tests do: earn entries with
	// the sponsor as the debit leg. The box starts fed, so draws can
	// fund and the sweep has a receiver with depth. Earn credits are
	// earnings — the one credited kind that is neither serving nor
	// giving — so they feed the model's earn map too.
	seedEarn := func(credit string, groats int64) {
		_, err := s.Append(ctx, ledger.Entry{
			Debit: "sponsor", Credit: credit, Groats: groats, Kind: "earn",
		})
		if err != nil {
			t.Fatalf("seed earn for %s: %v", credit, err)
		}
		model.bals["sponsor"] -= groats
		model.bals[credit] += groats
		model.earn[credit] += groats
	}
	seedEarn(ledger.BoxMember, 300)
	for _, name := range invMembers {
		seedEarn(name, 200)
	}

	interval := []time.Duration{
		24 * time.Hour, 12 * time.Hour, 8 * time.Hour,
	}[rng.IntN(3)]
	capDefault := []int64{0, 30, 500}[rng.IntN(3)]
	clock := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	jobSeq := 0
	usedDays := []string{}

	pickMember := func() string {
		return invMembers[rng.IntN(len(invMembers))]
	}

	for step := 0; step < 300; step++ {
		clock = clock.Add(time.Duration(rng.IntN(10)) * time.Hour)
		op := rng.IntN(100)
		switch {
		case op < 30: // gift
			from, to := pickMember(), pickMember()
			groats := int64(1 + rng.IntN(120))
			if rng.IntN(8) == 0 {
				to = ledger.BoxMember // a gift into the box
			}
			want := model.predictGift(from, to, groats, -100)
			_, err := s.Gift(ctx, from, to, groats, "", -100)
			if want && err != nil {
				t.Fatalf("step %d: gift %s → %s %d: the model allows it, "+
					"the store refuses: %v", step, from, to, groats, err)
			}
			if !want && err == nil {
				t.Fatalf("step %d: gift %s → %s %d: the store allows what "+
					"the model refuses (balance %d)", step, from, to,
					groats, model.bals[from])
			}
			if want {
				model.applyGift(from, to, groats)
			}
		case op < 55: // draw
			member := pickMember()
			amount := int64(1 + rng.IntN(80))
			cycle := cycleKey(clock, interval)
			want := model.predictDraw(member, amount, cycle, capDefault)
			_, err := s.Draw(ctx, member, amount, interval, clock, capDefault)
			if want && err != nil {
				t.Fatalf("step %d: draw %s %d: the model allows it, the "+
					"store refuses: %v", step, member, amount, err)
			}
			if !want && err == nil {
				t.Fatalf("step %d: draw %s %d: the store allows what the "+
					"model refuses (drawn this cycle %d, cap %d, box %d)",
					step, member, amount, model.drawn[member+"|"+cycle],
					model.capOf(member, capDefault),
					model.bals[ledger.BoxMember])
			}
			if want {
				model.applyDraw(member, amount, cycle)
			} else if model.memberExists(member) && !model.sys[member] {
				// A refused draw records the first refusal of its
				// cycle; later ones coalesce into it.
				key := member + "|" + cycle
				if !model.refusedCycle[key] {
					model.refusedCycle[key] = true
					model.refused[member]++
				}
			}
		case op < 63: // sweep
			day := ledger.SweepDay(clock, interval)
			if n := rng.IntN(10); n == 0 && len(usedDays) > 0 {
				day = usedDays[rng.IntN(len(usedDays))]
			} else if n == 1 {
				day = "2030-01-01T00:00:00Z"
			}
			if !slices.Contains(usedDays, day) {
				usedDays = append(usedDays, day)
			}
			sliceBP := []int64{0, 100, 1000, 5000, 10000}[rng.IntN(5)]
			keepBack := []int64{0, 5, 50}[rng.IntN(3)]
			want := !model.swept[day]
			res, err := s.Sweep(ctx, ledger.SweepOpts{
				Day: day, Interval: interval.String(),
				SliceBP: sliceBP, KeepBack: keepBack, Now: clock,
			})
			if want != (err == nil) {
				t.Fatalf("step %d: sweep %s: model allows %t, store err %v",
					step, day, want, err)
			}
			if !want && !errors.Is(err, ledger.ErrSweepLogged) {
				t.Fatalf("step %d: sweep %s refused with %v, want "+
					"ErrSweepLogged", step, day, err)
			}
			if want {
				model.applySweep(day, sliceBP, keepBack)
				if res.Total != model.sweepTot[day] {
					t.Fatalf("step %d: sweep %s total = %d, want %d",
						step, day, res.Total, model.sweepTot[day])
				}
				if res.BoxAfter != model.bals[ledger.BoxMember] {
					t.Fatalf("step %d: sweep %s box after = %d, want %d",
						step, day, res.BoxAfter, model.bals[ledger.BoxMember])
				}
			}
		case op < 78: // spend seed (the relay's terminal post)
			jobSeq++
			job := fmt.Sprintf("j_%d", jobSeq)
			debit, credit := pickMember(), pickMember()
			groats := int64(1 + rng.IntN(100))
			voided := rng.IntN(6) == 0
			if _, err := s.Append(ctx, ledger.Entry{
				Debit: debit, Credit: credit, Groats: groats,
				Kind: "spend", Job: job, Voided: voided,
			}); err != nil {
				t.Fatalf("step %d: spend seed %s: %v", step, job, err)
			}
			model.bals[debit] -= groats
			if !voided {
				model.bals[credit] += groats
				model.earn[credit] += groats
			} else {
				model.burned += groats
			}
			model.jobs[job] = refJob{
				debit: debit, credit: credit, groats: groats, voided: voided,
			}
		case op < 86: // reversal
			if len(model.jobs) == 0 {
				continue
			}
			job := fmt.Sprintf("j_%d", 1+rng.IntN(len(model.jobs)))
			j := model.jobs[job]
			want := !j.voided && !model.reversed[job]
			_, err := s.Reverse(ctx, job)
			if want != (err == nil) {
				t.Fatalf("step %d: reverse %s: model allows %t, store err "+
					"%v", step, job, want, err)
			}
			if want {
				model.bals[j.credit] -= j.groats
				model.bals[j.debit] += j.groats
				model.earn[j.credit] -= j.groats
				model.reversed[job] = true
			}
		case op < 90: // floor decision
			member := pickMember()
			groats := []int64{-200, -100, -50, -20, 0}[rng.IntN(5)]
			if err := s.SetFloor(ctx, member, groats); err != nil {
				t.Fatalf("step %d: SetFloor(%s, %d): %v",
					step, member, groats, err)
			}
			model.floors[member] = groats
		case op < 94: // draw cap decision
			member := pickMember()
			cap := []int64{0, 10, 50, 200}[rng.IntN(4)]
			if err := s.SetDrawCap(ctx, member, cap, "assembly decision"); err != nil {
				t.Fatalf("step %d: SetDrawCap(%s, %d): %v",
					step, member, cap, err)
			}
			model.caps[member] = cap
		case op < 96: // sweep opt-out decision
			member := pickMember()
			if !model.optOut[member] {
				if err := s.SetSweepOptOut(ctx, member, "assembly decision"); err != nil {
					t.Fatalf("step %d: SetSweepOptOut(%s): %v",
						step, member, err)
				}
				model.optOut[member] = true
			} else {
				if err := s.ClearSweepOptOut(ctx, member, "assembly decision"); err != nil {
					t.Fatalf("step %d: ClearSweepOptOut(%s): %v",
						step, member, err)
				}
				model.optOut[member] = false
			}
		case op < 97: // a member joins
			if !model.memberExists("erin") {
				if err := s.EnsureMember(ctx, "erin"); err != nil {
					t.Fatalf("step %d: EnsureMember(erin): %v", step, err)
				}
				model.members = append(model.members, "erin")
			}
		default: // absence noise — must not move a single groat
			node := fmt.Sprintf("n_%d", rng.IntN(3))
			if err := s.SetAbsenceSeen(ctx, node, "m1", clock); err != nil {
				t.Fatalf("step %d: SetAbsenceSeen: %v", step, err)
			}
		}
		checkInvariants(t, s, model, step)
	}
}

// checkInvariants asserts every invariant the model and the store
// must agree on, after one operation.
func checkInvariants(
	t *testing.T, s *ledger.Store, model *refModel, step int,
) {
	ctx := context.Background()
	t.Helper()
	var sum int64
	for _, b := range model.bals {
		sum += b
	}
	if sum != -model.burned {
		t.Fatalf("step %d: the model's balances sum to %d, want −%d — "+
			"the model itself is broken", step, sum, model.burned)
	}
	replay, err := s.ReplayBalances(ctx)
	if err != nil {
		t.Fatalf("step %d: ReplayBalances: %v", step, err)
	}
	var replaySum int64
	for _, b := range replay {
		replaySum += b
	}
	if replaySum != sum {
		t.Fatalf("step %d: the store's balances sum to %d, want the "+
			"model's %d — conservation is broken", step, replaySum, sum)
	}
	for _, m := range model.members {
		bal, err := s.Balance(ctx, m)
		if err != nil {
			t.Fatalf("step %d: Balance(%s): %v", step, m, err)
		}
		if bal != model.bals[m] {
			t.Fatalf("step %d: Balance(%s) = %d, want the model's %d",
				step, m, bal, model.bals[m])
		}
		if replay[m] != model.bals[m] {
			t.Fatalf("step %d: replay[%s] = %d, want the model's %d",
				step, m, replay[m], model.bals[m])
		}
	}
	if got := model.bals[ledger.BoxMember]; got < 0 {
		t.Fatalf("step %d: the box holds %d — a draw spent past its "+
			"depth", step, got)
	}
	for _, m := range model.members {
		got, err := s.Earnings(ctx, m)
		if err != nil {
			t.Fatalf("step %d: Earnings(%s): %v", step, m, err)
		}
		if got != model.earn[m] {
			t.Fatalf("step %d: Earnings(%s) = %d, want the model's %d — "+
				"spend and earn credits less reversal refunds, never "+
				"gifts, draws, or sweeps", step, m, got, model.earn[m])
		}
	}
	logs, err := s.SweepLogs(ctx)
	if err != nil {
		t.Fatalf("step %d: SweepLogs: %v", step, err)
	}
	if len(logs) != len(model.swept) {
		t.Fatalf("step %d: sweep log holds %d days, want %d",
			step, len(logs), len(model.swept))
	}
	sweptGroats := map[string]int64{}
	for _, l := range logs {
		if !model.swept[l.Day] {
			t.Fatalf("step %d: sweep log holds day %q the model never "+
				"swept", step, l.Day)
		}
		sweptGroats[l.Day] = l.Groats
	}
	for day, tot := range model.sweepTot {
		if sweptGroats[day] != tot {
			t.Fatalf("step %d: sweep log day %s = %d groats, want %d",
				step, day, sweptGroats[day], tot)
		}
	}
	for _, m := range invMembers {
		events, err := s.Events(ctx, m)
		if err != nil {
			t.Fatalf("step %d: Events(%s): %v", step, m, err)
		}
		var refusals int
		for _, ev := range events {
			if ev.Kind == ledger.EventDrawRefused {
				refusals++
			}
		}
		if refusals != int(model.refused[m]) {
			t.Fatalf("step %d: %s carries %d refusal events, want %d — "+
				"one per cycle, coalesced", step, m, refusals,
				model.refused[m])
		}
	}
}

// cycleKey is the reference's bucket: the same truncation the store
// derives its cycle from, restated here so the two must agree.
func cycleKey(at time.Time, interval time.Duration) string {
	return at.UTC().Truncate(interval).
		Format("2006-01-02T15:04:05Z07:00")
}
