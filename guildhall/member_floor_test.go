package main

// The founder's member floor verb (#261): the assembly's number,
// typed by the founder, lands in the ledger — no more raw SQL to move
// a member's floor. And the list surface shows the flag the gate
// writes, so the founder sees who is stuck.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestMemberFloorCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}

	// The floor lands, and the number the gate reads changes with it.
	out := captureOutput(t, func() {
		if exit := runMember([]string{
			"floor", "alice", "--groats", "-500", "--ledger", path,
		}); exit != 0 {
			t.Fatalf("floor exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "-500") {
		t.Fatalf("floor output %q lacks the new number", out)
	}
	if g, ok, err := led.Floor("alice"); err != nil || !ok || g != -500 {
		t.Fatalf("Floor(alice) = %d, %v, %v; want -500, true, nil", g, ok, err)
	}

	// A floor of zero is legal and must be settable — the flag's
	// default of 0 cannot stand in for "not given".
	if exit := runMember([]string{
		"floor", "alice", "--groats", "0", "--ledger", path,
	}); exit != 0 {
		t.Fatalf("floor 0 exit = %d, want 0", exit)
	}
	if g, _, _ := led.Floor("alice"); g != 0 {
		t.Fatalf("Floor after zero = %d; want 0", g)
	}

	// Missing --groats is a usage error, not a silent zero.
	if exit := runMember([]string{
		"floor", "alice", "--ledger", path,
	}); exit != 2 {
		t.Fatalf("floor without --groats exit = %d, want 2", exit)
	}

	// A floor above zero is refused by the store.
	if exit := runMember([]string{
		"floor", "alice", "--groats", "100", "--ledger", path,
	}); exit != 1 {
		t.Fatalf("positive floor exit = %d, want 1", exit)
	}

	// A floor on a ghost member is refused by the store's foreign key.
	if exit := runMember([]string{
		"floor", "ghost", "--groats", "-500", "--ledger", path,
	}); exit != 1 {
		t.Fatalf("ghost floor exit = %d, want 1", exit)
	}
}

func TestMemberListFlagsFloorExhausted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := led.FlagFloorExhausted(
		"alice", "balance 0, floor -2000",
	); err != nil {
		t.Fatalf("FlagFloorExhausted: %v", err)
	}

	out := captureOutput(t, func() {
		if exit := runMember([]string{"list", "--ledger", path}); exit != 0 {
			t.Fatalf("list exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "floor exhausted") {
		t.Fatalf("list output %q lacks the floor-exhausted flag", out)
	}
}

// TestMemberFloorClearsExhaustedFlag pins #261's remedy loop: the
// gate flags a stuck member, the founder moves the floor, and the
// move — a floor_set member event — stands between the flag and the
// marker, clearing it. Without that event the marker would read
// "floor exhausted" forever, present tense, after the decision that
// answers it.
func TestMemberFloorClearsExhaustedFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := led.FlagFloorExhausted(
		"alice", "balance 0, floor -2000",
	); err != nil {
		t.Fatalf("FlagFloorExhausted: %v", err)
	}
	out := captureOutput(t, func() {
		if exit := runMember([]string{"list", "--ledger", path}); exit != 0 {
			t.Fatalf("list exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "floor exhausted") {
		t.Fatalf("list output %q lacks the flag before the remedy", out)
	}
	if exit := runMember([]string{
		"floor", "alice", "--groats", "-5000", "--ledger", path,
	}); exit != 0 {
		t.Fatalf("floor exit = %d, want 0", exit)
	}
	out = captureOutput(t, func() {
		if exit := runMember([]string{"list", "--ledger", path}); exit != 0 {
			t.Fatalf("list exit = %d, want 0", exit)
		}
	})
	if strings.Contains(out, "floor exhausted") {
		t.Fatalf("list output %q still shows the flag after the remedy", out)
	}
}
