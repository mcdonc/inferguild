package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// The absence sweeper's fault arms (#443): every read and write the
// sweep makes, faulted one at a time through the ledger's own
// connection, plus the wiring and loop arms.

func ddl(t *testing.T, f *absenceFixture, stmt string) {
	t.Helper()
	if _, err := f.led.DB().Exec(stmt); err != nil {
		t.Fatalf("install %q: %v", stmt, err)
	}
}

func TestAbsenceCfgValidateRefusesNegativeHolds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ownerAfter time.Duration
		modelAfter time.Duration
	}{
		{"negative owner", -time.Hour, time.Hour},
		{"negative model", time.Hour, -time.Hour},
	} {
		c := absenceCfg{ownerAfter: tc.ownerAfter,
			modelAfter: tc.modelAfter, sweep: time.Hour}
		if err := c.validate(); err == nil {
			t.Fatalf("%s: the config passed", tc.name)
		}
		if c := (absenceCfg{ownerAfter: time.Hour,
			modelAfter: time.Hour, sweep: time.Hour}); c.validate() !=
			nil {
			t.Fatal("a healthy config refused")
		}
	}
}

func TestAbsenceCtxPrefersTheInstalledHandle(t *testing.T) {
	f := newAbsenceFixture(t)
	if f.sw.absenceCtx() != context.Background() {
		t.Fatal("a bare sweeper did not ride the background")
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.sw.ctx = ctx
	if f.sw.absenceCtx() != ctx {
		t.Fatal("the installed handle was not preferred")
	}
	cancel()
}

func TestAbsenceSweeperOfWiresAndRefuses(t *testing.T) {
	f := newAbsenceFixture(t)
	// A notify config without a sender wires nothing.
	if s := absenceSweeperOf(f.sw.cfg, notifyCfg{},
		"", "testguild", hub.New(hub.Config{}), f.store, f.led, nil,
		discardLog()); s != nil {
		t.Fatal("a senderless notify wired a sweeper")
	}
	// A full notify wires one.
	if s := absenceSweeperOf(f.sw.cfg,
		notifyCfg{email: "founder@example.com"},
		"r:25", "testguild", hub.New(hub.Config{}), f.store, f.led,
		nil, discardLog()); s == nil {
		t.Fatal("a full notify wired no sweeper")
	}
	// A nil sweeper wires an empty loop.
	if cancel, done := startAbsenceSweep(nil); cancel == nil ||
		done != nil {
		t.Fatal("a nil sweeper wired a real loop")
	}
}

func TestAbsenceSweepLoopRunsAndCancels(t *testing.T) {
	f := newAbsenceFixture(t)
	// A zero sweep interval falls back to the default cadence.
	f.sw.cfg.sweep = 0
	cancel, done := startAbsenceSweep(f.sw)
	select {
	case <-done:
		t.Fatal("the absence loop ended before cancel")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the absence loop did not end on cancel")
	}
}

func TestAbsenceSweepStopsWhenCancelled(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	ctx, cancel := context.WithCancel(context.Background())
	f.sw.ctx = ctx
	cancel()
	// The stop checks between the phases return early.
	f.sw.sweep()
}

func TestAbsenceSweepSurvivesFaultedLists(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()

	// The episode list fails.
	ddl(t, f, "PRAGMA foreign_keys=OFF; DROP TABLE absence_episodes")
	f.sw.sweep()
	// The seen list fails: the owner and founder passes skip too.
	ddl(t, f, "PRAGMA foreign_keys=OFF; DROP TABLE absence_seen")
	f.sw.sweep()
}

func TestAbsenceObserveSurvivesTheWriteFault(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	ddl(t, f, `CREATE TRIGGER no_seen BEFORE INSERT ON absence_seen
		BEGIN SELECT RAISE(ABORT, 'fault: no seen'); END`)
	// The observation of a fresh node fails loudly.
	f.place("n_b", true, "m-7b")
	f.sw.sweep()
}

func TestAbsenceForgetsTheUntracked(t *testing.T) {
	ctx := context.Background()
	f := newAbsenceFixture(t)
	f.sw.sweep()

	// An episode for a model the catalog no longer lists is dropped.
	if err := f.led.SetAbsenceEpisode(ctx, ledger.AbsenceEpisode{
		Subject: "m-gone", Kind: ledger.AbsenceModel,
		OpenedAt: *f.clock,
	}); err != nil {
		t.Fatal(err)
	}
	// A seen row for an untracked node is forgotten.
	if err := f.led.SetAbsenceSeen(ctx, "n_gone", "",
		*f.clock); err != nil {
		t.Fatal(err)
	}
	f.sw.sweep()
	if _, ok, _ := f.led.AbsenceEpisode(ctx, "m-gone",
		ledger.AbsenceModel); ok {
		t.Fatal("the untracked model's episode stood")
	}

	// A model episode whose write faults stays, loudly.
	ddl(t, f, `CREATE TRIGGER no_ep_drop
		BEFORE DELETE ON absence_episodes
		BEGIN SELECT RAISE(ABORT, 'fault: no drop'); END`)
	if err := f.led.SetAbsenceEpisode(ctx, ledger.AbsenceEpisode{
		Subject: "m-gone2", Kind: ledger.AbsenceModel,
		OpenedAt: *f.clock,
	}); err != nil {
		t.Fatal(err)
	}
	f.sw.sweep()
	ddl(t, f, `DROP TRIGGER no_ep_drop`)

	// A seen row whose delete faults warns, loudly.
	ddl(t, f, `CREATE TRIGGER no_seen_drop
		BEFORE DELETE ON absence_seen
		BEGIN SELECT RAISE(ABORT, 'fault: no seen drop'); END`)
	if err := f.led.SetAbsenceSeen(ctx, "n_gone2", "",
		*f.clock); err != nil {
		t.Fatal(err)
	}
	f.sw.sweep()
	ddl(t, f, `DROP TRIGGER no_seen_drop`)
}

func TestAbsenceForgetsSkipsTheFailingBinding(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	// The binding lookup faults: the row is skipped, not forgotten.
	f.sw.memberOf = func(context.Context, string) (string, bool, error) {
		return "", false, errors.New("identity: store would not answer")
	}
	if err := f.led.SetAbsenceSeen(context.Background(), "n_x", "",
		*f.clock); err != nil {
		t.Fatal(err)
	}
	if err := f.led.SetAbsenceEpisode(context.Background(),
		ledger.AbsenceEpisode{
			Subject: "n_x", Kind: ledger.AbsenceNode,
			OpenedAt: *f.clock,
		}); err != nil {
		t.Fatal(err)
	}
	f.sw.sweep()
}

func TestAbsenceOwnerPassSurvivesFaults(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	// Age the node past the owner hold and open the episode.
	f.advance(8 * 24 * time.Hour)
	delete(f.nodes, "n_a")
	f.sw.sweep()

	// The episode open write faults on the next spell.
	ddl(t, f, `CREATE TRIGGER no_ep_open
		BEFORE INSERT ON absence_episodes
		BEGIN SELECT RAISE(ABORT, 'fault: no open'); END`)
	ddl(t, f, `DELETE FROM absence_episodes`)
	f.sw.sweep()
	ddl(t, f, `DROP TRIGGER no_ep_open`)
}

func TestAbsenceOwnerMailFaultsIsolated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(t *testing.T, f *absenceFixture)
	}{
		{"address read", func(t *testing.T, f *absenceFixture) {
			ddl(t, f, "PRAGMA foreign_keys=OFF; "+
				"DROP TABLE member_events")
		}},
		{"cap read", func(t *testing.T, f *absenceFixture) {
			ddl(t, f, "PRAGMA foreign_keys=OFF; "+
				"DROP TABLE absence_owner_mail")
		}},
		{"cap write", func(t *testing.T, f *absenceFixture) {
			ddl(t, f, `CREATE TRIGGER no_cap
				BEFORE INSERT ON absence_owner_mail
				BEGIN SELECT RAISE(ABORT, 'fault: no cap'); END`)
		}},
		{"episode mail write", func(t *testing.T, f *absenceFixture) {
			ddl(t, f, `CREATE TRIGGER no_ep_mail
				BEFORE UPDATE ON absence_episodes
				BEGIN SELECT RAISE(ABORT, 'fault: no mail'); END`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAbsenceFixture(t)
			f.sw.sweep()
			f.advance(8 * 24 * time.Hour)
			delete(f.nodes, "n_a")
			f.sw.sweep()
			// The episode and the day's cap are spent: fresh ones
			// give the fault a live path.
			ddl(t, f, `DELETE FROM absence_episodes`)
			ddl(t, f, `DELETE FROM absence_owner_mail`)
			tc.fault(t, f)
			f.sw.sweep()
		})
	}
}

func TestAbsenceOwnerMailSkipsTheAddressless(t *testing.T) {
	f := newAbsenceFixture(t)
	// A node bound to a member with no address on file.
	f.bind(t, "n_b", "ada")
	f.place("n_b", true, "m-7b")
	f.sw.sweep()
	f.advance(8 * 24 * time.Hour)
	delete(f.nodes, "n_b")
	// The chrism episode stays open; ada's opens with no address.
	delete(f.nodes, "n_a")
	f.sw.sweep()
}

func TestAbsenceFounderRingSkipsTheUnserved(t *testing.T) {
	f := newAbsenceFixture(t)
	// A cataloged model nobody ever served: the founder hears
	// nothing.
	f.cat["m-never"] = true
	f.sw.sweep()
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
}

func TestAbsenceFounderPassSurvivesFaults(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	f.advance(8 * 24 * time.Hour)
	// The last server vanishes: the founder's ring opens.
	delete(f.nodes, "n_a")
	f.sw.sweep()

	// The founder pass's episode list fails.
	ddl(t, f, "PRAGMA foreign_keys=OFF; DROP TABLE absence_episodes")
	f.sw.sweep()

	// The founder's episode-open write faults.
	f2 := newAbsenceFixture(t)
	f2.sw.sweep()
	f2.advance(8 * 24 * time.Hour)
	delete(f2.nodes, "n_a")
	f2.sw.sweep()
	ddl(t, f2, `DELETE FROM absence_episodes`)
	ddl(t, f2, `CREATE TRIGGER no_f_ep
		BEFORE INSERT ON absence_episodes
		BEGIN SELECT RAISE(ABORT, 'fault: no founder episode'); END`)
	f2.sw.sweep()

	// The founder's episode mail write faults after a send.
	ddl(t, f2, `DELETE FROM absence_episodes`)
	ddl(t, f2, `DROP TRIGGER no_f_ep`)
	ddl(t, f2, `CREATE TRIGGER no_f_mail
		BEFORE UPDATE ON absence_episodes
		BEGIN SELECT RAISE(ABORT, 'fault: no founder mail'); END`)
	f2.sw.sweep()
}

func TestAbsenceQuietTracksTheEarliest(t *testing.T) {
	f := newAbsenceFixture(t)
	f.bind(t, "n_b", "chrism")
	f.place("n_b", true, "m-7b")
	f.sw.sweep()
	// Two models, the second seen earlier: the spell's since is the
	// earlier one.
	f.advance(8 * 24 * time.Hour)
	older := f.clock.Add(-24 * time.Hour)
	if err := f.led.SetAbsenceSeen(context.Background(), "n_b",
		"m-7b", older); err != nil {
		t.Fatal(err)
	}
	f.sw.sweep()
}

// flipCtx answers Err() as canceled only after its first N calls:
// the sweep's mid-phase stop checks become deterministic.
type flipCtx struct {
	after int
	calls int
}

func (f *flipCtx) Deadline() (time.Time, bool) { return time.Time{}, false }
func (f *flipCtx) Done() <-chan struct{}       { return nil }
func (f *flipCtx) Value(any) any               { return nil }
func (f *flipCtx) Err() error {
	f.calls++
	if f.calls > f.after {
		return context.Canceled
	}
	return nil
}

func TestAbsenceSweepStopsBetweenPhases(t *testing.T) {
	// Each phase boundary's stop check: cancel after the second,
	// third, and fourth check.
	for _, after := range []int{1, 2, 3} {
		f := newAbsenceFixture(t)
		f.sw.ctx = &flipCtx{after: after}
		f.sw.sweep()
	}
}

func TestAbsenceSweepTickFires(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.cfg.sweep = time.Millisecond
	cancel, done := startAbsenceSweep(f.sw)
	select {
	case <-done:
		t.Fatal("the absence loop ended before cancel")
	case <-time.After(80 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the absence loop did not end on cancel")
	}
}

func TestAbsenceSeenListFaultWarnsAlone(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	// Only the seen list fails: the episodes read passed.
	ddl(t, f, "PRAGMA foreign_keys=OFF; DROP TABLE absence_seen")
	f.sw.sweep()
}

func TestAbsenceForgetsTheUnboundNodesEpisode(t *testing.T) {
	ctx := context.Background()
	f := newAbsenceFixture(t)
	f.sw.sweep()
	// A node the identity store never minted is untracked: its
	// episode is forgotten.
	if err := f.led.SetAbsenceEpisode(ctx, ledger.AbsenceEpisode{
		Subject: "n_never", Kind: ledger.AbsenceNode,
		OpenedAt: *f.clock,
	}); err != nil {
		t.Fatal(err)
	}
	f.sw.sweep()
	if _, ok, _ := f.led.AbsenceEpisode(ctx, "n_never",
		ledger.AbsenceNode); ok {
		t.Fatal("the unbound node's episode stood")
	}
}

func TestAbsenceObservesANodeWithoutCapacity(t *testing.T) {
	f := newAbsenceFixture(t)
	// A connected, bound node with no capacity: the model loop is
	// skipped after the node row lands.
	f.bind(t, "n_bare", "chrism")
	f.nodes["n_bare"] = hub.Node{ID: "n_bare", Connected: true}
	f.sw.sweep()
}

func TestAbsenceQuietSinceTakesTheOlderEntry(t *testing.T) {
	f := newAbsenceFixture(t)
	f.bind(t, "n_b", "chrism")
	f.place("n_b", true, "m-7b")
	f.sw.sweep()
	// Age past the hold, then make the model's sighting the older
	// one: the spell's since takes it.
	f.advance(9 * 24 * time.Hour)
	older := f.clock.Add(-48 * time.Hour)
	ctx := context.Background()
	if err := f.led.SetAbsenceSeen(ctx, "n_b", "m-7b",
		older); err != nil {
		t.Fatal(err)
	}
	delete(f.nodes, "n_b")
	f.sw.sweep()
}

func TestAbsenceOwnerMailKeyedToNoMember(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	f.advance(8 * 24 * time.Hour)
	delete(f.nodes, "n_a")
	// The binding faults between the quiet verdict and the mail:
	// the send defers, loudly. The sweeper asks the store three
	// times per sweep — the fault lands on the third.
	calls := 0
	f.sw.memberOf = func(_ context.Context, node string) (
		string, bool, error,
	) {
		calls++
		if calls < 3 {
			return "chrism", true, nil
		}
		return "", false, errors.New(
			"identity: store would not answer")
	}
	f.sw.sweep()
}

func TestAbsenceAddQuietTakesTheOlderSighting(t *testing.T) {
	f := newAbsenceFixture(t)
	perNode := map[string]*quiet{}
	f.sw.addQuiet(perNode, "n_a", "first line",
		f.clock.Add(-8*24*time.Hour))
	// A second sighting, older: the spell's since takes it.
	f.sw.addQuiet(perNode, "n_a", "second line",
		f.clock.Add(-9*24*time.Hour))
	q := perNode["n_a"]
	want := f.clock.Add(-9 * 24 * time.Hour)
	if !q.since.Equal(want) {
		t.Fatalf("since %v, want %v", q.since, want)
	}
	if len(q.lines) != 2 {
		t.Fatalf("lines %v", q.lines)
	}
}

func TestAbsenceCatalogIDsOf(t *testing.T) {
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	entry := protocol.ModelEntry{
		ID: "m-a", Quant: "q4_0", Context: 8192,
		Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
		TierMin: "t1",
		Artifacts: []protocol.ArtifactSet{{
			Format: "gguf",
			Files: []protocol.ModelFile{{
				Name: "m-a.gguf", SHA256: strings.Repeat("ab", 32),
				Bytes: 1,
			}},
		}},
	}
	entry2 := entry
	entry2.ID = "m-b"
	doc := catalog.Document{Version: 2,
		Models: []protocol.ModelEntry{entry, entry2}}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatal(err)
	}
	svc, err := catalog.Open(catalog.Config{
		Path: catPath, KeyPath: keyPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := catalogIDsOf(svc)()
	slices.Sort(got)
	if !reflect.DeepEqual(got, []string{"m-a", "m-b"}) {
		t.Fatalf("ids %v", got)
	}
}
