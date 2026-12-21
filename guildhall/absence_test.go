// The absence doorbell's behavior (#122): the three states and the
// anti-nag contract, driven against a fake registry, a moveable
// clock, and a recording sender — the real ledger store under them,
// so every episode and cap assertion crosses the persistence a
// restart relies on. The lane proves the wiring live; this file
// proves the decisions.
package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// absenceMailSent is one recorded send: whole, so the coalescing
// and cap tests can read the bodies of every mail in order.
type absenceMailSent struct {
	to, subject, body string
}

// absenceRecorder records every send; fail is the dead relay.
type absenceRecorder struct {
	mails []absenceMailSent
	fail  error
}

func (r *absenceRecorder) Send(to, subject, body string) error {
	if r.fail != nil {
		return r.fail
	}
	r.mails = append(r.mails,
		absenceMailSent{to: to, subject: subject, body: body})
	return nil
}

// sentTo picks one recipient's mails out of the recording.
func sentTo(r *absenceRecorder, addr string) []absenceMailSent {
	var out []absenceMailSent
	for _, m := range r.mails {
		if m.to == addr {
			out = append(out, m)
		}
	}
	return out
}

// absenceFixture is one test's world: two bindable nodes, one
// cataloged model, a moveable clock, and the sweeper over them.
type absenceFixture struct {
	sw    *absenceSweeper
	rec   *absenceRecorder
	led   *ledger.Store
	store *identity.Map
	clock *time.Time
	nodes map[string]hub.Node
	cat   map[string]bool
}

// newAbsenceFixture builds the world at Mon Dec 9 08:00 UTC, with
// n_a bound to chrism (address on file) and advertising the
// cataloged m-7b.
func newAbsenceFixture(t *testing.T) *absenceFixture {
	t.Helper()
	start := time.Date(2024, 12, 9, 8, 0, 0, 0, time.UTC)
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { led.Close() })
	if err := led.EnsureMember("chrism"); err != nil {
		t.Fatalf("ensure chrism: %v", err)
	}
	if err := led.RecordAddress("chrism", "chrism@example.com"); err != nil {
		t.Fatalf("record address: %v", err)
	}
	tokens := identity.NewMap(map[string]string{})
	if err := tokens.Mint("n_a", "tok_a"); err != nil {
		t.Fatalf("mint n_a: %v", err)
	}
	if err := tokens.Bind("n_a", "chrism"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	f := &absenceFixture{
		led:   led,
		store: tokens,
		clock: &start,
		rec:   &absenceRecorder{},
		nodes: map[string]hub.Node{},
		cat:   map[string]bool{"m-7b": true},
	}
	f.sw = &absenceSweeper{
		nodes: func() []hub.Node {
			out := make([]hub.Node, 0, len(f.nodes))
			for _, n := range f.nodes {
				out = append(out, n)
			}
			return out
		},
		cataloged: func() []string {
			ids := make([]string, 0, len(f.cat))
			for id := range f.cat {
				ids = append(ids, id)
			}
			return ids
		},
		memberOf: memberBindingOf(f.store),
		led:      led,
		sender:   f.rec,
		founder:  "founder@example.com",
		guild:    "testguild",
		cfg: absenceCfg{
			ownerAfter: 7 * 24 * time.Hour,
			modelAfter: 3 * 24 * time.Hour,
			sweep:      time.Hour,
		},
		now: func() time.Time { return *f.clock },
		log: slog.New(slog.DiscardHandler),
	}
	f.place("n_a", true, "m-7b")
	return f
}

// place puts one node in the registry: connected or gone,
// advertising the named (cataloged) models or none.
func (f *absenceFixture) place(
	id string, connected bool, models ...string,
) hub.Node {
	n := hub.Node{ID: id, Connected: connected}
	if connected {
		n.Capacity = &protocol.Capacity{State: protocol.NodeStateActive}
		for _, m := range models {
			n.Capacity.Models = append(n.Capacity.Models,
				protocol.ModelSlot{ID: m})
		}
	}
	f.nodes[id] = n
	return n
}

// advance moves the clock.
func (f *absenceFixture) advance(d time.Duration) {
	*f.clock = f.clock.Add(d)
}

// bind adds one bound node (no address on file) to the identity
// store the sweeper reads.
func (f *absenceFixture) bind(t *testing.T, node, member string) {
	t.Helper()
	if err := f.store.Mint(node, "tok_"+node); err != nil {
		t.Fatalf("mint %s: %v", node, err)
	}
	if err := f.store.Bind(node, member); err != nil {
		t.Fatalf("bind %s: %v", node, err)
	}
}

func TestAbsencePresenceSendsNothing(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // record the first presence
	// A week of the local-first norm: pause, recover, pause again.
	f.advance(4 * 24 * time.Hour)
	n := f.nodes["n_a"]
	n.State = protocol.NodeStatePaused
	n.Capacity.State = protocol.NodeStatePaused
	f.nodes["n_a"] = n
	f.sw.sweep()
	f.advance(4 * 24 * time.Hour)
	f.sw.sweep()
	if len(f.rec.mails) != 0 {
		t.Fatalf("presence mailed %+v", f.rec.mails)
	}
	if _, ok, _ := f.led.AbsenceEpisode("n_a", ledger.AbsenceNode); ok {
		t.Fatal("an episode opened on a working node")
	}
}

func TestAbsenceDisconnectMailsOnce(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // presence recorded
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "chrism@example.com")
	if len(got) != 1 {
		t.Fatalf("want one owner mail, got %d", len(got))
	}
	if !strings.Contains(got[0].subject, "gone quiet") {
		t.Fatalf("subject: %q", got[0].subject)
	}
	if !strings.Contains(got[0].body, "hasn't offered capacity") {
		t.Fatalf("body: %q", got[0].body)
	}
	ep, ok, _ := f.led.AbsenceEpisode("n_a", ledger.AbsenceNode)
	if !ok || !ep.Mailed() {
		t.Fatalf("episode: ok=%v mailed=%v", ok, ok && ep.Mailed())
	}
	// The spell had its mail: the next tick stays silent.
	f.advance(time.Hour)
	f.sw.sweep()
	if got := sentTo(f.rec, "chrism@example.com"); len(got) != 1 {
		t.Fatalf("the spell mailed twice: %d", len(got))
	}
}

func TestAbsenceVanishedSlotMailsOnce(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // presence recorded
	// Up and healthy, but the slot is gone from the advertisement.
	f.place("n_a", true)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "chrism@example.com")
	if len(got) != 1 {
		t.Fatalf("want one owner mail, got %d", len(got))
	}
	if !strings.Contains(got[0].body, "no longer advertised") {
		t.Fatalf("body: %q", got[0].body)
	}
	if strings.Contains(got[0].body, "hasn't offered capacity") {
		t.Fatal("a connected node read as offline")
	}
}

func TestAbsenceReappearanceResetsTheSpell(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep() // first spell rings
	// Back for a minute: the episode closes, the clock restarts.
	f.place("n_a", true, "m-7b")
	f.advance(time.Hour)
	f.sw.sweep()
	if _, ok, _ := f.led.AbsenceEpisode("n_a", ledger.AbsenceNode); ok {
		t.Fatal("the episode survived the reappearance")
	}
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep() // second spell rings on its own hold
	if got := sentTo(f.rec, "chrism@example.com"); len(got) != 2 {
		t.Fatalf("want two owner mails across the spells, got %d",
			len(got))
	}
}

func TestAbsenceSameTickConditionsCoalesce(t *testing.T) {
	f := newAbsenceFixture(t)
	f.bind(t, "n_b", "chrism")
	f.place("n_b", true, "m-7b")
	f.sw.sweep() // both recorded
	f.place("n_a", false)
	f.place("n_b", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "chrism@example.com")
	if len(got) != 1 {
		t.Fatalf("want one coalesced owner mail, got %d", len(got))
	}
	if !strings.Contains(got[0].body, "n_a") ||
		!strings.Contains(got[0].body, "n_b") {
		t.Fatalf("the mail lost a node: %q", got[0].body)
	}
}

func TestAbsenceDailyCapHoldsThenCarries(t *testing.T) {
	f := newAbsenceFixture(t)
	f.bind(t, "n_b", "chrism")
	f.place("n_b", true, "m-7b")
	f.sw.sweep() // both rows Dec 9 08:00
	f.advance(2 * time.Hour)
	f.sw.sweep()          // both rows Dec 9 10:00
	f.place("n_a", false) // n_a's clock stops at 10:00
	f.advance(2 * time.Hour)
	f.sw.sweep()          // n_b rows 12:00
	f.place("n_b", false) // n_b's clock stops at 12:00
	// Dec 16 11:00: n_a is 7d+1h quiet and rings; n_b is 6d23h in
	// and does not. The day's mail is spent on n_a alone.
	f.advance(6*24*time.Hour + 23*time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "chrism@example.com")
	if len(got) != 1 || !strings.Contains(got[0].body, "n_a") {
		t.Fatalf("mail one: %d mails, body %q", len(got),
			got[0].body)
	}
	// Dec 16 13:00, the same day: n_b crosses, and the cap holds the
	// episode until tomorrow.
	f.advance(2 * time.Hour)
	f.sw.sweep()
	if got := sentTo(f.rec, "chrism@example.com"); len(got) != 1 {
		t.Fatalf("the cap let a second mail through: %d", len(got))
	}
	// Tomorrow: the held episode rides, and only it — n_a's spell
	// already had its mail.
	f.advance(24 * time.Hour)
	f.sw.sweep()
	got = sentTo(f.rec, "chrism@example.com")
	if len(got) != 2 {
		t.Fatalf("want the held episode mailed the next day, got %d",
			len(got))
	}
	if strings.Contains(got[1].body, "n_a") {
		t.Fatalf("a mailed spell rang again: %q", got[1].body)
	}
	if !strings.Contains(got[1].body, "n_b") {
		t.Fatalf("the held episode lost its node: %q", got[1].body)
	}
}

func TestAbsenceFounderMailsOncePerSpell(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.cfg.ownerAfter = 0 // this test hears only the founder
	f.sw.sweep()
	f.place("n_a", false)
	f.advance(4 * 24 * time.Hour) // past the model hold, not the owner's
	f.sw.sweep()
	got := sentTo(f.rec, "founder@example.com")
	if len(got) != 1 {
		t.Fatalf("want one founder mail, got %d", len(got))
	}
	if !strings.Contains(got[0].body, "m-7b has been unanswerable") ||
		!strings.Contains(got[0].body, "chrism's n_a") {
		t.Fatalf("body: %q", got[0].body)
	}
	if sentTo(f.rec, "chrism@example.com") != nil {
		t.Fatal("ownerAfter=0 still mailed the owner")
	}
	f.advance(time.Hour)
	f.sw.sweep()
	if got := sentTo(f.rec, "founder@example.com"); len(got) != 1 {
		t.Fatalf("the founder spell mailed twice: %d", len(got))
	}
}

func TestAbsenceDisabledFounderHold(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.cfg.modelAfter = 0 // the founder hears nothing
	f.sw.sweep()
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	if sentTo(f.rec, "founder@example.com") != nil {
		t.Fatal("modelAfter=0 still mailed the founder")
	}
	if got := sentTo(f.rec, "chrism@example.com"); len(got) != 1 {
		t.Fatalf("the owner mail died with the founder's: %d", len(got))
	}
}

func TestAbsenceNoAddressStaysOpen(t *testing.T) {
	f := newAbsenceFixture(t)
	f.bind(t, "n_z", "pat") // pat has no address on file
	f.place("n_z", true, "m-7b")
	f.sw.sweep()
	f.place("n_z", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	if sentTo(f.rec, "") != nil || len(f.rec.mails) != 0 {
		t.Fatalf("an unaddressable member was mailed: %+v", f.rec.mails)
	}
	ep, ok, _ := f.led.AbsenceEpisode("n_z", ledger.AbsenceNode)
	if !ok || ep.Mailed() {
		t.Fatalf("episode: ok=%v mailed=%v", ok, ok && ep.Mailed())
	}
	// The member appears, the spell ends, nothing sends late.
	if err := f.led.EnsureMember("pat"); err != nil {
		t.Fatalf("ensure pat: %v", err)
	}
	if err := f.led.RecordAddress("pat", "pat@example.com"); err != nil {
		t.Fatalf("record pat's address: %v", err)
	}
	f.place("n_z", true, "m-7b")
	f.advance(time.Hour)
	f.sw.sweep()
	if _, ok, _ := f.led.AbsenceEpisode("n_z", ledger.AbsenceNode); ok {
		t.Fatal("the resolved spell stayed open")
	}
	if len(f.rec.mails) != 0 {
		t.Fatalf("a resolved spell mailed late: %+v", f.rec.mails)
	}
}

// A cancelled sweep writes nothing: shutdown cancels before the
// ledger closes, and each pass checks between phases.
func TestAbsenceCancelledSweepWritesNothing(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // the first presence recorded
	before, err := f.led.AbsenceSeen()
	if err != nil {
		t.Fatalf("list seen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.sw.ctx = ctx
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	if len(f.rec.mails) != 0 {
		t.Fatalf("a cancelled sweep mailed: %+v", f.rec.mails)
	}
	after, err := f.led.AbsenceSeen()
	if err != nil {
		t.Fatalf("list seen after: %v", err)
	}
	for i := range after {
		if !after[i].LastSeen.Equal(before[i].LastSeen) {
			t.Fatalf("a cancelled sweep moved row %d: %+v", i, after[i])
		}
	}
}

func TestAbsenceRevokedNodeForgotten(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // rows recorded
	if err := f.store.Revoke("n_a"); err != nil {
		t.Fatalf("revoke n_a: %v", err)
	}
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	// The owner pass skips untracked nodes: no mail to cy, ever.
	if got := sentTo(f.rec, "chrism@example.com"); len(got) != 0 {
		t.Fatalf("a revoked node mailed its owner: %+v", got)
	}
	// The node's own episode closes; its model rows stay — they are
	// the founder's clock, and the owner pass skips untracked nodes,
	// so the rows can never ring an owner. The session row goes:
	// nothing reads it.
	rows, err := f.led.AbsenceSeen()
	if err != nil {
		t.Fatalf("list seen: %v", err)
	}
	if len(rows) != 1 || rows[0].Model != "m-7b" {
		t.Fatalf("the founder clock did not survive: %+v", rows)
	}
	if _, ok, _ := f.led.AbsenceEpisode("n_a", ledger.AbsenceNode); ok {
		t.Fatal("the revoked node's episode survived")
	}
}

// A revocation that takes a catalog model's last server with it
// must still ring the founder: the revoked node's rows are the
// absence clock, so the episode opens at the hold and the mail
// names the node even though the hall no longer tracks it.
func TestAbsenceRevokedLastServerRingsFounder(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // the model's presence recorded
	if err := f.store.Revoke("n_a"); err != nil {
		t.Fatalf("revoke n_a: %v", err)
	}
	f.place("n_a", false)
	f.advance(3 * 24 * time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "founder@example.com")
	if len(got) != 1 {
		t.Fatalf("want one founder mail, got %d", len(got))
	}
	if !strings.Contains(got[0].body, "the last serving node was n_a") {
		t.Fatalf("body: %q", got[0].body)
	}
}

// A connected node advertising two cataloged models that loses one
// mails the vanished slot's line only — the surviving slot's fresh
// row must never read as vanished.
func TestAbsenceMixedAdMailsOnlyTheVanished(t *testing.T) {
	f := newAbsenceFixture(t)
	f.cat["m-3b"] = true
	f.place("n_a", true, "m-7b", "m-3b")
	f.sw.sweep()                 // both slots' presence recorded
	f.place("n_a", true, "m-7b") // m-3b drops, m-7b stays
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "chrism@example.com")
	if len(got) != 1 {
		t.Fatalf("want one owner mail, got %d", len(got))
	}
	if !strings.Contains(got[0].body, "m-3b no longer advertised") {
		t.Fatalf("body: %q", got[0].body)
	}
	if strings.Contains(got[0].body, "m-7b") {
		t.Fatalf("a still-advertised model read as vanished: %q",
			got[0].body)
	}
}

// modelAfter=0 gates new rings, never the resolution of an old
// spell: an episode whose model returns to service closes even
// with the founder's hold disabled.
func TestAbsenceDisabledHoldStillResolves(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	f.place("n_a", false)
	f.advance(3 * 24 * time.Hour)
	f.sw.sweep() // the founder rings; the episode is mailed
	if sentTo(f.rec, "founder@example.com") == nil {
		t.Fatal("the pre-disable spell never rang")
	}
	f.sw.cfg.modelAfter = 0
	f.place("n_a", true, "m-7b")
	f.advance(time.Hour)
	f.sw.sweep()
	if _, ok, _ := f.led.AbsenceEpisode("m-7b", ledger.AbsenceModel); ok {
		t.Fatal("the resolved episode survived a disabled hold")
	}
}

func TestAbsenceDelistedModelForgotten(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // rows recorded
	f.cat = map[string]bool{}
	f.advance(8 * 24 * time.Hour)
	f.sw.sweep()
	if len(f.rec.mails) != 0 {
		t.Fatalf("a delisted model mailed: %+v", f.rec.mails)
	}
	rows, _ := f.led.AbsenceSeen()
	if len(rows) != 1 || rows[0].Model != "" {
		t.Fatalf("the model row survived the delisting: %+v", rows)
	}
}

// The founder's zero-servers clock reads the live advertisement,
// not the rows: a node that stays connected while its ad drops the
// cataloged model is a broken promise, and its stale seen-row must
// not read as serving.
func TestAbsenceConnectedNodeDroppingModelRingsFounder(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep() // the model's presence recorded
	f.place("n_a", true)
	f.advance(3 * 24 * time.Hour)
	f.sw.sweep()
	got := sentTo(f.rec, "founder@example.com")
	if len(got) != 1 {
		t.Fatalf("want one founder mail, got %d", len(got))
	}
}

func TestAbsenceDeadRelayLosesNothing(t *testing.T) {
	f := newAbsenceFixture(t)
	f.sw.sweep()
	f.place("n_a", false)
	f.advance(8 * 24 * time.Hour)
	f.rec.fail = errRelayDown
	f.sw.sweep()
	if len(f.rec.mails) != 0 {
		t.Fatalf("a dead relay delivered: %+v", f.rec.mails)
	}
	day, capped, _ := f.led.AbsenceOwnerMailDay("chrism")
	if capped {
		t.Fatalf("the cap spent the day on a failed send: %s", day)
	}
	// The relay recovers: the next tick carries the mail.
	f.rec.fail = nil
	f.advance(time.Hour)
	f.sw.sweep()
	if got := sentTo(f.rec, "chrism@example.com"); len(got) != 1 {
		t.Fatalf("the recovered relay did not mail: %d", len(got))
	}
}

// errRelayDown is the dead relay's word.
var errRelayDown = errors.New("relay down")
