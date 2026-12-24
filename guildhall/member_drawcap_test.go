package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestMemberDrawCapCLI pins the assembly's draw-cap decision on the
// CLI: the cap row and the member event are the record, cap 0 is an
// opt-out, and a malformed decision is refused rather than guessed.
func TestMemberDrawCapCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob", "carol"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	defer led.Close()

	// The decision: a cap and the reason, both recorded.
	captureOutput(t, func() {
		if exit := runMember(discardLog(), []string{
			"draw-cap", "alice", "500",
			"--reason", "the assembly's decision", "--ledger", path,
		}); exit != 0 {
			t.Fatalf("draw-cap exit = %d, want 0", exit)
		}
	})
	caps, _ := led.DrawCaps()
	if len(caps) != 1 || caps[0].Member != "alice" || caps[0].Cap != 500 ||
		caps[0].Decided == "" {
		t.Fatalf("caps = %+v, want alice at 500 with a decision stamp", caps)
	}
	events, _ := led.Events("alice")
	if len(events) != 1 || events[0].Kind != ledger.EventDrawCapSet ||
		events[0].Detail != "the assembly's decision" {
		t.Fatalf("alice events = %+v, want the recorded decision", events)
	}

	// Cap 0 is an opt-out: the row stands, the message says so.
	out := captureOutput(t, func() {
		if exit := runMember(captureLog(), []string{
			"draw-cap", "bob", "0",
			"--reason", "bob's key was compromised", "--ledger", path,
		}); exit != 0 {
			t.Fatalf("opt-out draw-cap exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "opted out") {
		t.Errorf("output %q does not report the opt-out", out)
	}
	caps, _ = led.DrawCaps()
	for _, c := range caps {
		if c.Member == "bob" && c.Cap != 0 {
			t.Errorf("bob cap = %d, want 0 — cap 0 is the opt-out", c.Cap)
		}
	}

	// The member and the cap may follow the flags: a flags-first
	// ordering lands the same decision.
	captureOutput(t, func() {
		if exit := runMember(discardLog(), []string{
			"draw-cap", "--ledger", path, "--reason", "flags first",
			"carol", "250",
		}); exit != 0 {
			t.Fatalf("flags-first draw-cap exit = %d, want 0", exit)
		}
	})
	caps, _ = led.DrawCaps()
	for _, c := range caps {
		if c.Member == "carol" && c.Cap != 250 {
			t.Errorf("carol cap = %d, want 250 — flags-first ordering", c.Cap)
		}
	}

	// A stray word is a refusal, not a silent ignore: the verb names
	// one member and one cap.
	if exit := runMember(discardLog(), []string{
		"draw-cap", "alice", "500", "bob",
		"--reason", "x", "--ledger", path,
	}); exit != 2 {
		t.Errorf("stray-word draw-cap exit = %d, want 2", exit)
	}
	// A missing reason is not a decision: the verb refuses.
	if exit := runMember(discardLog(), []string{
		"draw-cap", "alice", "500", "--ledger", path,
	}); exit != 2 {
		t.Errorf("reasonless draw-cap exit = %d, want 2", exit)
	}
	// The cap is a whole number of groats, not a word.
	if exit := runMember(discardLog(), []string{
		"draw-cap", "alice", "lots",
		"--reason", "x", "--ledger", path,
	}); exit != 2 {
		t.Errorf("non-numeric cap exit = %d, want 2", exit)
	}
	// An unknown member refuses loudly: nothing is recorded.
	if exit := runMember(discardLog(), []string{
		"draw-cap", "dave", "500", "--reason", "x", "--ledger", path,
	}); exit != 1 {
		t.Errorf("unknown-member draw-cap exit = %d, want 1", exit)
	}
}
