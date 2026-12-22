package credstore_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
)

func openLedger(t *testing.T) *ledger.Store {
	t.Helper()
	s, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMemberTokensRoundTrip(t *testing.T) {
	led := openLedger(t)
	s := credstore.NewMemberTokens(led)

	tok, err := s.Issue("cy")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if member, ok := s.Lookup(tok); !ok || member != "cy" {
		t.Fatalf("Lookup = %q %v; want cy true", member, ok)
	}
	if _, ok := s.Lookup(""); ok {
		t.Fatal("empty token authenticated")
	}
	if err := s.Revoke(tok); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := s.Lookup(tok); ok {
		t.Fatal("revoked token still answers")
	}
	if err := s.Revoke(tok); err == nil {
		t.Fatal("revoke of unknown token succeeded")
	}
}

func TestMemberTokensSweep(t *testing.T) {
	led := openLedger(t)
	s := credstore.NewMemberTokens(led)
	if _, err := s.Issue("cy"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Issue("cy"); err != nil {
		t.Fatal(err)
	}
	n, err := s.RevokeMember("cy")
	if err != nil || n != 2 {
		t.Fatalf("RevokeMember = %d %v; want 2 nil", n, err)
	}
}

func TestAPIKeysRoundTrip(t *testing.T) {
	led := openLedger(t)
	s := credstore.NewAPIKeys(led)

	tok, err := s.Issue("cy", "pi")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if member, label, ok := s.Lookup(tok); !ok ||
		member != "cy" || label != "pi" {
		t.Fatalf("Lookup = %q %q %v; want cy pi true", member, label, ok)
	}
	if n, err := s.RevokeLabeled("cy", "pi"); err != nil || n != 1 {
		t.Fatalf("RevokeLabeled = %d %v; want 1 nil", n, err)
	}
	if _, _, ok := s.Lookup(tok); ok {
		t.Fatal("revoked key still answers")
	}
}

func TestNodeTokensLifecycle(t *testing.T) {
	led := openLedger(t)
	var s *credstore.NodeTokens = credstore.NewNodeTokens(led)
	var _ identity.Store = s

	if err := s.Mint("n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	tok, member, ok := s.Lookup("n_1")
	if !ok || tok != "ntok_a" || member != "" {
		t.Fatalf("Lookup = %q %q %v; want ntok_a '' true", tok, member, ok)
	}
	if err := s.Bind("n_1", "cy"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := s.Mint("n_1", "ntok_b"); err != nil {
		t.Fatalf("re-Mint: %v", err)
	}
	tok, member, ok = s.Lookup("n_1")
	if !ok || tok != "ntok_b" || member != "cy" {
		t.Fatalf("re-mint lost the binding: %q %q %v", tok, member, ok)
	}
	if err := s.Bind("n_ghost", "cy"); err == nil {
		t.Fatal("bind of unknown node succeeded")
	}
	if err := s.Revoke("n_ghost"); err == nil {
		t.Fatal("revoke of unknown node succeeded")
	}
	if err := s.Mint("n_2", "ntok_c"); err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil || len(list) != 2 || list[0].NodeID != "n_1" {
		t.Fatalf("List = %+v %v; want n_1 first", list, err)
	}
	if n, err := s.RevokeMember("cy"); err != nil || n != 1 {
		t.Fatalf("RevokeMember = %d %v; want 1 nil", n, err)
	}
}

func TestImportSeedsAndIsIdempotent(t *testing.T) {
	led := openLedger(t)
	dir := t.TempDir()
	mt := filepath.Join(dir, "member-tokens.json")
	ak := filepath.Join(dir, "api-keys.json")
	nt := filepath.Join(dir, "tokens.json")
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(mt, `{"aaa":{"member":"cy","issued":"2026-01-01T00:00:00Z"}}`)
	write(ak, `{"bbb":{"member":"cy","label":"pi"}}`)
	write(nt, `{"n_1":{"token":"ntok_a"},"n_2":{"token":"ntok_b","member":"cy"}}`)

	if n, err := credstore.ImportMemberTokensFile(led, mt); err != nil || n != 1 {
		t.Fatalf("import member tokens = %d %v", n, err)
	}
	if n, err := credstore.ImportAPIKeysFile(led, ak); err != nil || n != 1 {
		t.Fatalf("import api keys = %d %v", n, err)
	}
	if n, err := credstore.ImportNodeTokensFile(led, nt); err != nil || n != 2 {
		t.Fatalf("import nodes = %d %v", n, err)
	}
	flat := filepath.Join(dir, "flat.json")
	write(flat, `{"n_3":"ntok_c"}`)
	if n, err := credstore.ImportNodeTokensFile(led, flat); err != nil || n != 1 {
		t.Fatalf("import flat nodes = %d %v", n, err)
	}

	// The seeded hashes answer: the member_tokens row's hash is
	// the file's key itself, checked by count below.
	var one int
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM member_tokens WHERE member = 'cy'`,
	).Scan(&one); err != nil || one != 1 {
		t.Fatalf("member_tokens rows = %d %v; want 1", one, err)
	}
	tok, m, ok := credstore.NewNodeTokens(led).Lookup("n_2")
	if !ok || tok != "ntok_b" || m != "cy" {
		t.Fatalf("node n_2 = %q %q %v", tok, m, ok)
	}

	// A second import changes nothing: the store holds the rows.
	if n, err := credstore.ImportMemberTokensFile(led, mt); err != nil {
		t.Fatal(err)
	} else if n != 1 {
		t.Fatalf("re-import count = %d", n)
	}
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM member_tokens`,
	).Scan(&one); err != nil || one != 1 {
		t.Fatalf("rows after re-import = %d %v; want 1", one, err)
	}
}
