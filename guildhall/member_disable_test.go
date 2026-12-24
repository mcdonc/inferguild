package main

// The founder's member disable end to end (#186, #232): one verb,
// one ledger, one transaction — the member's keys, tokens, and node
// credentials all die by name alone, the other members' credentials
// stand, and a name none of the stores know is a loud refusal, not
// a silent success.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestMemberDisableCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	memberTokens := credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	nodes := credstore.NewNodeTokens(led)

	// Alice: one token, two keys, one linked node. Bob: one of each
	// — the sweep must leave his credentials standing.
	if _, err := memberTokens.Issue("alice"); err != nil {
		t.Fatalf("seed alice token: %v", err)
	}
	bobToken, err := memberTokens.Issue("bob")
	if err != nil {
		t.Fatalf("seed bob token: %v", err)
	}
	aliceTok1, err := apiKeys.Issue("alice", "laptop-openai")
	if err != nil {
		t.Fatalf("seed alice key: %v", err)
	}
	aliceTok2, err := apiKeys.Issue("alice", "phone")
	if err != nil {
		t.Fatalf("seed alice key 2: %v", err)
	}
	bobTok, err := apiKeys.Issue("bob", "laptop-openai")
	if err != nil {
		t.Fatalf("seed bob key: %v", err)
	}
	if err := nodes.Mint("n_alice", "ntok_alice"); err != nil {
		t.Fatalf("seed alice node: %v", err)
	}
	if err := nodes.Bind("n_alice", "alice"); err != nil {
		t.Fatalf("bind alice node: %v", err)
	}
	if err := nodes.Mint("n_bob", "ntok_bob"); err != nil {
		t.Fatalf("seed bob node: %v", err)
	}
	if err := nodes.Bind("n_bob", "bob"); err != nil {
		t.Fatalf("bind bob node: %v", err)
	}

	// An unknown name refuses loudly: nothing moved.
	if exit := runMember(discardLog(), []string{
		"disable", "carol", "--ledger", path,
	}); exit != 1 {
		t.Fatalf("unknown-member disable exit = %d, want 1", exit)
	}

	// The disable itself: one verb, one ledger, name alone.
	out := captureOutput(t, func() {
		if exit := runMember(captureLog(), []string{
			"disable", "alice", "--ledger", path,
		}); exit != 0 {
			t.Fatalf("disable exit = %d, want 0", exit)
		}
	})
	for _, want := range []string{
		"member disabled", "tokens=1", "api_keys=2", "nodes=1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("disable output %q lacks %q", out, want)
		}
	}
	if !strings.Contains(out, "guild attach") {
		t.Fatalf("disable output %q does not tell the node story", out)
	}

	// Alice's credentials are gone; Bob's still resolve.
	if _, ok := memberTokens.Lookup(bobToken); !ok {
		t.Fatal("bob token died with the sweep")
	}
	if m, ok := memberTokens.Lookup(bobToken); !ok || m != "bob" {
		t.Fatalf("bob token lookup = %q, %v; want bob, true", m, ok)
	}
	if _, _, ok := apiKeys.Lookup(aliceTok1); ok {
		t.Fatal("alice's key still resolves")
	}
	if _, _, ok := apiKeys.Lookup(aliceTok2); ok {
		t.Fatal("alice's second key still resolves")
	}
	if m, _, ok := apiKeys.Lookup(bobTok); !ok || m != "bob" {
		t.Fatalf("bob key lookup = %q, %v; want bob, true", m, ok)
	}
	if _, _, ok := nodes.Lookup("n_alice"); ok {
		t.Fatal("alice's node still resolves")
	}
	if _, m, ok := nodes.Lookup("n_bob"); !ok || m != "bob" {
		t.Fatalf("bob node lookup = %q, %v; want bob, true", m, ok)
	}

	// The phase-0 flat shape carries no member, so a sweep cannot
	// name it: the disable succeeds on what knows bob, the note
	// names the flat node, and the node stays.
	if err := nodes.Mint("n_old", "ntok_old"); err != nil {
		t.Fatalf("seed flat node: %v", err)
	}
	out = captureOutput(t, func() {
		if exit := runMember(captureLog(), []string{
			"disable", "bob", "--ledger", path,
		}); exit != 0 {
			t.Fatalf("flat-shape disable exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "no member binding") {
		t.Fatalf("disable output %q lacks the flat-node note", out)
	}
	if _, _, ok := nodes.Lookup("n_old"); !ok {
		t.Fatal("the flat-shape node vanished — a sweep cannot name it, so it stays")
	}
}
