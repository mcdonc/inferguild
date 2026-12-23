package identity_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/identity"
)

// TestMapBasics pins the in-memory store: lookup, mint (token
// replaced, member preserved), bind, and revoke of an unknown node.
func TestMapBasics(t *testing.T) {
	s := identity.NewMap(map[string]string{"n_1": "ntok_a"})
	if token, member, ok := s.Lookup("n_1"); !ok || token != "ntok_a" ||
		member != "" {
		t.Fatalf(
			"Lookup(n_1) = %q, %q, %v; want ntok_a, \"\", true",
			token,
			member,
			ok,
		)
	}
	if _, _, ok := s.Lookup("n_2"); ok {
		t.Fatal("Lookup(n_2) = ok for an unknown node")
	}
	if err := s.Mint("n_1", "ntok_b"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Bind("n_1", "alice"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if token, member, ok := s.Lookup("n_1"); !ok || token != "ntok_b" ||
		member != "alice" {
		t.Fatalf(
			"Lookup after mint+bind = %q, %q, %v; want ntok_b, alice, true",
			token,
			member,
			ok,
		)
	}
	if err := s.Revoke("n_1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, _, ok := s.Lookup("n_1"); ok {
		t.Fatal("Lookup after revoke = ok")
	}
	if err := s.Revoke("n_1"); err == nil {
		t.Fatal("Revoke of an unknown node succeeded")
	}
}

// TestBindUnknownNodeErrors pins review finding #2's fix: binding a
// node that was never minted is an error in both stores — a ghost
// entry would poison the file's shape for the next startup.
func TestBindUnknownNodeErrors(t *testing.T) {
	if err := identity.NewMap(nil).Bind("n_ghost", "alice"); err == nil {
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
	if err := s.Bind("n_ghost", "alice"); err == nil {
		t.Fatal("File.Bind on an unknown node succeeded")
	}
	// A rejected Bind must leave the file untouched: the real node
	// still authenticates. This is the pin that distinguishes
	// "wrote a ghost entry" from "wrote nothing" — a ghost would
	// break parsing (empty token) and fail this lookup (delta review:
	// the seeded-empty variant passed under every outcome).
	if token, _, ok := s.Lookup("n_1"); !ok || token != "ntok_1" {
		t.Errorf(
			"rejected Bind changed the store: Lookup(n_1) = %q, %v",
			token,
			ok,
		)
	}
}

// TestMapEmptyTokenAuthenticatesNobody pins the store-wide rule: an
// empty token reads as absent, whatever wrote it.
func TestMapEmptyTokenAuthenticatesNobody(t *testing.T) {
	s := identity.NewMap(nil)
	if err := s.Mint("n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Mint("n_1", ""); err == nil {
		t.Fatal("Mint with an empty token succeeded")
	}
	if _, _, ok := s.Lookup("n_1"); !ok {
		t.Fatal("Mint with an empty token clobbered a good credential")
	}
	if _, _, ok := identity.NewMap(
		map[string]string{"n_1": ""},
	).Lookup("n_1"); ok {
		t.Fatal("an empty token authenticates")
	}
}

// TestFingerprintIsSHA256Hex pins the storage form (#244): the
// fingerprint is the token's SHA-256 in lowercase hex, so a read of
// the database yields no usable credential and the digest is stable
// across calls.
func TestFingerprintIsSHA256Hex(t *testing.T) {
	fp := identity.Fingerprint("ntok_a")
	if len(fp) != 64 {
		t.Fatalf("Fingerprint = %q; want 64 hex characters", fp)
	}
	// The SHA-256 of the empty string — the digest every SHA-256
	// implementation must produce, pinning the form as a digest.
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

// TestMatchesAcceptsBothForms pins the compare (#244): a token
// matches the store's fingerprint, and (in the compat view) its own
// plaintext. A wrong token matches neither, and an empty value on
// either side authenticates nobody.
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

// TestMatchesRefusesTheFingerprintItself pins the security property
// #244 exists for: a stored fingerprint is not a credential. An
// attacker who reads the database holds the fingerprint; presenting
// it as the token must not authenticate — only the token the
// fingerprint pins does.
func TestMatchesRefusesTheFingerprintItself(t *testing.T) {
	tok := "ntok_a"
	fp := identity.Fingerprint(tok)
	if identity.Matches(fp, fp) {
		t.Fatal("the stored fingerprint authenticates when presented as the token")
	}
	// Another token's fingerprint presented against this row fails
	// too — no cross-node confusion.
	if identity.Matches(identity.Fingerprint("ntok_b"), fp) {
		t.Fatal("another token's fingerprint matches the row")
	}
	// The legitimate token still does.
	if !identity.Matches(tok, fp) {
		t.Fatal("the pinned token does not authenticate")
	}
}

// TestIsFingerprint pins the shape predicate the migration and the
// compare share: a Fingerprint's output is a fingerprint; a node
// token (ntok_ + 40 hex), uppercase hex, and short strings are not.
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

// TestFileFlatFixtureCompat pins the phase-0 shape: the committed
// dev fixture (node_id → token, flat strings) opens, authenticates,
// and reports no member binding.
func TestFileFlatFixtureCompat(t *testing.T) {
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
	if token, member, ok := s.Lookup("n_dev_1"); !ok || token != "ntok_dev1" ||
		member != "" {
		t.Fatalf(
			"Lookup = %q, %q, %v; want ntok_dev1, \"\", true",
			token,
			member,
			ok,
		)
	}
	if _, _, ok := s.Lookup("n_dev_2"); ok {
		t.Fatal("Lookup(n_dev_2) = ok for an unknown node")
	}
}

// TestFileMintWriteShapeAndPerms pins the write half: mint and bind
// persist in the entry-object shape, the file lands 0600, and a
// second File handle (the same process re-reading, or the next
// guildhall start) sees the minted node.
func TestFileMintWriteShapeAndPerms(t *testing.T) {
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
	if err := s.Mint("n_9f2c", "ntok_secret"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Bind("n_9f2c", "alice"); err != nil {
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
	if token, member, ok := again.Lookup("n_9f2c"); !ok ||
		token != "ntok_secret" ||
		member != "alice" {
		t.Fatalf(
			"Lookup after re-open = %q, %q, %v; want ntok_secret, alice, true",
			token,
			member,
			ok,
		)
	}
	if token, _, ok := again.Lookup("n_dev_1"); !ok || token != "ntok_dev1" {
		t.Fatalf(
			"flat fixture entry lost by the rich rewrite: %q, %v",
			token,
			ok,
		)
	}
}

// TestFileRevocationByHandEdit pins the operator's revocation path:
// deleting a line from the file takes effect at the next lookup,
// with no restart and no store call.
func TestFileRevocationByHandEdit(t *testing.T) {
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
	if _, _, ok := s.Lookup("n_1"); ok {
		t.Fatal("a hand-deleted token still authenticates")
	}
}

// TestFileRevoke pins the store's own revoke: the entry disappears
// and revoking an unknown node errors.
func TestFileRevoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Mint("n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Revoke("n_1"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, _, ok := s.Lookup("n_1"); ok {
		t.Fatal("Lookup after revoke = ok")
	}
	if err := s.Revoke("n_1"); err == nil {
		t.Fatal("Revoke of an unknown node succeeded")
	}
}

// TestOpenFileRejectsBadShapes pins startup validation: a missing
// file, a malformed file, and empty ids or tokens all fail OpenFile.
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

// TestFileMintAtomicNoTempLeftBehind pins the write path's hygiene:
// a mint leaves exactly the store file in the directory, no temp
// stragglers.
func TestFileMintAtomicNoTempLeftBehind(t *testing.T) {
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
		if err := s.Mint("n_1", "ntok_a"); err != nil {
			t.Fatalf("Mint %d: %v", i, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	// The lock file stays — the write fence's residue, the same
	// shape membertoken and apikey leave — but no temp file does.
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

// TestListBindings pins the account surface's inventory read (#55):
// every stored node with its member binding, sorted by node id, no
// token material in the rows — for both stores.
func TestListBindings(t *testing.T) {
	// The in-memory store.
	m := identity.NewMap(map[string]string{"n_2": "ntok_b", "n_1": "ntok_a"})
	if err := m.Bind("n_1", "alice"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	got, err := m.List()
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

	// The file store, over the rich shape the guildhall writes.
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
	got, err = f.List()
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

	// An empty store lists an empty slice, not nil.
	empty := identity.NewMap(nil)
	got, err = empty.List()
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty Map.List = %+v, %v; want an empty slice", got, err)
	}
}

// TestFileMintPreservesStoreMode pins the shared-store rule (#174):
// a tokens file an operator made group-accessible keeps that mode
// across the daemon's runtime mints — a rename that stamped 0600
// would lock the operators out until the next boot.
func TestFileMintPreservesStoreMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(
		path,
		[]byte("{\"n_dev_1\": \"ntok_dev1\"}\n"),
		0o660,
	); err != nil {
		t.Fatal(err)
	}
	// WriteFile's mode runs under the umask; pin the shared shape
	// the way an operator's chmod would.
	if err := os.Chmod(path, 0o660); err != nil {
		t.Fatal(err)
	}
	s, err := identity.OpenFile(path)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if err := s.Mint("n_9f2c", "ntok_secret"); err != nil {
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

// TestRevokeMemberSweep pins the disable sweep's node-token half
// (#186): every node bound to the member dies, the other members'
// nodes stand, a member with no nodes sweeps an honest zero, and a
// phase-0 flat entry — no member recorded — cannot be named by a
// sweep and stays.
func TestRevokeMemberSweep(t *testing.T) {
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

	n, err := s.RevokeMember("alice")
	if err != nil || n != 2 {
		t.Fatalf("revoke member = %d, %v; want 2, nil", n, err)
	}
	if _, _, ok := s.Lookup("n_alice"); ok {
		t.Fatal("a swept node still resolves")
	}
	if _, _, ok := s.Lookup("n_alice2"); ok {
		t.Fatal("a swept node still resolves")
	}
	if _, m, ok := s.Lookup("n_bob"); !ok || m != "bob" {
		t.Fatalf("bob node lookup = %q, %v; want bob, true", m, ok)
	}

	// A phase-0 flat entry carries no member, so a sweep cannot
	// name it: it stays.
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
	if n, err := flat.RevokeMember("alice"); err != nil || n != 0 {
		t.Fatalf("sweep over a flat file = %d, %v; want 0, nil", n, err)
	}
	if _, _, ok := flat.Lookup("n_flat"); !ok {
		t.Fatal("the flat-shape node vanished — a sweep cannot name it, so it stays")
	}
	if n, err := s.RevokeMember("alice"); err != nil || n != 0 {
		t.Fatalf("sweep of a nodeless member = %d, %v; want 0, nil", n, err)
	}
	if _, err := s.RevokeMember(""); err == nil {
		t.Fatal("empty member swept — empty strings must refuse")
	}
}
