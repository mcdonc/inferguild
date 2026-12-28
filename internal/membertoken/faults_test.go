package membertoken_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/membertoken"
)

// The file store's fault paths (issue #438): the refusals a broken
// tree or a broken argument produces. An unwritable directory
// fails the lock; a corrupt file fails every load; a missing entry
// fails the revoke.

func fileStore(t *testing.T) (*membertoken.File, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return s, path
}

func TestMapIssuesIntoAFreshStore(t *testing.T) {
	ctx := context.Background()
	s := &membertoken.Map{}
	key, err := s.Issue(ctx, "alice")
	if err != nil {
		t.Fatalf("issue into a fresh map: %v", err)
	}
	if m, ok := s.Lookup(ctx, key); !ok || m != "alice" {
		t.Fatalf("lookup = %q, %v; want alice, true", m, ok)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member revoked")
	}
	if err := s.Revoke(ctx, ""); err == nil {
		t.Fatal("an empty key revoked")
	}
}

func TestFileRevokeMemberSweep(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)
	bob1, _ := s.Issue(ctx, "bob")
	bob2, _ := s.Issue(ctx, "bob")
	alice, _ := s.Issue(ctx, "alice")

	n, err := s.RevokeMember(ctx, "bob")
	if err != nil || n != 2 {
		t.Fatalf("RevokeMember = %d, %v; want 2, nil", n, err)
	}
	for _, k := range []string{bob1, bob2} {
		if _, ok := s.Lookup(ctx, k); ok {
			t.Fatal("a swept key still authenticates")
		}
	}
	if _, ok := s.Lookup(ctx, alice); !ok {
		t.Fatal("the sweep took alice's key with it")
	}

	n, err = s.RevokeMember(ctx, "ghost")
	if err != nil || n != 0 {
		t.Fatalf("RevokeMember(ghost) = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member revoked")
	}
}

func TestFileRevokeRefusals(t *testing.T) {
	ctx := context.Background()
	s, _ := fileStore(t)
	key, _ := s.Issue(ctx, "alice")

	if err := s.Revoke(ctx, ""); err == nil {
		t.Fatal("an empty key revoked")
	}
	if err := s.Revoke(ctx, "mbr_not-there"); err == nil {
		t.Fatal("an unknown key revoked")
	}
	if err := s.Revoke(ctx, key); err != nil {
		t.Fatalf("revoke the issued key: %v", err)
	}

	s, _ = fileStore(t)
	if err := s.Revoke(ctx, "mbr_x"); err == nil {
		t.Fatal("a revoke on an empty store succeeded")
	}
}

func TestFileIssueAndLookupRefusals(t *testing.T) {
	ctx := context.Background()
	s, path := fileStore(t)

	if _, err := s.Issue(ctx, ""); err == nil {
		t.Fatal("an empty member issued")
	}

	// A corrupt file fails the load: the issue refuses, and the
	// lookup fails closed.
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := s.Issue(ctx, "alice"); err == nil {
		t.Fatal("an issue onto a corrupt file succeeded")
	}
	if _, ok := s.Lookup(ctx, "mbr_x"); ok {
		t.Fatal("a corrupt store authenticated a key")
	}

	// A missing file fails the load the same way.
	s, path = fileStore(t)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := s.Issue(ctx, "alice"); err == nil {
		t.Fatal("an issue onto a missing file succeeded")
	}
}

func TestCreateFileRefusesAnUnwritableDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if _, err := membertoken.CreateFile(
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
	if _, err := membertoken.OpenFile(path); err == nil {
		t.Fatal("a garbage file opened as a store")
	}
}

// TestFileLoadRefusals pins the two parse refusals a hand-edited
// file can carry: garbage, and a row with an empty member.
func TestFileLoadRefusals(t *testing.T) {
	ctx := context.Background()
	s, path := fileStore(t)

	if _, ok := s.Lookup(ctx, ""); ok {
		t.Fatal("an empty key authenticated")
	}
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if err := s.Revoke(ctx, "mbr_x"); err == nil {
		t.Fatal("a revoke on a corrupt file succeeded")
	}
	if _, err := s.RevokeMember(ctx, "alice"); err == nil {
		t.Fatal("a member revoke on a corrupt file succeeded")
	}

	s, path = fileStore(t)
	if err := os.WriteFile(path, []byte(`{"h": {"member": "", "issued": "x"}}`),
		0o600); err != nil {
		t.Fatalf("plant: %v", err)
	}
	if _, err := s.Issue(ctx, "alice"); err == nil {
		t.Fatal("an issue onto a hand-emptied file succeeded")
	}
}
