package membertoken_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/membertoken"
)

// issueKey is the test helper: mint one key for a member, failing
// the test on error.
func issueKey(t *testing.T, s interface {
	Issue(member string) (string, error)
}, member string) string {
	t.Helper()
	key, err := s.Issue(member)
	if err != nil {
		t.Fatalf("issue for %s: %v", member, err)
	}
	if !strings.HasPrefix(key, membertoken.Prefix) {
		t.Fatalf("key %q lacks the %q prefix", key, membertoken.Prefix)
	}
	return key
}

// TestIssueLookupRoundtrip pins the basic contract on both stores:
// the key resolves to its member; a different key, an empty key,
// and a revoked key resolve to nothing.
func TestIssueLookupRoundtrip(t *testing.T) {
	t.Run("map", func(t *testing.T) {
		s := membertoken.NewMap(nil)
		key := issueKey(t, s, "alice")
		if m, ok := s.Lookup(key); !ok || m != "alice" {
			t.Fatalf("lookup = %q, %v; want alice, true", m, ok)
		}
		if _, ok := s.Lookup(membertoken.Prefix + "not-a-real-key"); ok {
			t.Fatal("a bogus key authenticated")
		}
		if _, ok := s.Lookup(""); ok {
			t.Fatal("an empty key authenticated")
		}
		if err := s.Revoke(key); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if _, ok := s.Lookup(key); ok {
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
		if m, ok := s.Lookup(key); !ok || m != "bob" {
			t.Fatalf("lookup = %q, %v; want bob, true", m, ok)
		}
		// A second handle on the same path (the running server's
		// view) sees the CLI's writes: the file is the store.
		srv, err := membertoken.OpenFile(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if m, ok := srv.Lookup(key); !ok || m != "bob" {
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
	// 0600: the members a hash names are private too.
	if perm := mustMode(t, path).Perm(); perm != 0o600 {
		t.Fatalf("keys file permissions = %v; want 0600", perm)
	}
}

// TestIssuePreservesStoreMode pins the shared-store rule (#174): a
// store an operator made group-accessible keeps that mode across
// the CLI's atomic rewrites — a rename that stamped 0600 would
// lock the daemon out of a file the operator just wrote.
func TestIssuePreservesStoreMode(t *testing.T) {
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
	if _, err := store.Issue("chrism"); err != nil {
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

// TestRevokeStopsServiceImmediately pins the no-cache rule through
// two independent handles: the server's long-lived File sees a
// revocation the CLI wrote through its own short-lived File — at
// the very next Lookup, with nothing to go stale.
func TestRevokeStopsServiceImmediately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	// The CLI mints (creating the file on the first issue).
	cli, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, cli, "carol")
	// The server opens the same path — its handle lives for the
	// process's whole run.
	srv, err := membertoken.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, ok := srv.Lookup(key); !ok {
		t.Fatal("server handle did not see the CLI's mint")
	}
	// The CLI revokes through its own handle.
	if err := cli.Revoke(key); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	// The server's next request fails — immediately, no restart.
	if _, ok := srv.Lookup(key); ok {
		t.Fatal(
			"a revoked key still answered after a cross-handle revoke — something " +
				"cached the allow",
		)
	}
}

// TestHandEditRevocation pins the operator's escape hatch: deleting
// the entry from the file by hand takes effect at the next lookup —
// the file is the store, and every operation re-reads it.
func TestHandEditRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, s, "dave")
	// The operator reads the file, finds the hash, deletes the line.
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
	if _, ok := s.Lookup(key); ok {
		t.Fatal("a hand-deleted key still answered")
	}
}

// TestRevokeUnknownErrors pins the operator-typo rule: revoking a
// key that does not exist is an error, not a silent success.
func TestRevokeUnknownErrors(t *testing.T) {
	s := membertoken.NewMap(nil)
	if err := s.Revoke(membertoken.Prefix + "never-issued-deadbeef"); err == nil {
		t.Fatal("revoking an unknown key succeeded")
	}
}

// TestIssueNeedsMember pins the mint rule: a key bound to no member
// would authenticate requests to an empty account.
func TestIssueNeedsMember(t *testing.T) {
	s := membertoken.NewMap(nil)
	if _, err := s.Issue(""); err == nil {
		t.Fatal("issuing for an empty member succeeded")
	}
}

// TestFileFailsClosed pins the broken-file rule: a file that
// stopped parsing authenticates nobody — the auth failures in the
// log are the operator's signal, an open door is not.
func TestFileFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := membertoken.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	key := issueKey(t, s, "erin")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, ok := s.Lookup(key); ok {
		t.Fatal(
			"a corrupted keys file still authenticated — lookup must fail closed",
		)
	}
}

// TestCreateFileShapes pins the CLI constructor: it mints a missing
// file, refuses nothing that parses, and fails on garbage.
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

// TestBearer pins the header parse: the scheme is case-insensitive
// per RFC 6750, anything that is not a bearer scheme is not a key,
// and a bare scheme with no token carries no key either.
func TestBearer(t *testing.T) {
	for _, c := range []struct {
		auth string
		want string
		ok   bool
	}{
		{auth: "Bearer mk_abc", want: "mk_abc", ok: true},
		{auth: "bearer mk_abc", want: "mk_abc", ok: true},
		{auth: "BEARER mk_abc", want: "mk_abc", ok: true},
		{auth: "Bearer  mk_spaced  ", want: "mk_spaced", ok: true},
		{auth: "Basic mk_abc", ok: false},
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

// TestRevokeMemberSweep pins the disable sweep's keys-file half
// (#186): every key bound to the member dies, the other members'
// keys stand, and a member with no keys sweeps an honest zero.
func TestRevokeMemberSweep(t *testing.T) {
	s := membertoken.NewMap(nil)
	k1 := issueKey(t, s, "alice")
	issueKey(t, s, "alice")
	kept := issueKey(t, s, "bob")

	n, err := s.RevokeMember("alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke member = %d, %v; want 2, nil", n, err)
	}
	if _, ok := s.Lookup(k1); ok {
		t.Fatal("a swept key still resolves")
	}
	if _, ok := s.Lookup(kept); !ok {
		t.Fatal("bob's key died in alice's sweep")
	}
	if n, err := s.RevokeMember("alice"); err != nil || n != 0 {
		t.Fatalf("sweep of a keyless member = %d, %v; want 0, nil", n, err)
	}
}
