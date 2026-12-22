package apikey_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
)

// issueToken is the test helper: mint one labeled token for a
// member, failing the test on error.
func issueToken(
	t *testing.T,
	s interface {
		Issue(member, label string) (string, error)
	},
	member, label string,
) string {
	t.Helper()
	tok, err := s.Issue(member, label)
	if err != nil {
		t.Fatalf("issue for %s (%q): %v", member, label, err)
	}
	if !strings.HasPrefix(tok, apikey.Prefix) {
		t.Fatalf("token %q lacks the %q prefix", tok, apikey.Prefix)
	}
	return tok
}

// TestIssueLookupRoundtrip pins the basic contract on both stores:
// the token resolves to its member and its label; a different
// token, an empty token, and a revoked token resolve to nothing.
func TestIssueLookupRoundtrip(t *testing.T) {
	t.Run("map", func(t *testing.T) {
		s := apikey.NewMap(nil)
		tok := issueToken(t, s, "alice", "laptop-openai")
		m, label, ok := s.Lookup(tok)
		if !ok || m != "alice" || label != "laptop-openai" {
			t.Fatalf(
				"lookup = %q, %q, %v; want alice, laptop-openai, true",
				m, label, ok,
			)
		}
		if _, _, ok := s.Lookup(apikey.Prefix + "not-a-real-token-000000"); ok {
			t.Fatal("a bogus token authenticated")
		}
		if _, _, ok := s.Lookup(""); ok {
			t.Fatal("an empty token authenticated")
		}
		if err := s.Revoke(tok); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if _, _, ok := s.Lookup(tok); ok {
			t.Fatal("a revoked token authenticated")
		}
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "api-tokens.json")
		s, err := apikey.CreateFile(path)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		tok := issueToken(t, s, "bob", "phone-agent")
		if m, label, ok := s.Lookup(tok); !ok ||
			m != "bob" || label != "phone-agent" {
			t.Fatalf("lookup = %q, %q, %v; want bob, phone-agent, true", m, label, ok)
		}
		// A second handle on the same path (the running server's
		// view) sees the CLI's writes: the file is the store.
		srv, err := apikey.OpenFile(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if m, _, ok := srv.Lookup(tok); !ok || m != "bob" {
			t.Fatalf("server-handle lookup = %q, %v; want bob, true", m, ok)
		}
	})
}

// TestFileNeverStoresPlaintext pins the storage rule: the file on
// disk carries the token's hash, never the token — a read of the
// file (backup leak, curious operator) yields no usable credential.
func TestFileNeverStoresPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	s, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	tok := issueToken(t, s, "alice", "laptop-openai")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if strings.Contains(string(b), tok) {
		t.Fatal(
			"the tokens file contains the plaintext token — the one thing it must " +
				"never hold",
		)
	}
	sum := sha256.Sum256([]byte(tok))
	if !strings.Contains(string(b), hex.EncodeToString(sum[:])) {
		t.Fatal(
			"the tokens file does not carry the token's hash — lookup and revoke " +
				"would have nothing to match",
		)
	}
	// 0600, the keys file's mode: the members a hash names are
	// private too.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file permissions = %v; want 0600", fi.Mode().Perm())
	}
	// And the label is on disk, so the rows can name it.
	if !strings.Contains(string(b), "laptop-openai") {
		t.Fatal("the tokens file dropped the label")
	}
}

// TestIssuePreservesStoreMode pins the shared-store rule (#174):
// a store an operator made group-accessible keeps that mode across
// the CLI's atomic rewrites.
func TestIssuePreservesStoreMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-tokens.json")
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

	store, err := apikey.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := store.Issue("chrism", "pi"); err != nil {
		t.Fatalf("issue: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o660 {
		t.Fatalf("api-tokens permissions = %v; want the pre-mint 0660", got)
	}
}

// TestRevokeStopsServiceImmediately pins the no-cache rule through
// two independent handles: the server's long-lived File sees a
// revocation the CLI wrote through its own short-lived File — at
// the very next Lookup, with nothing to go stale. The member's
// other token keeps answering: a revoke kills one app's access.
func TestRevokeStopsServiceImmediately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	// The CLI mints (creating the file on the first issue).
	cli, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	tok := issueToken(t, cli, "carol", "laptop-openai")
	kept := issueToken(t, cli, "carol", "phone-agent")
	// The server opens the same path — its handle lives for the
	// process's whole run.
	srv, err := apikey.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, _, ok := srv.Lookup(tok); !ok {
		t.Fatal("server handle did not see the CLI's mint")
	}
	// The CLI revokes through its own handle.
	if err := cli.Revoke(tok); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	// The server's next request fails — immediately, no restart.
	if _, _, ok := srv.Lookup(tok); ok {
		t.Fatal(
			"a revoked token still answered after a cross-handle revoke — something " +
				"cached the allow",
		)
	}
	// The sibling token never noticed.
	if m, _, ok := srv.Lookup(kept); !ok || m != "carol" {
		t.Fatalf("sibling token lookup = %q, %v; want carol, true", m, ok)
	}
}

// TestHandEditRevocation pins the operator's escape hatch: deleting
// the entry from the file by hand takes effect at the next lookup —
// the file is the store, and every operation re-reads it.
func TestHandEditRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	s, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	tok := issueToken(t, s, "dave", "laptop-openai")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	sum := sha256.Sum256([]byte(tok))
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse: %v", err)
	}
	delete(m, hex.EncodeToString(sum[:]))
	out, _ := json.Marshal(m)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, ok := s.Lookup(tok); ok {
		t.Fatal("a hand-deleted token still answered")
	}
}

// TestRevokeUnknownErrors pins the operator-typo rule: revoking a
// token that does not exist is an error, not a silent success.
func TestRevokeUnknownErrors(t *testing.T) {
	s := apikey.NewMap(nil)
	if err := s.Revoke(apikey.Prefix + "never-issued-deadbeef"); err == nil {
		t.Fatal("revoking an unknown token succeeded")
	}
}

// TestIssueNeedsMemberAndLabel pins the mint rules: a token bound
// to no member would serve requests to an empty account, and a
// labelless one would surface as a row that names no app — the
// attribution the label exists for.
func TestIssueNeedsMemberAndLabel(t *testing.T) {
	s := apikey.NewMap(nil)
	if _, err := s.Issue("", "laptop-openai"); err == nil {
		t.Fatal("issuing for an empty member succeeded")
	}
	if _, err := s.Issue("alice", ""); err == nil {
		t.Fatal("issuing with an empty label succeeded")
	}
}

// TestLabelDiscipline pins the label's shape rules: control
// characters are refused (the label lands verbatim in log lines and
// ledger rows — a newline would forge log lines), and an absurd
// length is refused.
func TestLabelDiscipline(t *testing.T) {
	s := apikey.NewMap(nil)
	if _, err := s.Issue("alice", "laptop\n-openai"); err == nil {
		t.Fatal("a label with a newline was accepted")
	}
	if _, err := s.Issue("alice", strings.Repeat("x", 129)); err == nil {
		t.Fatal("an over-long label was accepted")
	}
	if _, err := s.Issue("alice", strings.Repeat("x", 128)); err != nil {
		t.Fatalf("a label at the cap was refused: %v", err)
	}
}

// TestLoadEnforcesLabelDiscipline pins the load-side half of the
// label rules (#133 review): the file is a supported hand-edit
// surface, so an entry that skipped the mint — a control character
// or an over-long label — fails the load, and the store fails
// closed. The metering rows and log lines never see it.
func TestLoadEnforcesLabelDiscipline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "api-tokens.json")
	if err := os.WriteFile(
		path,
		[]byte(`{"ab": {"member": "alice", "label": "laptop\n-openai"}}`),
		0o600,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := apikey.OpenFile(path); err == nil {
		t.Fatal("a control-character label passed the load")
	}
	long := strings.Repeat("x", 129)
	if err := os.WriteFile(
		path,
		[]byte(`{"ab": {"member": "alice", "label": "`+long+`"}}`),
		0o600,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := apikey.OpenFile(path); err == nil {
		t.Fatal("an over-long label passed the load")
	}
}

// TestFileFailsClosed pins the broken-file rule: a file that
// stopped parsing authenticates nobody — the auth failures in the
// log are the operator's signal, an open door is not.
func TestFileFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	s, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	tok := issueToken(t, s, "erin", "laptop-openai")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, _, ok := s.Lookup(tok); ok {
		t.Fatal(
			"a corrupted tokens file still authenticated — lookup must fail closed",
		)
	}
}

// TestCreateFileShapes pins the CLI constructor: it mints a missing
// file, refuses nothing that parses, and fails on garbage — and a
// file carrying an unlabeled or memberless entry is not a
// serving-tokens file.
func TestCreateFileShapes(t *testing.T) {
	dir := t.TempDir()
	fresh := filepath.Join(dir, "new.json")
	if _, err := apikey.CreateFile(fresh); err != nil {
		t.Fatalf("create fresh: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh file missing: %v", err)
	}
	if _, err := apikey.CreateFile(fresh); err != nil {
		t.Fatalf("reopen existing: %v", err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("[]"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := apikey.CreateFile(bad); err == nil {
		t.Fatal("created over a file that is not a serving-tokens file")
	}
	unlabeled := filepath.Join(dir, "unlabeled.json")
	if err := os.WriteFile(
		unlabeled,
		[]byte(`{"ab": {"member": "alice", "label": ""}}`),
		0o600,
	); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := apikey.CreateFile(unlabeled); err == nil {
		t.Fatal("a labelless entry passed as a serving-tokens file")
	}
}

// TestRevokeLabeledKillsTheAppSet pins the founder's by-name revoke
// (#186): every token one member-and-label pair names dies — two
// mints under one label are one revoke — the member's other labels
// and the other members' same-label tokens stand, and an unknown
// pair errors rather than succeeding silently.
func TestRevokeLabeledKillsTheAppSet(t *testing.T) {
	s := apikey.NewMap(nil)
	tok1 := issueToken(t, s, "alice", "laptop-openai")
	tok2 := issueToken(t, s, "alice", "laptop-openai")
	kept := issueToken(t, s, "alice", "phone")
	other := issueToken(t, s, "bob", "laptop-openai")

	n, err := s.RevokeLabeled("alice", "laptop-openai")
	if err != nil || n != 2 {
		t.Fatalf("revoke labeled = %d, %v; want 2, nil", n, err)
	}
	for _, tok := range []string{tok1, tok2} {
		if _, _, ok := s.Lookup(tok); ok {
			t.Fatalf("a revoked token (%s…) still resolves", tok[:8])
		}
	}
	if m, label, ok := s.Lookup(kept); !ok || m != "alice" || label != "phone" {
		t.Fatalf("other-label lookup = %q, %q, %v; "+
			"want alice, phone, true", m, label, ok)
	}
	if m, _, ok := s.Lookup(other); !ok || m != "bob" {
		t.Fatalf("other-member lookup = %q, %v; want bob, true", m, ok)
	}
	if n, err := s.RevokeLabeled("alice", "laptop-openai"); err == nil || n != 0 {
		t.Fatalf("second revoke labeled = %d, %v; want 0 and an error", n, err)
	} else if !errors.Is(err, apikey.ErrNoneLabeled) {
		t.Fatalf("second revoke labeled = %v; want ErrNoneLabeled", err)
	}
	if _, err := s.RevokeLabeled("", "laptop-openai"); err == nil {
		t.Fatal("empty member revoked — empty strings must refuse")
	}
}

// TestRevokeMemberSweepsTheMember pins the disable sweep's store
// half (#186): every token bound to the member dies, zero for a
// member without tokens is an honest 0 rather than an error, and
// the other members' tokens stand.
func TestRevokeMemberSweepsTheMember(t *testing.T) {
	s := apikey.NewMap(nil)
	tok1 := issueToken(t, s, "alice", "laptop-openai")
	tok2 := issueToken(t, s, "alice", "phone")
	kept := issueToken(t, s, "bob", "laptop-openai")

	n, err := s.RevokeMember("alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke member = %d, %v; want 2, nil", n, err)
	}
	if _, _, ok := s.Lookup(tok1); ok {
		t.Fatal("a swept token still resolves")
	}
	if _, _, ok := s.Lookup(tok2); ok {
		t.Fatal("a swept token still resolves")
	}
	if _, _, ok := s.Lookup(kept); !ok {
		t.Fatal("bob's token died in alice's sweep")
	}
	if n, err := s.RevokeMember("alice"); err != nil || n != 0 {
		t.Fatalf("sweep of a tokenless member = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(""); err == nil {
		t.Fatal("empty member swept — empty strings must refuse")
	}
}

// TestIsTokenPrefix pins the routing word: only the current sk_
// prefix routes as an API key — a pre-rename st_ key does not
// authenticate (the #228 cutover is clean), a member token does
// not, and neither does a prefix-less string.
func TestIsTokenPrefix(t *testing.T) {
	body := "a3f1c9d8e7b605142233445566778899aabbccddeeff00112233445566778899a"
	if !apikey.IsToken(apikey.Prefix + body) {
		t.Errorf("the %s prefix must route as an API key", apikey.Prefix)
	}
	if apikey.IsToken("st_" + body) {
		t.Error("the pre-rename st_ prefix must not route")
	}
	if apikey.IsToken("mt_" + body) {
		t.Error("a member token must not route as an API key")
	}
	if apikey.IsToken(body) {
		t.Error("a prefix-less string is not an API key")
	}
}
