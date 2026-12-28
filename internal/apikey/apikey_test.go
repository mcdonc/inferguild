package apikey_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
)

func issueToken(
	t *testing.T,
	s interface {
		Issue(ctx context.Context, member, label string) (string, error)
	},
	member, label string,
) string {
	ctx := context.Background()
	t.Helper()
	tok, err := s.Issue(ctx, member, label)
	if err != nil {
		t.Fatalf("issue for %s (%q): %v", member, label, err)
	}
	if !strings.HasPrefix(tok, apikey.Prefix) {
		t.Fatalf("token %q lacks the %q prefix", tok, apikey.Prefix)
	}
	return tok
}

func TestIssueLookupRoundtrip(t *testing.T) {
	ctx := context.Background()
	t.Run("map", func(t *testing.T) {
		s := apikey.NewMap(nil)
		tok := issueToken(t, s, "alice", "laptop-openai")
		m, label, ok, _ := s.Lookup(ctx, tok)
		if !ok || m != "alice" || label != "laptop-openai" {
			t.Fatalf(
				"lookup = %q, %q, %v; want alice, laptop-openai, true",
				m, label, ok,
			)
		}
		if _, _, ok, _ := s.Lookup(ctx, apikey.Prefix+"not-a-real-token-000000"); ok {
			t.Fatal("a bogus token authenticated")
		}
		if _, _, ok, _ := s.Lookup(ctx, ""); ok {
			t.Fatal("an empty token authenticated")
		}
		if err := s.Revoke(ctx, tok); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		if _, _, ok, _ := s.Lookup(ctx, tok); ok {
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
		if m, label, ok, _ := s.Lookup(ctx, tok); !ok ||
			m != "bob" || label != "phone-agent" {
			t.Fatalf("lookup = %q, %q, %v; want bob, phone-agent, true", m, label, ok)
		}

		srv, err := apikey.OpenFile(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if m, _, ok, _ := srv.Lookup(ctx, tok); !ok || m != "bob" {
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

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file permissions = %v; want 0600", fi.Mode().Perm())
	}

	if !strings.Contains(string(b), "laptop-openai") {
		t.Fatal("the tokens file dropped the label")
	}
}

func TestIssuePreservesStoreMode(t *testing.T) {
	ctx := context.Background()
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
	if _, err := store.Issue(ctx, "chrism", "pi"); err != nil {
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

func TestRevokeStopsServiceImmediately(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "api-tokens.json")

	cli, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	tok := issueToken(t, cli, "carol", "laptop-openai")
	kept := issueToken(t, cli, "carol", "phone-agent")

	srv, err := apikey.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, _, ok, _ := srv.Lookup(ctx, tok); !ok {
		t.Fatal("server handle did not see the CLI's mint")
	}

	if err := cli.Revoke(ctx, tok); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	if _, _, ok, _ := srv.Lookup(ctx, tok); ok {
		t.Fatal(
			"a revoked token still answered after a cross-handle revoke — something " +
				"cached the allow",
		)
	}

	if m, _, ok, _ := srv.Lookup(ctx, kept); !ok || m != "carol" {
		t.Fatalf("sibling token lookup = %q, %v; want carol, true", m, ok)
	}
}

func TestHandEditRevocation(t *testing.T) {
	ctx := context.Background()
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
	if _, _, ok, _ := s.Lookup(ctx, tok); ok {
		t.Fatal("a hand-deleted token still answered")
	}
}

func TestRevokeUnknownErrors(t *testing.T) {
	ctx := context.Background()
	// Every store must answer the typed sentinel: the route's
	// raced-or-fault split reads it, so a regression to a plain
	// error in any one of them turns every raced revoke into a 500.
	mapStore := apikey.NewMap(nil)
	err := mapStore.Revoke(ctx, apikey.Prefix+"never-issued-deadbeef")
	if err == nil {
		t.Fatal("revoking an unknown token succeeded")
	}
	if !errors.Is(err, apikey.ErrNoneToRevoke) {
		t.Fatalf("map unknown revoke = %v, want ErrNoneToRevoke", err)
	}
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	fileStore, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	err = fileStore.Revoke(ctx, apikey.Prefix+"never-issued-deadbeef")
	if err == nil {
		t.Fatal("revoking an unknown file token succeeded")
	}
	if !errors.Is(err, apikey.ErrNoneToRevoke) {
		t.Fatalf("file unknown revoke = %v, want ErrNoneToRevoke", err)
	}
}

func TestIssueNeedsMemberAndLabel(t *testing.T) {
	ctx := context.Background()
	s := apikey.NewMap(nil)
	if _, err := s.Issue(ctx, "", "laptop-openai"); err == nil {
		t.Fatal("issuing for an empty member succeeded")
	}
	if _, err := s.Issue(ctx, "alice", ""); err == nil {
		t.Fatal("issuing with an empty label succeeded")
	}
}

func TestLabelDiscipline(t *testing.T) {
	ctx := context.Background()
	s := apikey.NewMap(nil)
	if _, err := s.Issue(ctx, "alice", "laptop\n-openai"); err == nil {
		t.Fatal("a label with a newline was accepted")
	}
	if _, err := s.Issue(ctx, "alice", strings.Repeat("x", 129)); err == nil {
		t.Fatal("an over-long label was accepted")
	}
	if _, err := s.Issue(ctx, "alice", strings.Repeat("x", 128)); err != nil {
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

func TestFileFailsClosed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "api-tokens.json")
	s, err := apikey.CreateFile(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	tok := issueToken(t, s, "erin", "laptop-openai")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, _, ok, lerr := s.Lookup(ctx, tok); ok {
		t.Fatal(
			"a corrupted tokens file still authenticated — lookup must fail closed",
		)
	} else if lerr == nil {
		// The fault must reach the caller: an ownership check that
		// cannot see it answers 404 for a key that may still be
		// live (#412).
		t.Fatal("a corrupted tokens file answered no fault")
	}
}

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

func TestRevokeLabeledKillsTheAppSet(t *testing.T) {
	ctx := context.Background()
	s := apikey.NewMap(nil)
	tok1 := issueToken(t, s, "alice", "laptop-openai")
	tok2 := issueToken(t, s, "alice", "laptop-openai")
	kept := issueToken(t, s, "alice", "phone")
	other := issueToken(t, s, "bob", "laptop-openai")

	n, err := s.RevokeLabeled(ctx, "alice", "laptop-openai")
	if err != nil || n != 2 {
		t.Fatalf("revoke labeled = %d, %v; want 2, nil", n, err)
	}
	for _, tok := range []string{tok1, tok2} {
		if _, _, ok, _ := s.Lookup(ctx, tok); ok {
			t.Fatalf("a revoked token (%s…) still resolves", tok[:8])
		}
	}
	if m, label, ok, _ := s.Lookup(
		ctx,
		kept,
	); !ok || m != "alice" || label != "phone" {
		t.Fatalf("other-label lookup = %q, %q, %v; "+
			"want alice, phone, true", m, label, ok)
	}
	if m, _, ok, _ := s.Lookup(ctx, other); !ok || m != "bob" {
		t.Fatalf("other-member lookup = %q, %v; want bob, true", m, ok)
	}
	if n, err := s.RevokeLabeled(
		ctx,
		"alice",
		"laptop-openai",
	); err == nil || n != 0 {
		t.Fatalf("second revoke labeled = %d, %v; want 0 and an error", n, err)
	} else if !errors.Is(err, apikey.ErrNoneLabeled) {
		t.Fatalf("second revoke labeled = %v; want ErrNoneLabeled", err)
	}
	if _, err := s.RevokeLabeled(ctx, "", "laptop-openai"); err == nil {
		t.Fatal("empty member revoked — empty strings must refuse")
	}
}

func TestRevokeMemberSweepsTheMember(t *testing.T) {
	ctx := context.Background()
	s := apikey.NewMap(nil)
	tok1 := issueToken(t, s, "alice", "laptop-openai")
	tok2 := issueToken(t, s, "alice", "phone")
	kept := issueToken(t, s, "bob", "laptop-openai")

	n, err := s.RevokeMember(ctx, "alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke member = %d, %v; want 2, nil", n, err)
	}
	if _, _, ok, _ := s.Lookup(ctx, tok1); ok {
		t.Fatal("a swept token still resolves")
	}
	if _, _, ok, _ := s.Lookup(ctx, tok2); ok {
		t.Fatal("a swept token still resolves")
	}
	if _, _, ok, _ := s.Lookup(ctx, kept); !ok {
		t.Fatal("bob's token died in alice's sweep")
	}
	if n, err := s.RevokeMember(ctx, "alice"); err != nil || n != 0 {
		t.Fatalf("sweep of a tokenless member = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("empty member swept — empty strings must refuse")
	}
}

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

func TestIssueStampsTheInjectedClock(t *testing.T) {
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "keys.json")
	s, err := apikey.CreateFile(
		path, apikey.WithClock(func() time.Time { return fixed }),
	)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	tok := issueToken(t, s, "alice", "laptop-openai")

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the store: %v", err)
	}
	var m map[string]struct {
		Member string `json:"member"`
		Label  string `json:"label"`
		Issued string `json:"issued"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse the store: %v", err)
	}
	e, ok := m[apikey.Fingerprint(tok)]
	if !ok {
		t.Fatal("the issued token's hash is not in the store")
	}
	want := fixed.UTC().Format(time.RFC3339)
	if e.Issued != want {
		t.Fatalf("issued = %q; want the injected clock's %q", e.Issued, want)
	}
}
