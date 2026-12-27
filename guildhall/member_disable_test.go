package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestMemberDisableCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	memberTokens := credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	nodes := credstore.NewNodeTokens(led)

	if _, err := memberTokens.Issue(ctx, "alice"); err != nil {
		t.Fatalf("seed alice token: %v", err)
	}
	bobToken, err := memberTokens.Issue(ctx, "bob")
	if err != nil {
		t.Fatalf("seed bob token: %v", err)
	}
	aliceTok1, err := apiKeys.Issue(ctx, "alice", "laptop-openai")
	if err != nil {
		t.Fatalf("seed alice key: %v", err)
	}
	aliceTok2, err := apiKeys.Issue(ctx, "alice", "phone")
	if err != nil {
		t.Fatalf("seed alice key 2: %v", err)
	}
	bobTok, err := apiKeys.Issue(ctx, "bob", "laptop-openai")
	if err != nil {
		t.Fatalf("seed bob key: %v", err)
	}
	if err := nodes.Mint(ctx, "n_alice", "ntok_alice"); err != nil {
		t.Fatalf("seed alice node: %v", err)
	}
	if err := nodes.Bind(ctx, "n_alice", "alice"); err != nil {
		t.Fatalf("bind alice node: %v", err)
	}
	if err := nodes.Mint(ctx, "n_bob", "ntok_bob"); err != nil {
		t.Fatalf("seed bob node: %v", err)
	}
	if err := nodes.Bind(ctx, "n_bob", "bob"); err != nil {
		t.Fatalf("bind bob node: %v", err)
	}

	if exit, _, _ := execGuildhall(t, "member", "disable",
		"carol", "--ledger", path,
	); exit != 1 {
		t.Fatalf("unknown-member disable exit = %d, want 1", exit)
	}

	code, out, errOut := execGuildhall(t, "member", "disable",
		"alice", "--ledger", path)
	if code != 0 {
		t.Fatalf("disable exit = %d, want 0", code)
	}
	for _, want := range []string{
		"member disabled", "tokens=1", "api_keys=2", "nodes=1",
	} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("disable stderr %q lacks %q", errOut, want)
		}
	}
	if !strings.Contains(out, "guild attach") {
		t.Fatalf("disable output %q does not tell the node story", out)
	}

	if _, ok := memberTokens.Lookup(ctx, bobToken); !ok {
		t.Fatal("bob token died with the sweep")
	}
	if m, ok := memberTokens.Lookup(ctx, bobToken); !ok || m != "bob" {
		t.Fatalf("bob token lookup = %q, %v; want bob, true", m, ok)
	}
	if _, _, ok, _ := apiKeys.Lookup(ctx, aliceTok1); ok {
		t.Fatal("alice's key still resolves")
	}
	if _, _, ok, _ := apiKeys.Lookup(ctx, aliceTok2); ok {
		t.Fatal("alice's second key still resolves")
	}
	if m, _, ok, _ := apiKeys.Lookup(ctx, bobTok); !ok || m != "bob" {
		t.Fatalf("bob key lookup = %q, %v; want bob, true", m, ok)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_alice"); ok {
		t.Fatal("alice's node still resolves")
	}
	if _, m, ok, _ := nodes.Lookup(ctx, "n_bob"); !ok || m != "bob" {
		t.Fatalf("bob node lookup = %q, %v; want bob, true", m, ok)
	}

	if err := nodes.Mint(ctx, "n_old", "ntok_old"); err != nil {
		t.Fatalf("seed flat node: %v", err)
	}
	code, _, errOut = execGuildhall(t, "member", "disable",
		"bob", "--ledger", path)
	if code != 0 {
		t.Fatalf("flat-shape disable exit = %d, want 0", code)
	}
	if !strings.Contains(errOut, "no member binding") {
		t.Fatalf("disable stderr %q lacks the flat-node note", errOut)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_old"); !ok {
		t.Fatal("the flat-shape node vanished — a sweep cannot name it, so it stays")
	}
}
