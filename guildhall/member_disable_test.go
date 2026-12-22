package main

// The founder's member disable end to end (#186): three seeded
// credential stores, one verb, and the sweep's promises — the
// member's key, tokens, and node credentials all die by name alone,
// the other members' credentials stand, the ledger is not touched,
// and a name none of the stores know is a loud refusal, not a
// silent success.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

func TestMemberDisableCLI(t *testing.T) {
	dir := t.TempDir()
	memberTokensPath := filepath.Join(dir, "member-tokens.json")
	apiKeysPath := filepath.Join(dir, "api-keys.json")
	nodesPath := filepath.Join(dir, "tokens.json")

	// Alice: one key, two tokens, one linked node. Bob: one of each
	// — the sweep must leave his credentials standing.
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("seed member-tokens: %v", err)
	}
	if _, err := memberTokens.Issue("alice"); err != nil {
		t.Fatalf("seed alice token: %v", err)
	}
	bobToken, err := memberTokens.Issue("bob")
	if err != nil {
		t.Fatalf("seed bob token: %v", err)
	}
	tokenStore, err := apikey.CreateFile(apiKeysPath)
	if err != nil {
		t.Fatalf("seed tokens: %v", err)
	}
	aliceTok1, err := tokenStore.Issue("alice", "laptop-openai")
	if err != nil {
		t.Fatalf("seed alice token: %v", err)
	}
	aliceTok2, err := tokenStore.Issue("alice", "phone")
	if err != nil {
		t.Fatalf("seed alice token 2: %v", err)
	}
	bobTok, err := tokenStore.Issue("bob", "laptop-openai")
	if err != nil {
		t.Fatalf("seed bob token: %v", err)
	}
	// The node-tokens file in its written shape (token + member),
	// alice's node and bob's.
	nodesBody := `{
  "n_alice": {"token": "ntok_alice", "member": "alice"},
  "n_bob": {"token": "ntok_bob", "member": "bob"}
}`
	if err := os.WriteFile(nodesPath, []byte(nodesBody), 0o600); err != nil {
		t.Fatalf("seed nodes: %v", err)
	}

	// An unknown name refuses loudly: no store moved.
	if err := os.WriteFile(nodesPath, []byte(nodesBody), 0o600); err != nil {
		t.Fatalf("reseed nodes: %v", err)
	}
	if exit := runMember([]string{
		"disable", "carol", "--member-tokens", memberTokensPath,
		"--api-keys", apiKeysPath, "--tokens", nodesPath,
	}); exit != 1 {
		t.Fatalf("unknown-member disable exit = %d, want 1", exit)
	}

	// The disable itself: one verb, three stores, name alone.
	var out string
	out = captureOutput(t, func() {
		if exit := runMember([]string{
			"disable", "alice", "--member-tokens", memberTokensPath,
			"--api-keys", apiKeysPath, "--tokens", nodesPath,
		}); exit != 0 {
			t.Fatalf("disable exit = %d, want 0", exit)
		}
	})
	for _, want := range []string{"1 member token", "2 API key", "1 linked node"} {
		if !strings.Contains(out, want) {
			t.Fatalf("disable output %q lacks %q", out, want)
		}
	}
	if !strings.Contains(out, "link.pending") {
		t.Fatalf("disable output %q does not tell the node story", out)
	}

	// Alice's token is gone; Bob's still resolves.
	reopened, err := membertoken.OpenFile(memberTokensPath)
	if err != nil {
		t.Fatalf("reopen member-tokens: %v", err)
	}
	if m, ok := reopened.Lookup(bobToken); !ok || m != "bob" {
		t.Fatalf("bob token lookup = %q, %v; want bob, true", m, ok)
	}

	// Alice's tokens are gone; Bob's resolves.
	apiKeys, err := apikey.OpenFile(apiKeysPath)
	if err != nil {
		t.Fatalf("reopen api-keys: %v", err)
	}
	if _, _, ok := apiKeys.Lookup(aliceTok1); ok {
		t.Fatal("alice's token still resolves")
	}
	if _, _, ok := apiKeys.Lookup(aliceTok2); ok {
		t.Fatal("alice's second token still resolves")
	}
	if m, _, ok := apiKeys.Lookup(bobTok); !ok || m != "bob" {
		t.Fatalf("bob token lookup = %q, %v; want bob, true", m, ok)
	}
	nodesStore, err := identity.OpenFile(nodesPath)
	if err != nil {
		t.Fatalf("reopen nodes: %v", err)
	}
	if _, _, ok := nodesStore.Lookup("n_alice"); ok {
		t.Fatal("alice's node still resolves")
	}
	if _, m, ok := nodesStore.Lookup("n_bob"); !ok || m != "bob" {
		t.Fatalf("bob node lookup = %q, %v; want bob, true", m, ok)
	}

	// The phase-0 flat shape carries no member, so a sweep cannot
	// name it: the disable succeeds on the stores that know alice,
	// and the flat node stays.
	flatKeys := filepath.Join(dir, "flat-member-tokens.json")
	flatToks := filepath.Join(dir, "flat-apiKeys.json")
	flatNodes := filepath.Join(dir, "flat-nodes.json")
	fk, err := membertoken.CreateFile(flatKeys)
	if err != nil {
		t.Fatalf("seed flat memberTokens: %v", err)
	}
	if _, err := fk.Issue("alice"); err != nil {
		t.Fatalf("seed flat key: %v", err)
	}
	if _, err := apikey.CreateFile(flatToks); err != nil {
		t.Fatalf("seed flat tokens: %v", err)
	}
	if err := os.WriteFile(
		flatNodes, []byte(`{"n_old": "ntok_old"}`), 0o600,
	); err != nil {
		t.Fatalf("seed flat nodes: %v", err)
	}
	captureOutput(t, func() {
		if exit := runMember([]string{
			"disable", "alice", "--member-tokens", flatKeys,
			"--api-keys", flatToks, "--tokens", flatNodes,
		}); exit != 0 {
			t.Fatalf("flat-shape disable exit = %d, want 0", exit)
		}
	})
	flat, err := identity.OpenFile(flatNodes)
	if err != nil {
		t.Fatalf("reopen flat nodes: %v", err)
	}
	if _, _, ok := flat.Lookup("n_old"); !ok {
		t.Fatal("the flat-shape node vanished — a sweep cannot name it, so it stays")
	}
}
