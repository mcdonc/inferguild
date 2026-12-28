package identity_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/identity"
)

// The stores' fault paths (issue #438): the fresh map's lazy mint,
// the bind and revoke validations, the member sweep, and a corrupt
// file's refusals across every read and write.

func TestMapMintsIntoAFreshStore(t *testing.T) {
	ctx := context.Background()
	s := &identity.Map{}
	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("mint into a fresh map: %v", err)
	}
	if tok, member, ok, _ := s.Lookup(ctx, "n_1"); !ok ||
		tok != "ntok_a" || member != "" {
		t.Fatalf("lookup = %q, %q, %v; want the mint, unbound",
			tok, member, ok)
	}
	if err := s.Bind(ctx, "", "alice"); err == nil {
		t.Fatal("an empty node id bound")
	}
	if err := s.Bind(ctx, "n_x", "alice"); err == nil {
		t.Fatal("an unknown node bound")
	}
}

func TestMapRevokeMemberSweep(t *testing.T) {
	ctx := context.Background()
	s := &identity.Map{}
	for _, id := range []string{"n_1", "n_2"} {
		if err := s.Mint(ctx, id, "ntok_"+id); err != nil {
			t.Fatalf("mint %s: %v", id, err)
		}
	}
	if err := s.Bind(ctx, "n_1", "bob"); err != nil {
		t.Fatalf("bind n_1: %v", err)
	}
	n, err := s.RevokeMember(ctx, "bob")
	if err != nil || n != 1 {
		t.Fatalf("RevokeMember = %d, %v; want 1, nil", n, err)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_1"); ok {
		t.Fatal("a swept identity still answers")
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_2"); !ok {
		t.Fatal("the sweep took the unbound identity with it")
	}
	n, err = s.RevokeMember(ctx, "ghost")
	if err != nil || n != 0 {
		t.Fatalf("RevokeMember(ghost) = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member revoked")
	}
}

func fileStore(t *testing.T) (*identity.File, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("plant: %v", err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s, path
}

func TestFileMintAndBindRefusals(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)

	if err := s.Mint(ctx, "", "ntok"); err == nil {
		t.Fatal("an empty node id minted")
	}
	if err := s.Mint(ctx, "n_1", ""); err == nil {
		t.Fatal("an empty token minted")
	}
	if err := s.Bind(ctx, "", "alice"); err == nil {
		t.Fatal("an empty node id bound")
	}

	s, path := fileStore(t)
	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if err := s.Mint(ctx, "n_2", "ntok_b"); err == nil {
		t.Fatal("a mint onto a corrupt file succeeded")
	}
	if err := s.Bind(ctx, "n_1", "alice"); err == nil {
		t.Fatal("a bind onto a corrupt file succeeded")
	}
	if err := s.Revoke(ctx, "n_1"); err == nil {
		t.Fatal("a revoke on a corrupt file succeeded")
	}
	if _, err := s.RevokeMember(ctx, "alice"); err == nil {
		t.Fatal("a member revoke on a corrupt file succeeded")
	}
	if _, err := s.List(ctx); err == nil {
		t.Fatal("a list on a corrupt file succeeded")
	}
}

func TestFileRevokeMemberSweep(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)
	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := s.Bind(ctx, "n_1", "bob"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := s.Mint(ctx, "n_2", "ntok_b"); err != nil {
		t.Fatalf("mint: %v", err)
	}

	n, err := s.RevokeMember(ctx, "bob")
	if err != nil || n != 1 {
		t.Fatalf("RevokeMember = %d, %v; want 1, nil", n, err)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_1"); ok {
		t.Fatal("a swept identity still answers")
	}
	n, err = s.RevokeMember(ctx, "ghost")
	if err != nil || n != 0 {
		t.Fatalf("RevokeMember(ghost) = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member revoked")
	}
}
