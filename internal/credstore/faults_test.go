package credstore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// The composite's fault paths (issue #438): the argument refusals,
// the dead context that fails each ledger query, the empty-token
// row a hand-planted store carries, and the import files' own
// refusals.

func deadCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestArgumentRefusals(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)

	mt := credstore.NewMemberTokens(led)
	if _, err := mt.Issue(ctx, ""); err == nil {
		t.Fatal("an empty member issued a member token")
	}
	if err := mt.Revoke(ctx, ""); err == nil {
		t.Fatal("an empty member token revoked")
	}
	if _, err := mt.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member swept")
	}

	ak := credstore.NewAPIKeys(led)
	if _, err := ak.Issue(ctx, "", "app"); err == nil {
		t.Fatal("an empty member issued an api key")
	}
	if _, err := ak.Issue(ctx, "alice", ""); err == nil {
		t.Fatal("an empty label issued an api key")
	}
	if err := ak.Revoke(ctx, ""); err == nil {
		t.Fatal("an empty api key revoked")
	}
	if _, err := ak.RevokeLabeled(ctx, "", "app"); err == nil {
		t.Fatal("an empty member's label revoked")
	}
	if _, err := ak.RevokeLabeled(ctx, "alice", ""); err == nil {
		t.Fatal("an empty label revoked")
	}
	if _, err := ak.RevokeMember(ctx, ""); err == nil {
		t.Fatal("an empty member's keys swept")
	}
	if _, _, ok, err := ak.Lookup(ctx, ""); ok || err != nil {
		t.Fatal("an empty api key authenticated")
	}

	nt := credstore.NewNodeTokens(led)
	if _, _, ok, err := nt.Lookup(ctx, ""); ok || err != nil {
		t.Fatal("an empty node id answered")
	}
	if err := nt.Mint(ctx, "", "tok"); err == nil {
		t.Fatal("an empty node id minted")
	}
	if err := nt.Mint(ctx, "n_1", ""); err == nil {
		t.Fatal("an empty token minted")
	}
	if err := nt.Bind(ctx, "", "alice"); err == nil {
		t.Fatal("an empty node id bound")
	}
	if err := nt.MintBound(ctx, "", "tok", "alice", ""); err == nil {
		t.Fatal("a mint-bound with an empty node id succeeded")
	}
	if err := nt.MintBound(ctx, "n_1", "", "alice", ""); err == nil {
		t.Fatal("a mint-bound with an empty token succeeded")
	}
	if err := nt.MintBound(ctx, "n_1", "tok", "", ""); err == nil {
		t.Fatal("a mint-bound with an empty member succeeded")
	}
	if _, err := nt.ListForMember(ctx, ""); err == nil {
		t.Fatal("an empty member listed nodes")
	}
	if _, err := nt.RevokeOwned(ctx, "", "alice"); err == nil {
		t.Fatal("an owned revoke with an empty node id succeeded")
	}
	if _, err := nt.RevokeOwned(ctx, "n_1", ""); err == nil {
		t.Fatal("an owned revoke with an empty member succeeded")
	}
}

// TestQueriesRefuseADeadContext drives every composite method with
// a context already canceled: each ledger query fails, and the
// method reports it instead of half-writing.
func TestQueriesRefuseADeadContext(t *testing.T) {
	dead := deadCtx()

	seeded := func(t *testing.T) *ledger.Store {
		t.Helper()
		led := openLedger(t)
		ctx := context.Background()
		mt := credstore.NewMemberTokens(led)
		if _, err := mt.Issue(ctx, "cy"); err != nil {
			t.Fatal(err)
		}
		ak := credstore.NewAPIKeys(led)
		if _, err := ak.Issue(ctx, "cy", "app"); err != nil {
			t.Fatal(err)
		}
		nt := credstore.NewNodeTokens(led)
		if err := nt.MintBound(ctx, "n_1", "tok", "cy", ""); err != nil {
			t.Fatal(err)
		}
		return led
	}

	led := seeded(t)
	mt := credstore.NewMemberTokens(led)
	if _, err := mt.Issue(dead, "zed"); err == nil {
		t.Error("member token issue: the dead context reached no query")
	}
	if err := mt.Revoke(dead, "mbr_x"); err == nil {
		t.Error("member token revoke: the dead context reached no query")
	}
	if _, err := mt.RevokeMember(dead, "cy"); err == nil {
		t.Error("member token sweep: the dead context reached no query")
	}

	ak := credstore.NewAPIKeys(led)
	if _, err := ak.Issue(dead, "zed", "app"); err == nil {
		t.Error("api key issue: the dead context reached no query")
	}
	if err := ak.Revoke(dead, "sk_x"); err == nil {
		t.Error("api key revoke: the dead context reached no query")
	}
	if _, err := ak.RevokeLabeled(dead, "cy", "app"); err == nil {
		t.Error("labeled revoke: the dead context reached no query")
	}
	if _, err := ak.RevokeMember(dead, "cy"); err == nil {
		t.Error("api key sweep: the dead context reached no query")
	}

	nt := credstore.NewNodeTokens(led)
	if err := nt.Bind(dead, "n_1", "zed"); err == nil {
		t.Error("bind: the dead context reached no query")
	}
	if err := nt.MintBound(dead, "n_2", "tok", "zed", ""); err == nil {
		t.Error("mint-bound: the dead context reached no query")
	}
	if _, err := nt.ListForMember(dead, "cy"); err == nil {
		t.Error("member node list: the dead context reached no query")
	}
	if _, err := nt.RevokeOwned(dead, "n_1", "cy"); err == nil {
		t.Error("owned revoke: the dead context reached no query")
	}
	if _, err := nt.RevokeMember(dead, "cy"); err == nil {
		t.Error("node sweep: the dead context reached no query")
	}
	if _, err := nt.List(dead); err == nil {
		t.Error("node list: the dead context reached no query")
	}
	if _, err := credstore.CountMemberlessNodes(dead, led); err == nil {
		t.Error("flat node count: the dead context reached no query")
	}
	if _, err := credstore.MigrateNodeTokenFingerprints(dead, led); err == nil {
		t.Error("migrate: the dead context reached no query")
	}
	if _, err := credstore.ImportMemberTokensFile(
		dead, led, "nowhere.json",
	); err == nil {
		t.Error("member token import: the dead context reached no query")
	}
	if _, err := credstore.ImportAPIKeysFile(
		dead, led, "nowhere.json",
	); err == nil {
		t.Error("api key import: the dead context reached no query")
	}
	if _, err := credstore.ImportNodeTokensFile(
		dead, led, "nowhere.json",
	); err == nil {
		t.Error("node token import: the dead context reached no query")
	}
}

// TestLookupRefusesAnEmptyTokenRow pins the hand-planted shape: a
// node_tokens row whose token column is empty answers nothing.
func TestLookupRefusesAnEmptyTokenRow(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	plant(t, led,
		"INSERT INTO members (name, created) "+
			"VALUES ('bob', '2026-06-07')")
	plant(t, led,
		"INSERT INTO node_tokens (node_id, token, member, issued) "+
			"VALUES ('n_x', '', 'bob', '2026-06-07')")
	nt := credstore.NewNodeTokens(led)
	if _, _, ok, err := nt.Lookup(ctx, "n_x"); ok || err != nil {
		t.Fatalf("an empty token row answered: %v, %v", ok, err)
	}
}

// TestImportFilesRefuseBrokenPaths pins the imports' own refusals:
// a missing file, and a file that is not JSON.
func TestImportFilesRefuseBrokenPaths(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	dir := t.TempDir()

	missing := filepath.Join(dir, "gone.json")
	if _, err := credstore.ImportMemberTokensFile(
		ctx, led, missing,
	); err == nil {
		t.Error("a missing member-token file imported")
	}
	if _, err := credstore.ImportAPIKeysFile(
		ctx, led, missing,
	); err == nil {
		t.Error("a missing api-key file imported")
	}
	if _, err := credstore.ImportNodeTokensFile(
		ctx, led, missing,
	); err == nil {
		t.Error("a missing node-token file imported")
	}

	garbage := filepath.Join(dir, "garbage.json")
	if err := os.WriteFile(garbage, []byte("not json"), 0o600); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if _, err := credstore.ImportMemberTokensFile(
		ctx, led, garbage,
	); err == nil {
		t.Error("a garbage member-token file imported")
	}
	if _, err := credstore.ImportAPIKeysFile(
		ctx, led, garbage,
	); err == nil {
		t.Error("a garbage api-key file imported")
	}
	if _, err := credstore.ImportNodeTokensFile(
		ctx, led, garbage,
	); err == nil {
		t.Error("a garbage node-token file imported")
	}
}

// TestMigrateRefusesAnUnwritableRow pins the migrate's write fault:
// a raw-token row exists, and a trigger refuses the update.
func TestMigrateRefusesAnUnwritableRow(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	plant(t, led,
		"CREATE TRIGGER refuse_upd BEFORE UPDATE ON node_tokens "+
			"BEGIN SELECT RAISE(ABORT, 'fault: update'); END")
	plant(t, led,
		"INSERT INTO node_tokens (node_id, token, member, issued) "+
			"VALUES ('n_raw', 'rawtoken', '', '2026-06-07')")
	if _, err := credstore.MigrateNodeTokenFingerprints(ctx, led); err == nil {
		t.Fatal("the migrate's refused update went unreported")
	}
}

// TestImportRefusesASystemRow pins the per-row refusal the sweep
// shares: the club's own name holds no credentials, and a file that
// carries it refuses whole.
func TestImportRefusesASystemRow(t *testing.T) {
	ctx := context.Background()
	led := openLedger(t)
	dir := t.TempDir()

	memberFile := filepath.Join(dir, "member.json")
	body := `{"h": {"member": "` + ledger.BoxMember + `", "issued": "x"}}`
	if err := os.WriteFile(memberFile, []byte(body), 0o600); err != nil {
		t.Fatalf("write member file: %v", err)
	}
	if _, err := credstore.ImportMemberTokensFile(
		ctx, led, memberFile,
	); err == nil {
		t.Error("a member-token row for the club imported")
	}

	apiFile := filepath.Join(dir, "api.json")
	body = `{"h": {"member": "` + ledger.BoxMember +
		`", "label": "app", "issued": "x"}}`
	if err := os.WriteFile(apiFile, []byte(body), 0o600); err != nil {
		t.Fatalf("write api file: %v", err)
	}
	if _, err := credstore.ImportAPIKeysFile(
		ctx, led, apiFile,
	); err == nil {
		t.Error("an api-key row for the club imported")
	}

	nodeFile := filepath.Join(dir, "node.json")
	body = `{"n_x": {"token": "t", "member": "` + ledger.BoxMember +
		`", "issued": "x"}}`
	if err := os.WriteFile(nodeFile, []byte(body), 0o600); err != nil {
		t.Fatalf("write node file: %v", err)
	}
	if _, err := credstore.ImportNodeTokensFile(
		ctx, led, nodeFile,
	); err == nil {
		t.Error("a node-token row for the club imported")
	}
}
