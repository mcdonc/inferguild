package apikey_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
)

// The file store's fault paths (issue #438): the refusals a broken
// tree or a broken argument produces, and the founder's labeled
// sweep.

func fileStore(t *testing.T) (*apikey.File, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return s, path
}

func TestMapIssuesIntoAFreshStore(t *testing.T) {
	ctx := context.Background()
	s := &apikey.Map{}
	tok, err := s.Issue(ctx, "alice", "app")
	if err != nil {
		t.Fatalf("issue into a fresh map: %v", err)
	}
	if _, _, ok, err := s.Lookup(ctx, tok); err != nil || !ok {
		t.Fatalf("lookup = %v, %v; want true, nil", ok, err)
	}
	if err := s.Revoke(ctx, ""); err == nil {
		t.Fatal("an empty token revoked")
	}
}

func TestFileRevokeLabeledSweep(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)
	bobA, _ := s.Issue(ctx, "bob", "app")
	bobB, _ := s.Issue(ctx, "bob", "app")
	_, _ = s.Issue(ctx, "bob", "other")
	_, _ = s.Issue(ctx, "alice", "app")

	n, err := s.RevokeLabeled(ctx, "bob", "app")
	if err != nil || n != 2 {
		t.Fatalf("RevokeLabeled = %d, %v; want 2, nil", n, err)
	}
	for _, tok := range []string{bobA, bobB} {
		if _, _, ok, _ := s.Lookup(ctx, tok); ok {
			t.Fatal("a swept token still authenticates")
		}
	}
	n, err = s.RevokeLabeled(ctx, "ghost", "app")
	if !errors.Is(err, apikey.ErrNoneLabeled) || n != 0 {
		t.Fatalf("RevokeLabeled(ghost) = %d, %v; want 0, ErrNoneLabeled",
			n, err)
	}
	if _, err := s.RevokeLabeled(ctx, "", "app"); err == nil {
		t.Fatal("an empty member revoked")
	}
	if _, err := s.RevokeLabeled(ctx, "bob", ""); err == nil {
		t.Fatal("an empty label revoked")
	}
}

func TestFileRevokeMemberSweep(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)
	bobA, _ := s.Issue(ctx, "bob", "app")
	bobB, _ := s.Issue(ctx, "bob", "other")
	alice, _ := s.Issue(ctx, "alice", "app")

	n, err := s.RevokeMember(ctx, "bob")
	if err != nil || n != 2 {
		t.Fatalf("RevokeMember = %d, %v; want 2, nil", n, err)
	}
	for _, tok := range []string{bobA, bobB} {
		if _, _, ok, _ := s.Lookup(ctx, tok); ok {
			t.Fatal("a swept token still authenticates")
		}
	}
	if _, _, ok, _ := s.Lookup(ctx, alice); !ok {
		t.Fatal("the sweep took alice's token with it")
	}

	n, err = s.RevokeMember(ctx, "ghost")
	if err != nil || n != 0 {
		t.Fatalf("RevokeMember(ghost) = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member revoked")
	}
}

func TestFileIssueAndLookupRefusals(t *testing.T) {
	ctx := context.Background()
	s, path := fileStore(t)

	if _, err := s.Issue(ctx, "", "app"); err == nil {
		t.Fatal("an empty member issued")
	}
	if _, err := s.Issue(ctx, "alice", ""); err == nil {
		t.Fatal("an empty label issued")
	}
	if _, _, ok, _ := s.Lookup(ctx, ""); ok {
		t.Fatal("an empty token authenticated")
	}

	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := s.Issue(ctx, "alice", "app"); err == nil {
		t.Fatal("an issue onto a corrupt file succeeded")
	}
	if _, _, ok, _ := s.Lookup(ctx, "sk_x"); ok {
		t.Fatal("a corrupt store authenticated a token")
	}
	if err := s.Revoke(ctx, "sk_x"); err == nil {
		t.Fatal("a revoke on a corrupt file succeeded")
	}
	if _, err := s.RevokeMember(ctx, "alice"); err == nil {
		t.Fatal("a member revoke on a corrupt file succeeded")
	}
	if _, err := s.RevokeLabeled(ctx, "alice", "app"); err == nil {
		t.Fatal("a labeled revoke on a corrupt file succeeded")
	}

	s, path = fileStore(t)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := s.Issue(ctx, "alice", "app"); err == nil {
		t.Fatal("an issue onto a missing file succeeded")
	}
}

func TestFileRevokeRefusals(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)
	tok, _ := s.Issue(ctx, "alice", "app")

	if err := s.Revoke(ctx, ""); err == nil {
		t.Fatal("an empty token revoked")
	}
	if err := s.Revoke(ctx, "sk_not-there"); !errors.Is(
		err, apikey.ErrNoneToRevoke,
	) {
		t.Fatalf("an unknown token revoked: %v", err)
	}
	if err := s.Revoke(ctx, tok); err != nil {
		t.Fatalf("revoke the issued token: %v", err)
	}
}

func TestFileLoadRefusesHandEditedRows(t *testing.T) {
	ctx := context.Background()
	s, path := fileStore(t)
	if err := os.WriteFile(path, []byte(`{"h": {"member": "", "label": "app",
		"issued": "x"}}`), 0o600); err != nil {
		t.Fatalf("plant: %v", err)
	}
	if _, err := s.Issue(ctx, "alice", "app"); err == nil {
		t.Fatal("an issue onto a hand-emptied file succeeded")
	}
	if _, _, ok, _ := s.Lookup(ctx, "sk_x"); ok {
		t.Fatal("a hand-emptied store authenticated a token")
	}
}

func TestCreateFileRefusesAnUnwritableDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := apikey.CreateFile(
		filepath.Join(dir, "keys.json"),
	); err == nil {
		t.Fatal("a create inside an unwritable directory succeeded")
	}
}

func TestOpenFileRefusesGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := apikey.OpenFile(path); err == nil {
		t.Fatal("a garbage file opened as a store")
	}
}
