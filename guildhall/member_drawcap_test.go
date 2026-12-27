package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestMemberDrawCapCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob", "carol"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("ensure %s: %v", m, err)
		}
	}
	defer led.Close()

	code, _, _ := execGuildhall(t, "member", "draw-cap",
		"alice", "500",
		"--reason", "the assembly's decision", "--ledger", path)
	if code != 0 {
		t.Fatalf("draw-cap exit = %d, want 0", code)
	}
	caps, _ := led.DrawCaps(ctx)
	if len(caps) != 1 || caps[0].Member != "alice" || caps[0].Cap != 500 ||
		caps[0].Decided == "" {
		t.Fatalf("caps = %+v, want alice at 500 with a decision stamp", caps)
	}
	events, _ := led.Events(ctx, "alice")
	if len(events) != 1 || events[0].Kind != ledger.EventDrawCapSet ||
		events[0].Detail != "the assembly's decision" {
		t.Fatalf("alice events = %+v, want the recorded decision", events)
	}

	code, _, errOut := execGuildhall(t, "member", "draw-cap",
		"bob", "0",
		"--reason", "bob's key was compromised", "--ledger", path)
	if code != 0 {
		t.Fatalf("opt-out draw-cap exit = %d, want 0", code)
	}
	if !strings.Contains(errOut, "opted out") {
		t.Errorf("stderr %q does not report the opt-out", errOut)
	}
	caps, _ = led.DrawCaps(ctx)
	for _, c := range caps {
		if c.Member == "bob" && c.Cap != 0 {
			t.Errorf("bob cap = %d, want 0 — cap 0 is the opt-out", c.Cap)
		}
	}

	code, _, _ = execGuildhall(t, "member", "draw-cap",
		"--ledger", path, "--reason", "flags first",
		"carol", "250")
	if code != 0 {
		t.Fatalf("flags-first draw-cap exit = %d, want 0", code)
	}
	caps, _ = led.DrawCaps(ctx)
	for _, c := range caps {
		if c.Member == "carol" && c.Cap != 250 {
			t.Errorf("carol cap = %d, want 250 — flags-first ordering", c.Cap)
		}
	}

	if exit, _, _ := execGuildhall(t, "member", "draw-cap",
		"alice", "500", "bob",
		"--reason", "x", "--ledger", path,
	); exit != 2 {
		t.Errorf("stray-word draw-cap exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "member", "draw-cap",
		"alice", "500", "--ledger", path,
	); exit != 2 {
		t.Errorf("reasonless draw-cap exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "member", "draw-cap",
		"alice", "lots",
		"--reason", "x", "--ledger", path,
	); exit != 2 {
		t.Errorf("non-numeric cap exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "member", "draw-cap",
		"dave", "500", "--reason", "x", "--ledger", path,
	); exit != 1 {
		t.Errorf("unknown-member draw-cap exit = %d, want 1", exit)
	}
}
