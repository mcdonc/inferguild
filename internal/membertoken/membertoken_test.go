package membertoken_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/membertoken"
)

func issueKey(t *testing.T, s interface {
	Issue(ctx context.Context, member string) (string, error)
}, member string) string {
	ctx := context.Background()
	t.Helper()
	key, err := s.Issue(ctx, member)
	if err != nil {
		t.Fatalf("issue for %s: %v", member, err)
	}
	if !strings.HasPrefix(key, membertoken.Prefix) {
		t.Fatalf("key %q lacks the %q prefix", key, membertoken.Prefix)
	}
	return key
}

func TestIssueLookupRoundtrip(t *testing.T) {
	ctx := context.Background()
	t.Run("map", func(t *testing.T) {
		s := membertoken.NewMap(nil)
		key := issueKey(t, s, "alice")
		if m, ok := s.Lookup(ctx, key); !ok || m != "alice" {
			t.Fatalf("lookup = %q, %v; want alice, true", m, ok)
		}
		if _, ok := s.Lookup(ctx, membertoken.Prefix+"not-a-real-key"); ok {
			t.Fatal("a bogus key authenticated")
		}
		if _, ok := s.Lookup(ctx, ""); ok {
			t.Fatal("an empty key authenticated")
		}
		if err := s.Revoke(ctx, key); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if _, ok := s.Lookup(ctx, key); ok {
			t.Fatal("a revoked key authenticated")
		}
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "keys.json")
		s, err := membertoken.CreateFile(path)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		key := issueKey(t, s, "bob")
		if m, ok := s.Lookup(ctx, key); !ok || m != "bob" {
			t.Fatalf("lookup = %q, %v; want bob, true", m, ok)
		}

		srv, err := membertoken.OpenFile(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if m, ok := srv.Lookup(ctx, key); !ok || m != "bob" {
			t.Fatalf("server-handle lookup = %q, %v; want bob, true", m, ok)
		}
	})
}

// TestFileNeverStoresPlaintext pins the storage rule: the file on
// disk carries the key's hash, never the key — a read of the file
// (backup leak, curious operator) yields no usable credential.
func TestFileNeverStoresPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, s, "alice")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if strings.Contains(string(b), key) {
		t.Fatal(
			"the keys file contains the plaintext key — the one thing it must never " +
				"hold",
		)
	}
	sum := sha256.Sum256([]byte(key))
	if !strings.Contains(string(b), hex.EncodeToString(sum[:])) {
		t.Fatal(
			"the keys file does not carry the key's hash — revocation and lookup " +
				"would have nothing to match",
		)
	}

	if perm := mustMode(t, path).Perm(); perm != 0o600 {
		t.Fatalf("keys file permissions = %v; want 0600", perm)
	}
}

func TestIssuePreservesStoreMode(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "keys.json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{}`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Chmod(path, 0o660); err != nil {
		t.Fatal(err)
	}

	store, err := membertoken.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := store.Issue(ctx, "chrism"); err != nil {
		t.Fatalf("issue: %v", err)
	}
	if perm := mustMode(t, path).Perm(); perm != 0o660 {
		t.Fatalf("keys file permissions = %v; want the pre-mint 0660", perm)
	}
}

func mustMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Mode()
}

func TestRevokeStopsServiceImmediately(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "keys.json")

	cli, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, cli, "carol")

	srv, err := membertoken.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, ok := srv.Lookup(ctx, key); !ok {
		t.Fatal("server handle did not see the CLI's mint")
	}

	if err := cli.Revoke(ctx, key); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	if _, ok := srv.Lookup(ctx, key); ok {
		t.Fatal(
			"a revoked key still answered after a cross-handle revoke — something " +
				"cached the allow",
		)
	}
}

func TestHandEditRevocation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, s, "dave")

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	sum := sha256.Sum256([]byte(key))
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse: %v", err)
	}
	delete(m, hex.EncodeToString(sum[:]))
	out, _ := json.Marshal(m)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, ok := s.Lookup(ctx, key); ok {
		t.Fatal("a hand-deleted key still answered")
	}
}

func TestRevokeUnknownErrors(t *testing.T) {
	ctx := context.Background()
	s := membertoken.NewMap(nil)
	if err := s.Revoke(
		ctx,
		membertoken.Prefix+"never-issued-deadbeef",
	); err == nil {
		t.Fatal("revoking an unknown key succeeded")
	}
}

func TestIssueNeedsMember(t *testing.T) {
	ctx := context.Background()
	s := membertoken.NewMap(nil)
	if _, err := s.Issue(ctx, ""); err == nil {
		t.Fatal("issuing for an empty member succeeded")
	}
}

func TestFileFailsClosed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, s, "erin")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, ok := s.Lookup(ctx, key); ok {
		t.Fatal(
			"a corrupted keys file still authenticated — lookup must fail closed",
		)
	}
}

func TestCreateFileShapes(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "new.json")
	if _, err := membertoken.CreateFile(fresh); err != nil {
		t.Fatalf("create fresh: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file missing: %v", err)
	}
	if _, err := membertoken.CreateFile(fresh); err != nil {
		t.Fatalf("reopen existing: %v", err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := membertoken.CreateFile(bad); err == nil {
		t.Fatal("created over a file that is not a keys file")
	}
}

func TestBearer(t *testing.T) {
	for _, c := range []struct {
		auth string
		want string
		ok   bool
	}{
		{auth: "Bearer mt_abc", want: "mt_abc", ok: true},
		{auth: "bearer mt_abc", want: "mt_abc", ok: true},
		{auth: "BEARER mt_abc", want: "mt_abc", ok: true},
		{auth: "Bearer  mt_spaced  ", want: "mt_spaced", ok: true},
		{auth: "Basic mt_abc", ok: false},
		{auth: "Bearer", ok: false},
		{auth: "Bearer ", ok: false},
		{auth: "", ok: false},
	} {
		r, _ := http.NewRequest("POST", "http://x/v1/chat/completions", nil)
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		got, ok := membertoken.Bearer(r)
		if ok != c.ok || (ok && got != c.want) {
			t.Fatalf(
				"Bearer(%q) = %q, %v; want %q, %v",
				c.auth,
				got,
				ok,
				c.want,
				c.ok,
			)
		}
	}
}

func TestRevokeMemberSweep(t *testing.T) {
	ctx := context.Background()
	s := membertoken.NewMap(nil)
	k1 := issueKey(t, s, "alice")
	issueKey(t, s, "alice")
	kept := issueKey(t, s, "bob")

	n, err := s.RevokeMember(ctx, "alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke member = %d, %v; want 2, nil", n, err)
	}
	if _, ok := s.Lookup(ctx, k1); ok {
		t.Fatal("a swept key still resolves")
	}
	if _, ok := s.Lookup(ctx, kept); !ok {
		t.Fatal("bob's key died in alice's sweep")
	}
	if n, err := s.RevokeMember(ctx, "alice"); err != nil || n != 0 {
		t.Fatalf("sweep of a keyless member = %d, %v; want 0, nil", n, err)
	}
}

func TestIssueStampsTheInjectedClock(t *testing.T) {
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(
		path, membertoken.WithClock(func() time.Time { return fixed }),
	)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	key := issueKey(t, s, "alice")

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the store: %v", err)
	}
	var m map[string]struct {
		Member string `json:"member"`
		Issued string `json:"issued"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse the store: %v", err)
	}
	e, ok := m[membertoken.Fingerprint(key)]
	if !ok {
		t.Fatal("the issued key's hash is not in the store")
	}
	want := fixed.UTC().Format(time.RFC3339)
	if e.Issued != want {
		t.Fatalf("issued = %q; want the injected clock's %q", e.Issued, want)
	}
}
