package credstore_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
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

	// A second import is a no-op: the table is the store's now,
	// and the seed lands once (#232). The counts stay put.
	for path, importFn := range map[string]func() (int, error){
		"member tokens": func() (int, error) {
			return credstore.ImportMemberTokensFile(led, mt)
		},
		"api keys": func() (int, error) {
			return credstore.ImportAPIKeysFile(led, ak)
		},
		"nodes": func() (int, error) {
			return credstore.ImportNodeTokensFile(led, nt)
		},
	} {
		if n, err := importFn(); err != nil {
			t.Fatalf("%s re-import: %v", path, err)
		} else if n != 0 {
			t.Fatalf("%s re-import seeded %d rows; the seed lands once", path, n)
		}
	}
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM member_tokens`,
	).Scan(&one); err != nil || one != 1 {
		t.Fatalf("rows after re-import = %d %v; want 1", one, err)
	}
}

// TestImportFlatNodes pins the phase-0 shape: node_id → token,
// no member — it imports, Lookup answers with an empty member,
// and a sweep cannot name it.
func TestImportFlatNodes(t *testing.T) {
	led := openLedger(t)
	flat := filepath.Join(t.TempDir(), "flat.json")
	if err := os.WriteFile(flat, []byte(`{"n_3":"ntok_c"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := credstore.ImportNodeTokensFile(led, flat); err != nil || n != 1 {
		t.Fatalf("import flat nodes = %d %v", n, err)
	}
	tok, member, ok := credstore.NewNodeTokens(led).Lookup("n_3")
	if !ok || tok != "ntok_c" || member != "" {
		t.Fatalf("n_3 = %q %q %v; want ntok_c, no member, true", tok, member, ok)
	}
}

// TestSeedNeverResurrects pins the rule the seed-once gate exists
// for (#232): seed, revoke, re-boot with the same file — the
// revoked credential stays dead. The pre-review shape (ON CONFLICT
// DO NOTHING on every boot) brought it back.
func TestSeedNeverResurrects(t *testing.T) {
	led := openLedger(t)
	dir := t.TempDir()
	mt := filepath.Join(dir, "member-tokens.json")
	body := `{"aaa":{"member":"cy"},"bbb":{"member":"cy"}}`
	if err := os.WriteFile(mt, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := credstore.ImportMemberTokensFile(led, mt); err != nil || n != 2 {
		t.Fatalf("import = %d %v; want 2", n, err)
	}
	toks := credstore.NewMemberTokens(led)
	rows, err := toks.RevokeMember("cy")
	if err != nil || rows != 2 {
		t.Fatalf("sweep = %d %v; want 2", rows, err)
	}
	// The reboot: the same file, the ledger already seeded.
	if n, err := credstore.ImportMemberTokensFile(led, mt); err != nil {
		t.Fatalf("re-import: %v", err)
	} else if n != 0 {
		t.Fatalf("re-import seeded %d; a seed must not resurrect", n)
	}
	var live int
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM member_tokens`,
	).Scan(&live); err != nil || live != 0 {
		t.Fatalf("rows after revoke + re-import = %d %v; want 0", live, err)
	}
}

// TestImportRefusesMemberlessRows pins the door check: a row with
// no member would authenticate nobody and a Lookup must not
// answer for it, so the whole import fails and the table stays
// empty.
func TestImportRefusesMemberlessRows(t *testing.T) {
	led := openLedger(t)
	dir := t.TempDir()
	mt := filepath.Join(dir, "member-tokens.json")
	ak := filepath.Join(dir, "api-keys.json")
	if err := os.WriteFile(mt, []byte(
		`{"aaa":{"member":""},"bbb":{"member":"cy"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	akBody := `{"ccc":{"member":"cy","label":"pi"},"ddd":{"member":""}}`
	if err := os.WriteFile(ak, []byte(akBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := credstore.ImportMemberTokensFile(led, mt); err == nil {
		t.Fatal("memberless member-token row imported")
	}
	if _, err := credstore.ImportAPIKeysFile(led, ak); err == nil {
		t.Fatal("memberless api-key row imported")
	}
	for _, table := range []string{"member_tokens", "api_keys"} {
		var n int
		if err := led.DB().QueryRow(
			`SELECT count(*) FROM ` + table,
		).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s holds %d rows %v; the refused import "+
				"seeds nothing", table, n, err)
		}
	}
}

// TestLookupFailsClosedOnMemberlessRow pins the store rule: a row
// that carries no member authenticates nobody, whatever put it
// there.
func TestLookupFailsClosedOnMemberlessRow(t *testing.T) {
	led := openLedger(t)
	if _, err := led.DB().Exec(
		`INSERT INTO member_tokens (token_hash, member, issued)
		 VALUES (?, '', '2026-01-01T00:00:00Z')`,
		membertoken.Fingerprint("mt_orphan"),
	); err != nil {
		t.Fatalf("seed memberless row: %v", err)
	}
	if _, err := led.DB().Exec(
		`INSERT INTO api_keys (token_hash, member, label, issued)
		 VALUES (?, '', 'pi', '2026-01-01T00:00:00Z')`,
		apikey.Fingerprint("sk_orphan"),
	); err != nil {
		t.Fatalf("seed memberless key: %v", err)
	}
	if _, ok := credstore.NewMemberTokens(led).Lookup("mt_orphan"); ok {
		t.Fatal("a memberless row answered the member-token Lookup")
	}
	if _, _, ok := credstore.NewAPIKeys(led).Lookup("sk_orphan"); ok {
		t.Fatal("a memberless row answered the api-key Lookup")
	}
}

// TestStoreRefusals pin the file stores' input rules, kept over
// the ledger: an empty label is a refusal (not a sweep of every
// label), an unknown member-label pair is ErrNoneLabeled (the
// route's 404), an empty member cannot sweep the nodes, and the
// phase-0 flat node survives a real sweep.
func TestStoreRefusals(t *testing.T) {
	led := openLedger(t)
	aks := credstore.NewAPIKeys(led)
	if _, err := aks.RevokeLabeled("cy", ""); err == nil {
		t.Fatal("an empty label revoked")
	}
	if _, err := aks.RevokeLabeled("cy", "pi"); err == nil ||
		!errors.Is(err, apikey.ErrNoneLabeled) {
		t.Fatalf("unknown pair = %v; want ErrNoneLabeled", err)
	}
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.Mint("n_flat", "ntok_flat"); err != nil {
		t.Fatalf("mint flat node: %v", err)
	}
	if err := nodes.Mint("n_cy", "ntok_cy"); err != nil {
		t.Fatalf("mint bound node: %v", err)
	}
	if _, err := nodes.RevokeMember(""); err == nil {
		t.Fatal("an empty member swept the nodes")
	}
	if err := nodes.Bind("n_cy", "cy"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := aks.Issue("cy", "pi"); err != nil {
		t.Fatalf("issue key: %v", err)
	}
	if _, err := nodes.RevokeMember("cy"); err != nil {
		t.Fatalf("real sweep: %v", err)
	}
	if _, _, ok := nodes.Lookup("n_cy"); ok {
		t.Fatal("the bound node survived its member's sweep")
	}
	if _, _, ok := nodes.Lookup("n_flat"); !ok {
		t.Fatal("the flat node vanished — a memberless node is no member's to sweep")
	}
}
