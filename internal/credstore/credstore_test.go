package credstore_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

func openLedger(t *testing.T) *ledger.Store {
	ctx := context.Background()
	t.Helper()
	s, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMemberTokensRoundTrip(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	s := credstore.NewMemberTokens(led)

	tok, err := s.Issue(ctx, "cy")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if member, ok := s.Lookup(ctx, tok); !ok || member != "cy" {
		t.Fatalf("Lookup = %q %v; want cy true", member, ok)
	}
	if _, ok := s.Lookup(ctx, ""); ok {
		t.Fatal("empty token authenticated")
	}
	if err := s.Revoke(ctx, tok); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := s.Lookup(ctx, tok); ok {
		t.Fatal("revoked token still answers")
	}
	if err := s.Revoke(ctx, tok); err == nil {
		t.Fatal("revoke of unknown token succeeded")
	}
}

func TestMemberTokensSweep(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	s := credstore.NewMemberTokens(led)
	if _, err := s.Issue(ctx, "cy"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Issue(ctx, "cy"); err != nil {
		t.Fatal(err)
	}
	n, err := s.RevokeMember(ctx, "cy")
	if err != nil || n != 2 {
		t.Fatalf("RevokeMember = %d %v; want 2 nil", n, err)
	}
}

func TestAPIKeysRoundTrip(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	s := credstore.NewAPIKeys(led)

	tok, err := s.Issue(ctx, "cy", "pi")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if member, label, ok, _ := s.Lookup(ctx, tok); !ok ||
		member != "cy" || label != "pi" {
		t.Fatalf("Lookup = %q %q %v; want cy pi true", member, label, ok)
	}
	if n, err := s.RevokeLabeled(ctx, "cy", "pi"); err != nil || n != 1 {
		t.Fatalf("RevokeLabeled = %d %v; want 1 nil", n, err)
	}
	if _, _, ok, _ := s.Lookup(ctx, tok); ok {
		t.Fatal("revoked key still answers")
	}
}

// TestLookupSeparatesUnknownFromFault pins the read-leg split over
// the ledger-backed stores (#412): an unknown key or node answers
// ok=false with no error — the ownership check's 404 — and a store
// that will not answer has the error to itself, so the ownership
// check can answer the fault its 500 instead of a 404 for a
// credential that may still be live.
func TestLookupSeparatesUnknownFromFault(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	keys := credstore.NewAPIKeys(led)
	if _, _, ok, err := keys.Lookup(ctx, "sk_unknown"); ok || err != nil {
		t.Fatalf("unknown api key = %v %v; want false nil", ok, err)
	}
	nodes := credstore.NewNodeTokens(led)
	if _, _, ok, err := nodes.Lookup(ctx, "n_unknown"); ok || err != nil {
		t.Fatalf("unknown node = %v %v; want false nil", ok, err)
	}

	if _, err := led.DB().ExecContext(
		context.Background(), "DROP TABLE api_keys",
	); err != nil {
		t.Fatalf("drop api_keys: %v", err)
	}
	if _, _, ok, err := keys.Lookup(ctx, "sk_any"); ok || err == nil {
		t.Fatalf("faulted lookup = %v %v; want false non-nil", ok, err)
	}
}

func TestNodeTokensLifecycle(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	s := credstore.NewNodeTokens(led)
	var _ identity.Store = s

	if err := s.Mint(ctx, "n_1", "ntok_a"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	tok, member, ok, _ := s.Lookup(ctx, "n_1")
	if !ok || member != "" {
		t.Fatalf("Lookup = %q %q %v; want the fingerprint, '' true", tok, member, ok)
	}

	if tok != identity.Fingerprint("ntok_a") {
		t.Fatalf("Lookup = %q; want the fingerprint of ntok_a", tok)
	}
	if !identity.Matches("ntok_a", tok) {
		t.Fatal("the stored fingerprint does not match the token it pins")
	}
	var stored string
	if err := led.DB().QueryRow(
		`SELECT token FROM node_tokens WHERE node_id = 'n_1'`,
	).Scan(&stored); err != nil {
		t.Fatalf("read the raw row: %v", err)
	} else if stored == "ntok_a" {
		t.Fatal("the ledger row holds the plaintext")
	}
	if err := s.Bind(ctx, "n_1", "cy"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := s.Mint(ctx, "n_1", "ntok_b"); err != nil {
		t.Fatalf("re-Mint: %v", err)
	}
	tok, member, ok, _ = s.Lookup(ctx, "n_1")
	if !ok || member != "cy" || tok != identity.Fingerprint("ntok_b") {
		t.Fatalf("re-mint lost the binding: %q %q %v", tok, member, ok)
	}
	if !identity.Matches("ntok_b", tok) {
		t.Fatal("the re-mint's fingerprint does not match the new token")
	}
	if err := s.Bind(ctx, "n_ghost", "cy"); err == nil {
		t.Fatal("bind of unknown node succeeded")
	}
	if err := s.Revoke(ctx, "n_ghost"); err == nil {
		t.Fatal("revoke of unknown node succeeded")
	}
	if err := s.Mint(ctx, "n_2", "ntok_c"); err != nil {
		t.Fatal(err)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 2 || list[0].NodeID != "n_1" {
		t.Fatalf("List = %+v %v; want n_1 first", list, err)
	}
	if n, err := s.RevokeMember(ctx, "cy"); err != nil || n != 1 {
		t.Fatalf("RevokeMember = %d %v; want 1 nil", n, err)
	}
}

func TestImportSeedsAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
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

	if n, err := credstore.ImportMemberTokensFile(
		ctx,
		led,
		mt,
	); err != nil || n != 1 {
		t.Fatalf("import member tokens = %d %v", n, err)
	}
	if n, err := credstore.ImportAPIKeysFile(ctx, led, ak); err != nil || n != 1 {
		t.Fatalf("import api keys = %d %v", n, err)
	}
	if n, err := credstore.ImportNodeTokensFile(
		ctx,
		led,
		nt,
	); err != nil || n != 2 {
		t.Fatalf("import nodes = %d %v", n, err)
	}

	var one int
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM member_tokens WHERE member = 'cy'`,
	).Scan(&one); err != nil || one != 1 {
		t.Fatalf("member_tokens rows = %d %v; want 1", one, err)
	}
	tok, m, ok, _ := credstore.NewNodeTokens(led).Lookup(ctx, "n_2")
	if !ok || m != "cy" || tok != identity.Fingerprint("ntok_b") {
		t.Fatalf("node n_2 = %q %q %v; want the fingerprint of ntok_b", tok, m, ok)
	}
	if !identity.Matches("ntok_b", tok) {
		t.Fatal("the seeded fingerprint does not match the file's token")
	}

	for path, importFn := range map[string]func() (int, error){
		"member tokens": func() (int, error) {
			return credstore.ImportMemberTokensFile(ctx, led, mt)
		},
		"api keys": func() (int, error) {
			return credstore.ImportAPIKeysFile(ctx, led, ak)
		},
		"nodes": func() (int, error) {
			return credstore.ImportNodeTokensFile(ctx, led, nt)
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

func TestImportFlatNodes(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	flat := filepath.Join(t.TempDir(), "flat.json")
	if err := os.WriteFile(flat, []byte(`{"n_3":"ntok_c"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := credstore.ImportNodeTokensFile(
		ctx,
		led,
		flat,
	); err != nil || n != 1 {
		t.Fatalf("import flat nodes = %d %v", n, err)
	}
	tok, member, ok, _ := credstore.NewNodeTokens(led).Lookup(ctx, "n_3")
	if !ok || member != "" || tok != identity.Fingerprint("ntok_c") {
		t.Fatalf("n_3 = %q %q %v; want the fingerprint of ntok_c, no member, true",
			tok, member, ok)
	}
	if !identity.Matches("ntok_c", tok) {
		t.Fatal("the seeded fingerprint does not match the file's token")
	}
}

// TestMigrateNodeTokenFingerprints pins #244's boot migration: a
// row an older binary left plaintext is hashed in place, a row
// that already holds a fingerprint is left alone, the migration is
// idempotent, and the node still authenticates afterwards — its
// presented token matches the migrated fingerprint.
func TestMigrateNodeTokenFingerprints(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)

	fp := identity.Fingerprint("ntok_fresh")
	for _, row := range []struct{ id, token string }{
		{"n_old", "ntok_old"},
		{"n_fresh", fp},
	} {
		if _, err := led.DB().Exec(`INSERT INTO node_tokens`+
			` (node_id, token, member, issued) VALUES (?, ?, '', 'now')`,
			row.id, row.token); err != nil {
			t.Fatal(err)
		}
	}

	ids, err := credstore.MigrateNodeTokenFingerprints(ctx, led)
	if err != nil || len(ids) != 1 || ids[0] != "n_old" {
		t.Fatalf("migrate = %v %v; want [n_old] nil", ids, err)
	}

	var stored string
	if err := led.DB().QueryRow(
		`SELECT token FROM node_tokens WHERE node_id = 'n_old'`,
	).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == "ntok_old" {
		t.Fatal("the plaintext row survived the migration")
	}
	if stored != identity.Fingerprint("ntok_old") {
		t.Fatalf("migrated row = %q; want the fingerprint", stored)
	}

	if err := led.DB().QueryRow(
		`SELECT token FROM node_tokens WHERE node_id = 'n_fresh'`,
	).Scan(&stored); err != nil || stored != fp {
		t.Fatalf("the fingerprint row moved: %q %v", stored, err)
	}

	ids, err = credstore.MigrateNodeTokenFingerprints(ctx, led)
	if err != nil || len(ids) != 0 {
		t.Fatalf("second migrate = %v %v; want [] nil", ids, err)
	}

	tok, _, ok, _ := credstore.NewNodeTokens(led).Lookup(ctx, "n_old")
	if !ok || !identity.Matches("ntok_old", tok) {
		t.Fatalf("n_old after migration = %q %v; want it to authenticate", tok, ok)
	}
}

func TestSeedNeverResurrects(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	dir := t.TempDir()
	mt := filepath.Join(dir, "member-tokens.json")
	body := `{"aaa":{"member":"cy"},"bbb":{"member":"cy"}}`
	if err := os.WriteFile(mt, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := credstore.ImportMemberTokensFile(
		ctx,
		led,
		mt,
	); err != nil || n != 2 {
		t.Fatalf("import = %d %v; want 2", n, err)
	}
	toks := credstore.NewMemberTokens(led)
	rows, err := toks.RevokeMember(ctx, "cy")
	if err != nil || rows != 2 {
		t.Fatalf("sweep = %d %v; want 2", rows, err)
	}

	if n, err := credstore.ImportMemberTokensFile(ctx, led, mt); err != nil {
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

func TestImportRefusesMemberlessRows(t *testing.T) {
	ctx := context.Background()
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
	if _, err := credstore.ImportMemberTokensFile(ctx, led, mt); err == nil {
		t.Fatal("memberless member-token row imported")
	}
	if _, err := credstore.ImportAPIKeysFile(ctx, led, ak); err == nil {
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

func TestLookupFailsClosedOnMemberlessRow(t *testing.T) {
	ctx := context.Background()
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
	if _, ok := credstore.NewMemberTokens(led).Lookup(ctx, "mt_orphan"); ok {
		t.Fatal("a memberless row answered the member-token Lookup")
	}
	if _, _, ok, _ := credstore.NewAPIKeys(led).Lookup(ctx, "sk_orphan"); ok {
		t.Fatal("a memberless row answered the api-key Lookup")
	}
}

func TestStoreRefusals(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	aks := credstore.NewAPIKeys(led)
	if _, err := aks.RevokeLabeled(ctx, "cy", ""); err == nil {
		t.Fatal("an empty label revoked")
	}
	if _, err := aks.RevokeLabeled(ctx, "cy", "pi"); err == nil ||
		!errors.Is(err, apikey.ErrNoneLabeled) {
		t.Fatalf("unknown pair = %v; want ErrNoneLabeled", err)
	}
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.Mint(ctx, "n_flat", "ntok_flat"); err != nil {
		t.Fatalf("mint flat node: %v", err)
	}
	if err := nodes.Mint(ctx, "n_cy", "ntok_cy"); err != nil {
		t.Fatalf("mint bound node: %v", err)
	}
	if _, err := nodes.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member swept the nodes")
	}
	if err := nodes.Bind(ctx, "n_cy", "cy"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := aks.Issue(ctx, "cy", "pi"); err != nil {
		t.Fatalf("issue key: %v", err)
	}
	if _, err := nodes.RevokeMember(ctx, "cy"); err != nil {
		t.Fatalf("real sweep: %v", err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_cy"); ok {
		t.Fatal("the bound node survived its member's sweep")
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_flat"); !ok {
		t.Fatal("the flat node vanished — a memberless node is no member's to sweep")
	}
}

func TestSystemMemberHoldsNoCredentials(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	mts := credstore.NewMemberTokens(led)
	if _, err := mts.Issue(ctx, ledger.BoxMember); err == nil {
		t.Error("a member token was issued to the club's account; want a refusal")
	}
	aks := credstore.NewAPIKeys(led)
	if _, err := aks.Issue(ctx, ledger.BoxMember, "pi"); err == nil {
		t.Error("an API key was issued to the club's account; want a refusal")
	}
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound(ctx,
		"n_box", "ntok_box", ledger.BoxMember, "",
	); err == nil {
		t.Error("a node was bound to the club's account; want a refusal")
	}
	if _, err := mts.Issue(ctx, "cy"); err != nil {
		t.Errorf("member token for cy: %v", err)
	}
	if _, err := aks.Issue(ctx, "cy", "pi"); err != nil {
		t.Errorf("api key for cy: %v", err)
	}
	if err := nodes.MintBound(ctx, "n_cy", "ntok_cy", "cy", ""); err != nil {
		t.Errorf("node for cy: %v", err)
	}
}

func TestImportRefusesTheClubAccount(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	box := ledger.BoxMember
	mt := write("member-tokens.json",
		fmt.Sprintf(`{"aaa":{"member":%q,"issued":"2026-01-01T00:00:00Z"}}`, box))
	ak := write("api-keys.json",
		fmt.Sprintf(`{"bbb":{"member":%q,"label":"pi"}}`, box))
	nt := write("tokens.json",
		fmt.Sprintf(`{"n_1":{"token":"ntok_a","member":%q}}`, box))

	if _, err := credstore.ImportMemberTokensFile(ctx, led, mt); err == nil {
		t.Error("a member-token file naming the club's account " +
			"imported; want a refusal")
	}
	if _, err := credstore.ImportAPIKeysFile(ctx, led, ak); err == nil {
		t.Error("an API-key file naming the club's account imported; want a refusal")
	}
	if _, err := credstore.ImportNodeTokensFile(ctx, led, nt); err == nil {
		t.Error("a node file binding the club's account imported; want a refusal")
	}

	for _, q := range []string{
		"SELECT count(*) FROM member_tokens",
		"SELECT count(*) FROM api_keys",
		"SELECT count(*) FROM node_tokens",
		"SELECT count(*) FROM credstore_seeds",
	} {
		var one int
		if err := led.DB().QueryRow(q).Scan(&one); err != nil {
			t.Fatalf("%s: %v", q, err)
		} else if one != 0 {
			t.Errorf("%s = %d; want 0 — a refused row seeds nothing", q, one)
		}
	}
}

func TestBindRefusesTheClubAccount(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.Mint(ctx, "n_x", "ntok_x"); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := nodes.Bind(ctx, "n_x", ledger.BoxMember); err == nil {
		t.Error("a node was bound to the club's account; want a refusal")
	}
	if err := nodes.Bind(ctx, "n_x", "cy"); err != nil {
		t.Errorf("bind cy: %v", err)
	}
}

func TestNodeTokensMemberScoped(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	nodes := credstore.NewNodeTokens(led)
	for _, b := range []struct{ node, member string }{
		{"n_a1", "ada"}, {"n_a2", "ada"}, {"n_b1", "bob"},
	} {
		if err := nodes.MintBound(
			ctx,
			b.node,
			"ntok_"+b.node,
			b.member,
			"",
		); err != nil {
			t.Fatalf("MintBound %s: %v", b.node, err)
		}
	}
	if err := led.SetAbsenceSeen(ctx, "n_a1", "", time.Now().UTC()); err != nil {
		t.Fatalf("SetAbsenceSeen: %v", err)
	}

	list, err := nodes.ListForMember(ctx, "ada")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListForMember(ada) = %+v %v; want two rows", list, err)
	}
	byID := map[string]credstore.NodeInfo{}
	for _, n := range list {
		byID[n.NodeID] = n
	}
	if byID["n_a1"].LastSeen == "" {
		t.Error("the observed node lost its last-seen")
	}
	if byID["n_a2"].Issued == "" {
		t.Error("a row carries no issued stamp")
	}
	if _, ok := byID["n_b1"]; ok {
		t.Error("another member's node leaked into the list")
	}

	if gone, err := nodes.RevokeOwned(ctx, "n_a1", "ada"); err != nil || !gone {
		t.Fatalf("RevokeOwned(own) = %v %v; want true nil", gone, err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_a1"); ok {
		t.Error("the revoked node still answers")
	}
	if gone, err := nodes.RevokeOwned(ctx, "n_b1", "ada"); err != nil || gone {
		t.Fatalf("RevokeOwned(stranger's) = %v %v; want false nil",
			gone, err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_b1"); !ok {
		t.Error("the stranger's node died anyway")
	}
	if gone, err := nodes.RevokeOwned(ctx, "n_ghost", "ada"); err != nil || gone {
		t.Fatalf("RevokeOwned(unknown) = %v %v; want false nil",
			gone, err)
	}
}

func TestNodeMintBoundReplaces(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound(ctx, "n_a1", "ntok_a1", "ada", ""); err != nil {
		t.Fatalf("MintBound n_a1: %v", err)
	}
	if err := nodes.MintBound(ctx, "n_b1", "ntok_b1", "bob", ""); err != nil {
		t.Fatalf("MintBound n_b1: %v", err)
	}

	if err := nodes.MintBound(ctx, "n_a2", "ntok_a2", "ada", "n_b1"); err != nil {
		t.Fatalf("MintBound replaces-stranger: %v", err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_b1"); !ok {
		t.Fatal("a cross-member replaces deleted the stranger's row")
	}

	if err := nodes.MintBound(ctx, "n_a3", "ntok_a3", "ada", "n_a2"); err != nil {
		t.Fatalf("MintBound replaces-own: %v", err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_a2"); ok {
		t.Fatal("the replaced row is still live")
	}
	if _, member, ok, _ := nodes.Lookup(ctx, "n_a3"); !ok || member != "ada" {
		t.Fatalf("the replacement did not bind: %q %q %v", "n_a3", member, ok)
	}

	if err := nodes.MintBound(
		ctx,
		"n_a4",
		"ntok_a4",
		"ada",
		"n_ghost",
	); err != nil {
		t.Fatalf("MintBound replaces-unknown: %v", err)
	}

	for i := 0; i < credstore.MaxNodeTokensPerMember-3; i++ {
		if err := nodes.MintBound(ctx,
			fmt.Sprintf("n_cap%d", i), fmt.Sprintf("ntok_cap%d", i),
			"ada", "",
		); err != nil {
			t.Fatalf("MintBound cap%d: %v", i, err)
		}
	}
	err := nodes.MintBound(ctx, "n_six", "ntok_six", "ada", "")
	if !errors.Is(err, credstore.ErrNodeQuota) {
		t.Fatalf("mint past the cap: %v; want the quota's answer", err)
	}
	if err := nodes.MintBound(
		ctx,
		"n_re",
		"ntok_re",
		"ada",
		"n_cap0",
	); err != nil {
		t.Fatalf("the replaces-mint at the cap: %v", err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_cap0"); ok {
		t.Fatal("the replaces-mint left the old row live")
	}
	list, err := nodes.ListForMember(ctx, "ada")
	if err != nil || len(list) != credstore.MaxNodeTokensPerMember {
		t.Fatalf("ListForMember = %d rows %v; want the cap",
			len(list), err)
	}
}

// TestImportRefusesUndisciplinedRows pins the importers' door rules
// (#367): the seed files are hand-edit surfaces like the file
// stores, and a row the file store's own load would refuse must
// not slip through the seed into the tables — an empty hash, a
// label that breaks the mint's discipline, an empty node id or
// token. A refused import seeds nothing and writes no marker.
func TestImportRefusesUndisciplinedRows(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	dir := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, run := range map[string]func() (int, error){
		"empty hash (member tokens)": func() (int, error) {
			return credstore.ImportMemberTokensFile(ctx, led,
				write("mt.json", `{"":{"member":"cy"}}`))
		},
		"empty hash (api keys)": func() (int, error) {
			return credstore.ImportAPIKeysFile(ctx, led,
				write("ak.json", `{"":{"member":"cy","label":"pi"}}`))
		},
		"control-character label": func() (int, error) {
			return credstore.ImportAPIKeysFile(ctx, led,
				write("ak-ctl.json",
					`{"bbb":{"member":"cy","label":"bad\nlabel"}}`))
		},
		"empty label": func() (int, error) {
			return credstore.ImportAPIKeysFile(ctx, led,
				write("ak-empty.json",
					`{"ccc":{"member":"cy","label":""}}`))
		},
		"oversize label": func() (int, error) {
			return credstore.ImportAPIKeysFile(ctx, led,
				write("ak-big.json", fmt.Sprintf(
					`{"ddd":{"member":"cy","label":"%s"}}`,
					strings.Repeat("x", apikey.MaxLabel+1))))
		},
		"empty node id": func() (int, error) {
			return credstore.ImportNodeTokensFile(ctx, led,
				write("nt.json", `{"":"ntok_a"}`))
		},
		"empty node token": func() (int, error) {
			return credstore.ImportNodeTokensFile(ctx, led,
				write("nt-empty.json", `{"n_x":""}`))
		},
		"rich row without a token": func() (int, error) {
			return credstore.ImportNodeTokensFile(ctx, led,
				write("nt-rich.json", `{"n_y":{"member":"cy"}}`))
		},
	} {
		if n, err := run(); err == nil {
			t.Errorf("%s: imported %d rows", name, n)
		}
	}
	for _, table := range []string{
		"member_tokens", "api_keys", "node_tokens",
	} {
		var n int
		if err := led.DB().QueryRow(
			`SELECT count(*) FROM ` + table,
		).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s holds %d rows %v; a refused import seeds nothing",
				table, n, err)
		}
	}
	// No marker either: the next boot retries the seed, which is the
	// contract a fixed file relies on.
	var seeds int
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM credstore_seeds`,
	).Scan(&seeds); err != nil || seeds != 0 {
		t.Fatalf("credstore_seeds holds %d markers %v; a refused import "+
			"writes none", seeds, err)
	}
}

// TestNodeRotationKillsTheReplacedToken pins the member-side
// rotation while sessions are live (#367): the replaces-mint revokes
// the superseded identity in the same transaction that lands the
// new one, so the old token stops authenticating at the next
// Lookup and the new one answers — a connected session dies at its
// next hello, not at the mint.
func TestNodeRotationKillsTheReplacedToken(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound(ctx, "n_a1", "ntok_old", "ada", ""); err != nil {
		t.Fatalf("MintBound: %v", err)
	}
	stored, _, ok, _ := nodes.Lookup(ctx, "n_a1")
	if !ok || !identity.Matches("ntok_old", stored) {
		t.Fatalf("the live node does not answer its token: %q %v", stored, ok)
	}
	if err := nodes.MintBound(ctx, "n_a2", "ntok_new", "ada", "n_a1"); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_a1"); ok {
		t.Fatal("the replaced identity still answers")
	}
	stored, member, ok, _ := nodes.Lookup(ctx, "n_a2")
	if !ok || member != "ada" || !identity.Matches("ntok_new", stored) {
		t.Fatalf("the replacement does not answer: %q %q %v",
			stored, member, ok)
	}
}
