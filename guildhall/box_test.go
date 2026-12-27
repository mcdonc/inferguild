package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestBoxCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Gift(ctx,
		"alice", ledger.BoxMember, 30, "sweep", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if exit, _, _ := execGuildhall(t, "box"); exit != 2 {
		t.Fatalf("no-ledger box exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "box",
		"extra", "--ledger", path,
	); exit != 2 {
		t.Fatalf("positional box exit = %d, want 2", exit)
	}

	code, out, _ := execGuildhall(t, "box", "--ledger", path)
	if code != 0 {
		t.Fatalf("box exit = %d, want 0", code)
	}
	if !strings.Contains(out, "the common box") ||
		!strings.Contains(out, "30 groats") {
		t.Fatalf("box output %q lacks the depth", out)
	}
}
