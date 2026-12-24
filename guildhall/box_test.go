package main

// The founder's box verb end to end (#264): one verb, one ledger —
// the depth prints, and the usage refusals (no ledger, a stray word)
// are loud, not silent.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestBoxCLI(t *testing.T) {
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
	// Alice earns 50, then gifts 30 into the box: the depth is the
	// plain journal projection, no special read.
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Gift(
		"alice", ledger.BoxMember, 30, "sweep", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// No ledger named is a usage refusal.
	if exit := runBox(discardLog(), []string{}); exit != 2 {
		t.Fatalf("no-ledger box exit = %d, want 2", exit)
	}
	// A stray word is a usage refusal too: the verb takes no
	// positionals.
	if exit := runBox(
		discardLog(), []string{"extra", "--ledger", path},
	); exit != 2 {
		t.Fatalf("positional box exit = %d, want 2", exit)
	}

	out := captureOutput(t, func() {
		if exit := runBox(discardLog(), []string{"--ledger", path}); exit != 0 {
			t.Fatalf("box exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "the common box") ||
		!strings.Contains(out, "30 groats") {
		t.Fatalf("box output %q lacks the depth", out)
	}
}
