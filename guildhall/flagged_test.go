package main

// The founder's review queue end to end (#339): "guildhall flagged"
// lists the sharpened jobs and leaves the unflagged out, the empty
// queue says so, and the usage refusals are loud.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestFlaggedCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if err := led.InsertMetered(ledger.Metered{
		Job: "j_1", Member: "alice", Node: "n_1", Model: "m1",
		Output: 1500, Sharpened: true,
	}); err != nil {
		t.Fatalf("InsertMetered j_1: %v", err)
	}
	if err := led.InsertMetered(ledger.Metered{
		Job: "j_2", Member: "alice", Node: "n_1", Model: "m1",
		Output: 100, Sharpened: false,
	}); err != nil {
		t.Fatalf("InsertMetered j_2: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// No ledger named is a usage refusal.
	if exit, _, _ := execGuildhall(t, "flagged"); exit != 2 {
		t.Fatalf("no-ledger flagged exit = %d, want 2", exit)
	}
	// A stray word is a usage refusal: the verb takes no positionals.
	if exit, _, _ := execGuildhall(t, "flagged",
		"extra", "--ledger", path,
	); exit != 2 {
		t.Fatalf("positional flagged exit = %d, want 2", exit)
	}

	code, out, _ := execGuildhall(t, "flagged", "--ledger", path)
	if code != 0 {
		t.Fatalf("flagged exit = %d, want 0", code)
	}
	if !strings.Contains(out, "1 flagged job") {
		t.Errorf("flagged output %q lacks the count", out)
	}
	if !strings.Contains(out, "j_1") {
		t.Errorf("flagged output %q lacks the flagged job", out)
	}
	if strings.Contains(out, "j_2") {
		t.Errorf("flagged output %q lists the unflagged job", out)
	}
}

func TestFlaggedCLIEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	code, out, _ := execGuildhall(t, "flagged", "--ledger", path)
	if code != 0 {
		t.Fatalf("flagged exit = %d, want 0", code)
	}
	if !strings.Contains(out, "no flagged jobs") {
		t.Errorf("empty flagged output %q lacks the message", out)
	}
}
