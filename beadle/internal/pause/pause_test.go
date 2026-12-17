package pause_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/beadle/internal/pause"
)

// TestManualPauseLifecycle pins the member's half of #22: pause
// moves active→manual, a second pause is a no-op, resume returns to
// active, and resume while active is a no-op.
func TestManualPauseLifecycle(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	if a.Kind() != pause.KindActive || a.Paused() {
		t.Fatal("new authority is not active")
	}
	if !a.Pause("beadle pause requested") {
		t.Fatal("pause from active should transition")
	}
	if a.Kind() != pause.KindManual || !a.Paused() {
		t.Fatalf("kind %v after pause", a.Kind())
	}
	if a.Reason() != "beadle pause requested" {
		t.Fatalf("reason %q", a.Reason())
	}
	if a.Pause("again") {
		t.Fatal("second manual pause should be a no-op")
	}
	if !a.Resume() {
		t.Fatal("resume from manual pause should transition")
	}
	if a.Kind() != pause.KindActive || a.Paused() {
		t.Fatalf("kind %v after resume", a.Kind())
	}
	if a.Resume() {
		t.Fatal("resume while active should be a no-op")
	}
}

// TestAutoPauseAutoResume pins the probe's half: AutoPause works
// from active only, AutoResume lifts an auto pause.
func TestAutoPauseAutoResume(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	if !a.AutoPause("ttft collapse") {
		t.Fatal("auto-pause from active should transition")
	}
	if a.Kind() != pause.KindAuto {
		t.Fatalf("kind %v", a.Kind())
	}
	if a.AutoPause("again") {
		t.Fatal("auto-pause while paused should be a no-op")
	}
	if !a.AutoResume() {
		t.Fatal("auto-resume from auto pause should transition")
	}
	if a.Paused() {
		t.Fatal("auto-resume should leave active")
	}
	if a.AutoResume() {
		t.Fatal("auto-resume while active should be a no-op")
	}
}

// TestManualPauseIsSticky is the acceptance the issue names: probe
// recovery must not lift a manual pause. AutoResume refuses the
// manual kind; only Resume ends it.
func TestManualPauseIsSticky(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	a.Pause("member said stop")
	for i := 0; i < 3; i++ {
		if a.AutoResume() {
			t.Fatal("auto-resume lifted a manual pause")
		}
		if !a.Paused() {
			t.Fatal("manual pause did not survive probe recovery")
		}
	}
	if !a.Resume() {
		t.Fatal("resume should end a manual pause")
	}
}

// TestManualUpgradesAuto pins the override: a member's pause during
// a probe pause turns the stop sticky — the recovery that would
// have lifted the auto pause must not lift the manual one.
func TestManualUpgradesAuto(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	a.AutoPause("ttft collapse")
	if !a.Pause("member said stop") {
		t.Fatal("manual pause should upgrade an auto pause")
	}
	if a.Kind() != pause.KindManual {
		t.Fatalf("kind %v after upgrade", a.Kind())
	}
	if a.AutoResume() {
		t.Fatal("auto-resume lifted a manual pause upgraded from auto")
	}
	if !a.Resume() {
		t.Fatal("resume should end the upgraded pause")
	}
}

// TestResumeLiftsAuto pins the CLI's reach: `beadle resume` ends an
// auto pause too — the member said serve, and the probe's next
// reading, not a cooldown, decides what follows.
func TestResumeLiftsAuto(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	a.AutoPause("ttft collapse")
	if !a.Resume() {
		t.Fatal("resume should end an auto pause")
	}
	if a.Paused() {
		t.Fatal("resume left the node paused")
	}
}

// TestEffectsRunOnTransition pins the wiring shape main uses: the
// effects see the new kind and the reason, run before the call
// returns, and run only for accepted transitions.
func TestEffectsRunOnTransition(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	var calls []string
	a.SetEffects(func(to pause.Kind, reason string) {
		calls = append(calls, to.String()+":"+reason)
	})
	a.Pause("member said stop")
	a.Pause("again")             // no-op: no effect
	a.AutoPause("ttft collapse") // refused while paused: no effect
	a.AutoResume()               // refused while manual: no effect
	a.Resume()
	want := []string{"manual:member said stop", "active:"}
	if len(calls) != len(want) {
		t.Fatalf("effects calls %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("effects call %d = %q, want %q", i, calls[i], want[i])
		}
	}
}

// TestChangesPoked pins the on-change poke: every accepted
// transition lands a token; refused transitions land none.
func TestChangesPoked(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	select {
	case <-a.Changes():
		t.Fatal("active authority poked a change")
	default:
	}
	a.Pause("one")
	if _, ok := <-a.Changes(); !ok {
		t.Fatal("no poke after pause")
	}
	a.Pause("two") // no-op
	select {
	case <-a.Changes():
		t.Fatal("no-op transition poked a change")
	default:
	}
	a.Resume()
	if _, ok := <-a.Changes(); !ok {
		t.Fatal("no poke after resume")
	}
}

// TestTransitionsSerialize pins the lock's point: a transition
// blocks while another's effects run, so pause's drain and a racing
// resume's restart cannot interleave.
func TestTransitionsSerialize(t *testing.T) {
	a := pause.New(slog.New(slog.DiscardHandler))
	inEffects := make(chan struct{})
	release := make(chan struct{})
	a.SetEffects(func(to pause.Kind, reason string) {
		if to == pause.KindManual {
			close(inEffects)
			<-release
		}
	})
	done := make(chan struct{})
	go func() {
		a.Pause("one")
		close(done)
	}()
	<-inEffects
	resumed := make(chan struct{})
	go func() {
		a.Resume()
		close(resumed)
	}()
	select {
	case <-done:
		t.Fatal("pause finished while its effects still ran")
	case <-resumed:
		t.Fatal("resume ran during pause's effects")
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	<-done
	<-resumed
	if a.Paused() {
		t.Fatal("resume lost the race it was forced to wait for")
	}
}
