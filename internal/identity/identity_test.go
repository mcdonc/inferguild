package identity_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/identity"
)

func TestMapBasics(t *testing.T) {
	ctx := context.Background()
	s := identity.NewMap(map[string]string{"n_1": "ntok_a"})
	if token, member, ok, _ := s.Lookup(ctx, "n_1"); !ok || token != "ntok_a" ||
		member != "" {
		t.Fatalf(
			"Lookup(n_1) = %q, %q, %v; want ntok_a, \"\", true",
			token,
			member,
			ok,
		)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_2"); ok {
		t.Fatal("Lookup(n_2) = ok for an unknown node")
	}
	if err := s.Mint(ctx, "n_1", "ntok_b"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Bind(ctx, "n_1", "alice"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if token, member, ok, _ := s.Lookup(ctx, "n_1"); !ok || token != "ntok_b" ||
		member != "alice" {
		t.Fatalf(
			"Lookup after mint+bind = %q, %q, %v; want ntok_b, alice, true",
			token,
			member,
			ok,
		)
	}
	if err := s.Revoke(ctx, "n_1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_1"); ok {
		t.Fatal("Lookup after revoke = ok")
	}
	if err := s.Revoke(ctx, "n_1"); err == nil {
		t.Fatal("Revoke of an unknown node succeeded")
	}
}

func TestBindUnknownNodeErrors(t *testing.T) {
	ctx := context.Background()
	if err := identity.NewMap(nil).Bind(ctx, "n_ghost", "alice"); err == nil {
		t.Error("Map.Bind on an unknown node succeeded")
	}
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		path,
		[]byte(`{"n_1": "ntok_1"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Bind(ctx, "n_ghost", "alice"); err == nil {
		t.Fatal("File.Bind on an unknown node succeeded")
	}

	if token, _, ok, _ := s.Lookup(ctx, "n_1"); !ok || token != "ntok_1" {
		t.Errorf(
			"rejected Bind changed the store: Lookup(n_1) = %q, %v",
			token,
			ok,
		)
	}
}

func TestMapEmptyTokenAuthenticatesNobody(t *testing.T) {
	ctx := context.Background()
	s := identity.NewMap(nil)
	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Mint(ctx, "n_1", ""); err == nil {
		t.Fatal("Mint with an empty token succeeded")
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_1"); !ok {
		t.Fatal("Mint with an empty token clobbered a good credential")
	}
	if _, _, ok, _ := identity.NewMap(
		map[string]string{"n_1": ""},
	).Lookup(ctx, "n_1"); ok {
		t.Fatal("an empty token authenticates")
	}
}

func TestFingerprintIsSHA256Hex(t *testing.T) {
	fp := identity.Fingerprint("ntok_a")
	if len(fp) != 64 {
		t.Fatalf("Fingerprint = %q; want 64 hex characters", fp)
	}

	if got := identity.Fingerprint(""); got !=
		"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("Fingerprint(\"\") = %q; want the SHA-256 digest", got)
	}
	if fp != identity.Fingerprint("ntok_a") {
		t.Fatal("Fingerprint is not stable")
	}
	if identity.Fingerprint("ntok_a") == identity.Fingerprint("ntok_b") {
		t.Fatal("two tokens fingerprint alike")
	}
}

func TestMatchesAcceptsBothForms(t *testing.T) {
	tok := "ntok_a"
	fp := identity.Fingerprint(tok)
	if !identity.Matches(tok, fp) {
		t.Fatal("a token does not match its own fingerprint")
	}
	if !identity.Matches(tok, tok) {
		t.Fatal("a token does not match its own plaintext (compat view)")
	}
	if identity.Matches("ntok_b", fp) {
		t.Fatal("a wrong token matches the fingerprint")
	}
	if identity.Matches("ntok_b", tok) {
		t.Fatal("a wrong token matches the plaintext")
	}
	if identity.Matches("", fp) || identity.Matches("", "") {
		t.Fatal("an empty presented token authenticates")
	}
	if identity.Matches(tok, "") {
		t.Fatal("an empty stored value authenticates")
	}
}

func TestMatchesRefusesTheFingerprintItself(t *testing.T) {
	tok := "ntok_a"
	fp := identity.Fingerprint(tok)
	if identity.Matches(fp, fp) {
		t.Fatal("the stored fingerprint authenticates when presented as the token")
	}

	if identity.Matches(identity.Fingerprint("ntok_b"), fp) {
		t.Fatal("another token's fingerprint matches the row")
	}

	if !identity.Matches(tok, fp) {
		t.Fatal("the pinned token does not authenticate")
	}
}

func TestIsFingerprint(t *testing.T) {
	if !identity.IsFingerprint(identity.Fingerprint("ntok_a")) {
		t.Fatal("a Fingerprint's output is not recognised as a fingerprint")
	}
	if identity.IsFingerprint("ntok_a") {
		t.Fatal("a node token looks like a fingerprint")
	}
	if identity.IsFingerprint("") || identity.IsFingerprint("abc") {
		t.Fatal("a short string looks like a fingerprint")
	}
	if !identity.IsFingerprint(strings.Repeat("0", 64)) {
		t.Fatal("64 hex characters are not a fingerprint")
	}
	if identity.IsFingerprint(strings.ToUpper(identity.Fingerprint("ntok_a"))) {
		t.Fatal("uppercase hex is treated as a fingerprint")
	}
}

func TestFileFlatFixtureCompat(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		path,
		[]byte("{\n  \"n_dev_1\": \"ntok_dev1\"\n}\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if token, member, ok, _ := s.Lookup(
		ctx,
		"n_dev_1",
	); !ok || token != "ntok_dev1" || member != "" {
		t.Fatalf(
			"Lookup = %q, %q, %v; want ntok_dev1, \"\", true",
			token,
			member,
			ok,
		)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_dev_2"); ok {
		t.Fatal("Lookup(n_dev_2) = ok for an unknown node")
	}
}

func TestFileMintWriteShapeAndPerms(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		path,
		[]byte("{\"n_dev_1\": \"ntok_dev1\"}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Mint(ctx, "n_9f2c", "ntok_secret"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Bind(ctx, "n_9f2c", "alice"); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("tokens file permissions = %v; want 0600", perm)
	}

	again, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("re-open after mint: %v", err)
	}
	if token, member, ok, _ := again.Lookup(ctx, "n_9f2c"); !ok ||
		token != "ntok_secret" ||
		member != "alice" {
		t.Fatalf(
			"Lookup after re-open = %q, %q, %v; want ntok_secret, alice, true",
			token,
			member,
			ok,
		)
	}
	if token, _, ok, _ := again.Lookup(
		ctx,
		"n_dev_1",
	); !ok || token != "ntok_dev1" {
		t.Fatalf(
			"flat fixture entry lost by the rich rewrite: %q, %v",
			token,
			ok,
		)
	}
}

func TestFileRevocationByHandEdit(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		path,
		[]byte("{\"n_1\": \"ntok_a\"}\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_1"); ok {
		t.Fatal("a hand-deleted token still authenticates")
	}
}

func TestFileLookupNamesTheFault(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, lerr := s.Lookup(ctx, "n_1"); ok {
		t.Fatal(
			"a corrupted tokens file still authenticated — lookup must fail closed",
		)
	} else if lerr == nil {
		// The fault must reach the caller: an ownership check that
		// cannot see it answers 404 for a node that may still be
		// bound (#412).
		t.Fatal("a corrupted tokens file answered no fault")
	}
}

func TestFileRevoke(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Revoke(ctx, "n_1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_1"); ok {
		t.Fatal("Lookup after revoke = ok")
	}
	if err := s.Revoke(ctx, "n_1"); err == nil {
		t.Fatal("Revoke of an unknown node succeeded")
	}
}

func TestOpenFileRejectsBadShapes(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		body string
	}{
		{"malformed", "{"},
		{"empty id", `{"": "ntok_a"}`},
		{"empty token", `{"n_1": ""}`},
		{"empty token rich", `{"n_1": {"token": ""}}`},
	}
	for _, c := range cases {
		path := filepath.Join(dir, c.name+".json")
		if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := identity.OpenFile(path); err == nil {
			t.Fatalf("OpenFile accepted %s: %s", c.name, c.body)
		}
	}
	if _, err := identity.OpenFile(
		filepath.Join(dir, "missing.json"),
	); err == nil {
		t.Fatal("OpenFile accepted a missing file")
	}
}

func TestFileMintAtomicNoTempLeftBehind(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
			t.Fatalf("Mint %d: %v", i, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "tokens.json" {
		t.Fatalf("after mints (locks excluded) = %v; want [tokens.json]", names)
	}
}

func TestListBindings(t *testing.T) {
	ctx := context.Background()

	m := identity.NewMap(map[string]string{"n_2": "ntok_b", "n_1": "ntok_a"})
	if err := m.Bind(ctx, "n_1", "alice"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	got, err := m.List(ctx)
	if err != nil {
		t.Fatalf("Map.List: %v", err)
	}
	want := []identity.Binding{
		{NodeID: "n_1", Member: "alice"},
		{NodeID: "n_2"},
	}
	if len(got) != len(want) {
		t.Fatalf("Map.List = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Map.List[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	path := filepath.Join(t.TempDir(), "tokens.json")
	body := `{"n_2": {"token": "ntok_b", "member": "bob"},` +
		` "n_1": {"token": "ntok_a"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	got, err = f.List(ctx)
	if err != nil {
		t.Fatalf("File.List: %v", err)
	}
	want = []identity.Binding{{NodeID: "n_1"}, {NodeID: "n_2", Member: "bob"}}
	if len(got) != len(want) {
		t.Fatalf("File.List = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("File.List[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	empty := identity.NewMap(nil)
	got, err = empty.List(ctx)
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty Map.List = %+v, %v; want an empty slice", got, err)
	}
}

func TestFileMintPreservesStoreMode(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		path,
		[]byte("{\"n_dev_1\": \"ntok_dev1\"}\n"),
		0o660,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o660); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Mint(ctx, "n_9f2c", "ntok_secret"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o660 {
		t.Fatalf("tokens file permissions = %v; want the pre-mint 0660", perm)
	}
}

func TestRevokeMemberSweep(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.json")
	body := `{
  "n_alice": {"token": "ntok_alice", "member": "alice"},
  "n_alice2": {"token": "ntok_alice2", "member": "alice"},
  "n_bob": {"token": "ntok_bob", "member": "bob"}
}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	n, err := s.RevokeMember(ctx, "alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke member = %d, %v; want 2, nil", n, err)
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_alice"); ok {
		t.Fatal("a swept node still resolves")
	}
	if _, _, ok, _ := s.Lookup(ctx, "n_alice2"); ok {
		t.Fatal("a swept node still resolves")
	}
	if _, m, ok, _ := s.Lookup(ctx, "n_bob"); !ok || m != "bob" {
		t.Fatalf("bob node lookup = %q, %v; want bob, true", m, ok)
	}

	flatPath := filepath.Join(t.TempDir(), "flat.json")
	if err := os.WriteFile(
		flatPath, []byte(`{"n_flat": "ntok_flat"}`), 0o600,
	); err != nil {
		t.Fatalf("seed flat: %v", err)
	}
	flat, err := identity.OpenFile(flatPath)
	if err != nil {
		t.Fatalf("open flat: %v", err)
	}
	if n, err := flat.RevokeMember(ctx, "alice"); err != nil || n != 0 {
		t.Fatalf("sweep over a flat file = %d, %v; want 0, nil", n, err)
	}
	if _, _, ok, _ := flat.Lookup(ctx, "n_flat"); !ok {
		t.Fatal("the flat-shape node vanished — a sweep cannot name it, so it stays")
	}
	if n, err := s.RevokeMember(ctx, "alice"); err != nil || n != 0 {
		t.Fatalf("sweep of a nodeless member = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Fatal("empty member swept — empty strings must refuse")
	}
}
