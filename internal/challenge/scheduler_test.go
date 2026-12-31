package challenge

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

type fakeHub struct {
	nodes []hub.Node
	sent  map[string][]*protocol.ChallengeDispatch
}

func newFakeHub(nodes ...hub.Node) *fakeHub {
	return &fakeHub{
		nodes: nodes,
		sent:  make(map[string][]*protocol.ChallengeDispatch),
	}
}

func (f *fakeHub) Send(
	_ context.Context, nodeID string, msg protocol.Message,
) error {
	d, ok := msg.(*protocol.ChallengeDispatch)
	if !ok {
		panic("fakeHub asked to send a non-dispatch frame")
	}
	f.sent[nodeID] = append(f.sent[nodeID], d)
	return nil
}

func (f *fakeHub) Nodes() []hub.Node { return f.nodes }

func nodeAt(id, state string, connected bool, models ...string) hub.Node {
	slots := make([]protocol.ModelSlot, 0, len(models))
	for _, m := range models {
		slots = append(slots, protocol.ModelSlot{ID: m, SlotsFree: 1})
	}
	return hub.Node{ID: id, Connected: connected, State: state,
		Capacity: &protocol.Capacity{Models: slots}}
}

// fakeClock is the scheduler's clock. The scheduler reads it on its
// own goroutine while the test advances it on the test goroutine,
// so the reader and the advancer both take the mutex.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestScheduler(t *testing.T) (*Scheduler, *fakeClock) {
	t.Helper()
	priv, _ := testKey(t)
	st := openFixture(t, fixtureDoc(), priv)
	clock := &fakeClock{t: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)}
	sched := New(SchedulerConfig{
		Store: st, Interval: time.Hour, RotateEvery: 24 * time.Hour,
		Now: clock.Now,
	})
	sched.lastRotate = clock.Now()
	return sched, clock
}

func TestTickDispatchesToActiveCoveredNodes(t *testing.T) {
	sched, _ := newTestScheduler(t)
	h := newFakeHub(
		nodeAt("n_active", protocol.NodeStateActive, true, "m-q4"),
		nodeAt("n_paused", protocol.NodeStatePaused, true, "m-q4"),
		nodeAt("n_draining", protocol.NodeStateDraining, true, "m-q4"),
		nodeAt("n_dead", protocol.NodeStateActive, false, "m-q4"),
		nodeAt("n_other", protocol.NodeStateActive, true, "other-model"),
	)
	sched.Attach(h)
	sched.tick()

	if len(h.sent["n_active"]) != 1 {
		t.Fatalf(
			"the active covered node got %d dispatches, want 1",
			len(h.sent["n_active"]),
		)
	}
	for _, id := range []string{"n_paused", "n_draining", "n_dead", "n_other"} {
		if len(h.sent[id]) != 0 {
			t.Errorf("%s was dispatched a set", id)
		}
	}
	d := h.sent["n_active"][0]
	if d.Model != "m-q4" || d.Challenge == "" || d.Signature == "" {
		t.Fatalf("dispatched set is %+v", d)
	}
	if d.MID == "" || d.TS.IsZero() {
		t.Error("the dispatch envelope is incomplete")
	}
}

func TestTickRepeatedUntilAnswered(t *testing.T) {
	sched, clock := newTestScheduler(t)
	h := newFakeHub(nodeAt("n_a", protocol.NodeStateActive, true, "m-q4"))
	sched.Attach(h)
	sched.tick()
	sched.tick()
	if len(h.sent["n_a"]) != 2 {
		t.Fatalf(
			"a silent node heard %d sets in two ticks, want 2 (re-dispatch on silence)",
			len(h.sent["n_a"]),
		)
	}

	set, _ := sched.cfg.Store.Current("m-q4")
	sched.OnResult("n_a", wholeResultFor(set))
	sched.tick()
	if got := len(h.sent["n_a"]); got != 2 {
		t.Errorf("a fresh answer was re-dispatched (%d sends)", got)
	}

	clock.advance(2 * time.Hour)
	sched.tick()
	if got := len(h.sent["n_a"]); got != 3 {
		t.Errorf(
			"no steady-state spot check after the interval (%d sends)",
			got,
		)
	}
}

func TestVerdictPassesOnWholeAnswer(t *testing.T) {
	sched, _ := newTestScheduler(t)
	set, ok := sched.cfg.Store.Current("m-q4")
	if !ok {
		t.Fatal("no live set")
	}
	sched.OnResult("n_a", wholeResultFor(set))
	if !sched.Passing("n_a", "m-q4") {
		t.Error("a whole honest answer did not pass")
	}

	if sched.Passing("n_b", "m-q4") || sched.Passing("n_a", "other-model") {
		t.Error("a verdict leaked to another node or model")
	}
}

func TestVerdictFailsOnHonestFailures(t *testing.T) {
	sched, _ := newTestScheduler(t)
	set, _ := sched.cfg.Store.Current("m-q4")

	res := wholeResultFor(set)
	res.Probes[1].Error = "engine returned 503"
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("a set with a failed probe passed")
	}

	set, _ = sched.cfg.Store.Current("m-q4")
	res = wholeResultFor(set)
	res.Probes = res.Probes[:1]
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("a partial answer passed")
	}
}

func TestResultForStaleSetLandsNowhere(t *testing.T) {
	sched, _ := newTestScheduler(t)
	set, _ := sched.cfg.Store.Current("m-q4")

	sched.OnResult("n_a", wholeResultFor(set))

	sched.cfg.Store.Rotate()
	if sched.Passing("n_a", "m-q4") {
		t.Error("the verdict survived its set's rotation")
	}

	sched.OnResult("n_a", wholeResultFor(set))
	if sched.Passing("n_a", "m-q4") {
		t.Error("a stale answer minted the rung")
	}

	fresh, _ := sched.cfg.Store.Current("m-q4")
	if fresh.Challenge == set.Challenge {
		t.Fatal("rotation did not change the set id")
	}
	sched.OnResult("n_a", wholeResultFor(fresh))
	if !sched.Passing("n_a", "m-q4") {
		t.Error("the fresh set's answer did not pass")
	}
}

func TestResultForUncoveredModelIgnored(t *testing.T) {
	sched, _ := newTestScheduler(t)
	res := &protocol.ChallengeResult{Challenge: "ch_x", Model: "other-model"}
	sched.OnResult("n_a", res) // must not panic, must not mint
	if sched.Passing("n_a", "other-model") {
		t.Error("an uncovered model minted a verdict")
	}
}

func TestTickRotatesOnCadence(t *testing.T) {
	sched, clock := newTestScheduler(t)
	h := newFakeHub(nodeAt("n_a", protocol.NodeStateActive, true, "m-q4"))
	sched.Attach(h)

	sched.tick()
	first, _ := sched.cfg.Store.Current("m-q4")

	clock.advance(23 * time.Hour)
	sched.tick()
	same, _ := sched.cfg.Store.Current("m-q4")
	if same.Challenge != first.Challenge {
		t.Error("the set rotated before its cadence")
	}

	clock.advance(2 * time.Hour)
	sched.tick()
	rotated, _ := sched.cfg.Store.Current("m-q4")
	if rotated.Challenge == first.Challenge {
		t.Error("the set did not rotate at its cadence")
	}
	last := h.sent["n_a"][len(h.sent["n_a"])-1]
	if last.Challenge != rotated.Challenge {
		t.Errorf(
			"the node was sent set %q, want the rotated %q",
			last.Challenge,
			rotated.Challenge,
		)
	}
}

func wholeResultFor(set protocol.ChallengeDispatch) *protocol.ChallengeResult {
	res := &protocol.ChallengeResult{Challenge: set.Challenge, Model: set.Model}
	for _, p := range set.Probes {
		res.Probes = append(res.Probes, protocol.ProbeResult{
			Probe:        p.ID,
			FinishReason: "stop",
			UsageReport: protocol.UsageReport{
				PromptTokens: 5,
				OutputTokens: 1,
			},
		})
	}
	return res
}

func TestDispatchedSetVerifies(t *testing.T) {
	priv, pub := testKey(t)
	st := openFixture(t, fixtureDoc(), priv)
	clock := &fakeClock{t: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)}
	sched := New(
		SchedulerConfig{
			Store:       st,
			Interval:    time.Hour,
			RotateEvery: 24 * time.Hour,
			Now:         clock.Now,
		},
	)
	h := newFakeHub(nodeAt("n_a", protocol.NodeStateActive, true, "m-q4"))
	sched.Attach(h)
	sched.tick()

	d := *h.sent["n_a"][0]
	if err := catalog.VerifyChallenge(&d, pub); err != nil {
		t.Fatalf("the dispatched set does not verify: %v", err)
	}
}

type fakeProfiles struct {
	refs    map[string]protocol.ChallengeReference
	band    catalog.Band
	hasBand bool
}

func (f *fakeProfiles) References(
	model string,
) (map[string]protocol.ChallengeReference, bool) {
	return f.refs, true
}

func (f *fakeProfiles) Band(
	string,
) (catalog.Band, bool) {
	return f.band, f.hasBand
}

func banded(sched *Scheduler, refs map[string]protocol.ChallengeReference) {
	sched.cfg.Profiles = &fakeProfiles{refs: refs, band: gguf, hasBand: true}
}

func TestReferencelessProbesJudgeStructurally(t *testing.T) {
	sched, _ := newTestScheduler(t)

	banded(sched, map[string]protocol.ChallengeReference{
		"p_canary": {Probe: "p_canary", Canary: "gamma"},
	})
	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)
	for i := range res.Probes {
		if res.Probes[i].Probe == "p_canary" {
			res.Probes[i].Text = "gamma"
		}
	}
	sched.OnResult("n_a", res)
	if !sched.Passing("n_a", "m-q4") {
		t.Error("a reference-bearing canary matched and the set still failed")
	}
}

func TestCanaryMismatchFailsTheSet(t *testing.T) {
	sched, _ := newTestScheduler(t)
	banded(sched, map[string]protocol.ChallengeReference{
		"p_canary": {Probe: "p_canary", Canary: "gamma"},
	})
	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)
	for i := range res.Probes {
		if res.Probes[i].Probe == "p_canary" {
			res.Probes[i].Text = "delta"
		}
	}
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("a wrong canary answer passed the band")
	}
}

func TestLogprobProfileJudgedWithinBand(t *testing.T) {
	sched, _ := newTestScheduler(t)
	banded(sched, map[string]protocol.ChallengeReference{
		"p_profile": {
			Probe:    "p_profile",
			Logprobs: []float64{-0.31, -0.08, -1.02},
		},
	})
	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)
	for i := range res.Probes {
		if res.Probes[i].Probe == "p_profile" {
			res.Probes[i].Logprobs = lp(-0.35, -0.10, -0.98)
		}
	}
	sched.OnResult("n_a", res)
	if !sched.Passing("n_a", "m-q4") {
		t.Error("a capture within the band failed")
	}

	set, _ = sched.cfg.Store.Current("m-q4")
	res = wholeResultFor(set)
	for i := range res.Probes {
		if res.Probes[i].Probe == "p_profile" {
			res.Probes[i].Logprobs = lp(
				-0.31,
				-0.08,
				-3.7,
			)
		}
	}
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("a capture past the per-token band passed")
	}
}

func TestReferenceWithoutBandFailsClosed(t *testing.T) {
	sched, _ := newTestScheduler(t)
	sched.cfg.Profiles = &fakeProfiles{
		refs: map[string]protocol.ChallengeReference{
			"p_canary": {Probe: "p_canary", Canary: "gamma"},
		},
		hasBand: false,
	}
	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)
	for i := range res.Probes {
		if res.Probes[i].Probe == "p_canary" {
			res.Probes[i].Text = "gamma"
		}
	}
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("an unjudgeable reference minted the rung")
	}
}

func TestResultWithDuplicateProbeIDFails(t *testing.T) {
	sched, _ := newTestScheduler(t)
	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)

	res.Probes[1] = res.Probes[0]
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("a result with a duplicated probe id passed")
	}
}

func TestResultWithUnknownProbeIDFails(t *testing.T) {
	sched, _ := newTestScheduler(t)
	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)
	res.Probes[0].Probe = "p_not_dispatched"
	sched.OnResult("n_a", res)
	if sched.Passing("n_a", "m-q4") {
		t.Error("a result with an undispatched probe id passed")
	}
}

func TestOrphanReferenceWarnsAndStructuralStillPasses(t *testing.T) {
	var buf lockedBuffer
	sched, _ := newTestScheduler(t)
	sched.log = slog.New(
		slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}),
	)
	banded(sched, map[string]protocol.ChallengeReference{
		"p_canary": {Probe: "p_canary", Canary: "gamma"},
		"p_typo":   {Probe: "p_typo", Canary: "the founder's typo"},
	})
	h := newFakeHub(nodeAt("n_a", protocol.NodeStateActive, true, "m-q4"))
	sched.Attach(h)
	sched.tick()

	if n := strings.Count(
		buf.String(),
		"challenge reference names a probe the set does not dispatch",
	); n != 1 {
		t.Fatalf("the orphan reference warned %d times in one tick, want 1", n)
	}
	if !strings.Contains(buf.String(), "p_typo") {
		t.Error("the warning does not name the typo'd probe id")
	}

	set, _ := sched.cfg.Store.Current("m-q4")
	res := wholeResultFor(set)
	for i := range res.Probes {
		if res.Probes[i].Probe == "p_canary" {
			res.Probes[i].Text = "gamma"
		}
	}
	sched.OnResult("n_a", res)
	if !sched.Passing("n_a", "m-q4") {
		t.Error("a clean answer failed because an orphan reference existed")
	}
}

func TestCleanKeyWarnsNothing(t *testing.T) {
	var buf lockedBuffer
	sched, _ := newTestScheduler(t)
	sched.log = slog.New(
		slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}),
	)
	banded(sched, map[string]protocol.ChallengeReference{
		"p_canary":  {Probe: "p_canary", Canary: "gamma"},
		"p_profile": {Probe: "p_profile", Logprobs: []float64{-0.31}},
	})
	h := newFakeHub(nodeAt("n_a", protocol.NodeStateActive, true, "m-q4"))
	sched.Attach(h)
	sched.tick()

	if n := strings.Count(
		buf.String(),
		"challenge reference names a probe",
	); n != 0 {
		t.Errorf("a clean answer key warned %d times, want 0", n)
	}
}

// lockedBuffer is the log sink; OnResult runs on session goroutines,
// and the scheduler's own goroutine writes the tick's warnings.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewFillsDefaults(t *testing.T) {
	sched := New(SchedulerConfig{})
	if sched.cfg.Interval <= 0 || sched.cfg.RotateEvery <= 0 ||
		sched.cfg.Now == nil {
		t.Fatalf("defaults not filled: %+v", sched.cfg)
	}
}

// TestRunTicksUntilCanceled: the loop's own life — a hub with no
// nodes ticks harmlessly, and the cancel ends it.
func TestRunTicksUntilCanceled(t *testing.T) {
	sched, clock := newTestScheduler(t)
	sched.Attach(newFakeHub())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.Run(ctx)
	}()
	clock.advance(2 * time.Hour)
	// Let Run reach its wait before the cancel lands.
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not end on cancel")
	}
}

// TestTickSkipsEmptyAndDuplicateSlots: a capacity naming an empty
// model id or a repeat dispatches once, not twice.
func TestTickSkipsEmptyAndDuplicateSlots(t *testing.T) {
	sched, clock := newTestScheduler(t)
	fh := newFakeHub(nodeAt(
		"n_dup", protocol.NodeStateActive, true, "", "m-q4", "m-q4",
	))
	sched.Attach(fh)
	clock.advance(2 * time.Hour)
	sched.tick()
	if got := len(fh.sent["n_dup"]); got != 1 {
		t.Fatalf("dispatches = %d, want 1", got)
	}
}

// failingHub refuses every send.
type failingHub struct{ nodes []hub.Node }

func (failingHub) Send(context.Context, string, protocol.Message) error {
	return errors.New("dispatch refused")
}
func (f failingHub) Nodes() []hub.Node { return f.nodes }

func TestTickReportsAFailingSend(t *testing.T) {
	sched, clock := newTestScheduler(t)
	sched.Attach(failingHub{
		nodes: []hub.Node{nodeAt(
			"n_x", protocol.NodeStateActive, true, "m-q4",
		)},
	})
	clock.advance(2 * time.Hour)
	sched.tick()
}

// TestRunWithoutHubTicksAndEnds: a scheduler with a millisecond
// interval and no hub ticks harmlessly, and the cancel ends it.
func TestRunWithoutHubTicksAndEnds(t *testing.T) {
	priv, _ := testKey(t)
	st := openFixture(t, fixtureDoc(), priv)
	sched := New(SchedulerConfig{
		Store: st, Interval: time.Millisecond,
		RotateEvery: time.Hour,
		Now:         time.Now,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.Run(ctx)
	}()
	// Let Run reach its wait before the cancel lands.
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not end on cancel")
	}
}
