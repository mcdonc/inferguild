package credstore_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// The composite's transaction-internal fault paths (issue #438):
// the arms a dead context cannot reach, because the transaction's
// begin fails first. Each fault is installed on a healthy ledger —
// a trigger that refuses one write, a dropped table that fails one
// read — and the act that crosses it reports the fault.

func plant(t *testing.T, led *ledger.Store, sql string) {
	t.Helper()
	if _, err := led.DB().Exec(sql); err != nil {
		t.Fatalf("plant %q: %v", sql, err)
	}
}

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// TestIssueRefusesAWreckedMembersTable: both issue paths read the
// members table for the system check, and a dropped table fails
// the read inside the transaction.
func TestIssueRefusesAWreckedMembersTable(t *testing.T) {
	ctx := context.Background()

	led := openLedger(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	if _, err := credstore.NewMemberTokens(led).Issue(ctx, "zed"); err == nil {
		t.Error("member token issue read a dropped members table")
	}

	led = openLedger(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	if _, err := credstore.NewAPIKeys(led).Issue(ctx, "zed", "app"); err == nil {
		t.Error("api key issue read a dropped members table")
	}

	led = openLedger(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	err := credstore.NewNodeTokens(led).MintBound(
		ctx, "n_1", "tok", "zed", "",
	)
	if err == nil {
		t.Error("mint-bound read a dropped members table")
	}

	led = openLedger(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	memberFile := writeFile(t, t.TempDir(), "member.json",
		`{"h": {"member": "zed", "issued": "x"}}`)
	if _, err := credstore.ImportMemberTokensFile(
		ctx, led, memberFile,
	); err == nil {
		t.Error("member token import read a dropped members table")
	}

	led = openLedger(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	apiFile := writeFile(t, t.TempDir(), "api.json",
		`{"h": {"member": "zed", "label": "app", "issued": "x"}}`)
	if _, err := credstore.ImportAPIKeysFile(
		ctx, led, apiFile,
	); err == nil {
		t.Error("api key import read a dropped members table")
	}

	led = openLedger(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	nodeFile := writeFile(t, t.TempDir(), "node.json",
		`{"n_1": {"token": "t", "member": "zed", "issued": "x"}}`)
	if _, err := credstore.ImportNodeTokensFile(
		ctx, led, nodeFile,
	); err == nil {
		t.Error("node token import read a dropped members table")
	}
}

// TestNodeWritesRefuseTriggers: the bind, the mint-bound's replace
// and insert, the revokes, and the migrate's update each refuse
// through a trigger on the node table.
func TestNodeWritesRefuseTriggers(t *testing.T) {
	ctx := context.Background()

	refuse := func(table, event string) string {
		return "CREATE TRIGGER refuse_" + table + "_" + event +
			" BEFORE " + event + " ON " + table +
			" BEGIN SELECT RAISE(ABORT, 'fault: " + event + "'); END"
	}

	seededNode := func(t *testing.T) *ledger.Store {
		t.Helper()
		led := openLedger(t)
		plant(t, led,
			"INSERT INTO members (name, created) "+
				"VALUES ('bob', '2026-06-07')")
		if err := credstore.NewNodeTokens(led).MintBound(
			ctx, "n_1", "tok", "bob", "",
		); err != nil {
			t.Fatal(err)
		}
		return led
	}

	led := seededNode(t)
	plant(t, led, refuse("node_tokens", "UPDATE"))
	if err := credstore.NewNodeTokens(led).Bind(ctx, "n_1", "zed"); err == nil {
		t.Error("bind wrote through a refusing node table")
	}

	led = seededNode(t)
	plant(t, led, refuse("node_tokens", "DELETE"))
	if err := credstore.NewNodeTokens(led).MintBound(
		ctx, "n_2", "tok", "bob", "n_1",
	); err == nil {
		t.Error("mint-bound replaced through a refusing node table")
	}
	if _, err := credstore.NewNodeTokens(led).RevokeOwned(
		ctx, "n_1", "bob",
	); err == nil {
		t.Error("owned revoke deleted through a refusing node table")
	}
	if err := credstore.NewNodeTokens(led).Revoke(ctx, "n_1"); err == nil {
		t.Error("revoke deleted through a refusing node table")
	}

	led = seededNode(t)
	plant(t, led, refuse("node_tokens", "INSERT"))
	if err := credstore.NewNodeTokens(led).MintBound(
		ctx, "n_2", "tok", "bob", "",
	); err == nil {
		t.Error("mint-bound inserted through a refusing node table")
	}
	nodeFile := writeFile(t, t.TempDir(), "node.json",
		`{"n_9": {"token": "t", "member": "bob", "issued": "x"}}`)
	if _, err := credstore.ImportNodeTokensFile(
		ctx, led, nodeFile,
	); err == nil {
		t.Error("node token import inserted through a refusing table")
	}

	led = seededNode(t)
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE node_tokens")
	if _, err := credstore.MigrateNodeTokenFingerprints(ctx, led); err == nil {
		t.Error("migrate read a dropped node table")
	}

	led = seededNode(t)
	if err := credstore.NewNodeTokens(led).Revoke(ctx, "n_ghost"); err == nil {
		t.Error("an unknown node revoked cleanly")
	}
	if err := credstore.NewNodeTokens(led).Revoke(ctx, "n_1"); err != nil {
		t.Errorf("revoke of a standing node: %v", err)
	}

	// The mint-bound's quota count fails its own read: node_tokens
	// as a view over a missing table.
	led = seededNode(t)
	plant(t, led,
		"CREATE TABLE node_tokens_copy AS SELECT * FROM node_tokens")
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE node_tokens")
	plant(t, led,
		"CREATE VIEW node_tokens AS SELECT * FROM gone")
	err := credstore.NewNodeTokens(led).MintBound(
		ctx, "n_2", "tok", "bob", "",
	)
	if err == nil {
		t.Error("mint-bound counted nodes through a broken view")
	}
}

// TestTokenImportsRefuseTriggers: the imports' inserts refuse
// through triggers on their tables.
func TestTokenImportsRefuseTriggers(t *testing.T) {
	ctx := context.Background()

	refuseInsert := func(table string) string {
		return "CREATE TRIGGER refuse_" + table +
			" BEFORE INSERT ON " + table +
			" BEGIN SELECT RAISE(ABORT, 'fault: insert'); END"
	}

	led := openLedger(t)
	plant(t, led,
		"INSERT INTO members (name, created) "+
			"VALUES ('bob', '2026-06-07')")
	plant(t, led, refuseInsert("member_tokens"))
	memberFile := writeFile(t, t.TempDir(), "member.json",
		`{"h": {"member": "bob", "issued": "x"}}`)
	if _, err := credstore.ImportMemberTokensFile(
		ctx, led, memberFile,
	); err == nil {
		t.Error("member token import inserted through a refusing table")
	}

	led = openLedger(t)
	plant(t, led,
		"INSERT INTO members (name, created) "+
			"VALUES ('bob', '2026-06-07')")
	plant(t, led, refuseInsert("api_keys"))
	apiFile := writeFile(t, t.TempDir(), "api.json",
		`{"h": {"member": "bob", "label": "app", "issued": "x"}}`)
	if _, err := credstore.ImportAPIKeysFile(
		ctx, led, apiFile,
	); err == nil {
		t.Error("api key import inserted through a refusing table")
	}
}

// TestSweepsAndListsRefuseBrokenReads: the list's last-seen read
// fails on a dropped journal, and the api-key sweep answers its
// happy path.
func TestSweepsAndListsRefuseBrokenReads(t *testing.T) {
	ctx := context.Background()

	led := openLedger(t)
	if _, err := credstore.NewAPIKeys(led).Issue(ctx, "cy", "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := credstore.NewAPIKeys(led).Issue(ctx, "cy", "other"); err != nil {
		t.Fatal(err)
	}
	n, err := credstore.NewAPIKeys(led).RevokeMember(ctx, "cy")
	if err != nil || n != 2 {
		t.Fatalf("api key sweep = %d, %v; want 2, nil", n, err)
	}

	led = openLedger(t)
	if err := credstore.NewNodeTokens(led).MintBound(
		ctx, "n_1", "tok", "cy", "",
	); err != nil {
		t.Fatal(err)
	}
	plant(t, led, "PRAGMA foreign_keys=OFF; DROP TABLE absence_seen")
	nt := credstore.NewNodeTokens(led)
	if _, err := nt.ListForMember(ctx, "cy"); err == nil {
		t.Error("the member node list read a dropped absence table")
	}
}
