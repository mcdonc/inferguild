package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestReverseCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 500, Kind: "spend",
		Job: "j_1", Node: "n_1", Model: "m1",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if exit, _, _ := execGuildhall(t, "reverse", "j_1"); exit != 2 {
		t.Fatalf("no-ledger reverse exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "reverse",
		"--ledger", path,
	); exit != 2 {
		t.Fatalf("no-job reverse exit = %d, want 2", exit)
	}

	code, out, _ := execGuildhall(t, "reverse", "j_1", "--ledger", path)
	if code != 0 {
		t.Fatalf("reverse exit = %d, want 0", code)
	}
	if !strings.Contains(out, "reversal recorded") {
		t.Errorf("reverse output %q lacks the confirmation", out)
	}

	code, _, errOut := execGuildhall(t, "reverse", "j_1", "--ledger", path)
	if code != 1 {
		t.Errorf("second reverse exit = %d, want 1", code)
	}
	if !strings.Contains(errOut, "already reversed") {
		t.Errorf("second reverse stderr %q lacks the reason", errOut)
	}
}
