package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberapi"
	"github.com/mcdonc/inferguild/protocol"
)

// The member API's fault arms (#443): the gates' refusals, the
// redeem's fault paths, and the tab's read faults.

func ddlMember(t *testing.T, led *ledger.Store, stmt string) {
	t.Helper()
	if _, err := led.DB().Exec(stmt); err != nil {
		t.Fatalf("install %q: %v", stmt, err)
	}
}

func TestMemberFounderGateReadsFacts(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	tok := mustMemberToken(t, memberTokens, "ada")
	// The facts read faults: a corrupt row answers 500.
	ddlMember(t, led, `UPDATE members SET created = 'not-a-time'
		WHERE name = 'ada'`)
	sc, body := memberDo(t, srv, tok, "POST",
		"/members/bob/tokens", `{"label": "for bob"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("founder gate: %d %s", sc, body)
	}
	ddlMember(t, led, `UPDATE members SET created =
		'2024-12-09T08:00:00.000000000Z' WHERE name = 'ada'`)
	// The healthy read refuses the act: ada is not the cohort.
	sc, body = memberDo(t, srv, tok, "POST",
		"/members/bob/tokens", `{"label": "for bob"}`)
	if sc != http.StatusForbidden {
		t.Fatalf("founder gate: %d %s", sc, body)
	}
}

func TestMemberRoutesSurviveNoLedger(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(
		ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(mt, toks, nil, "", -100, nil, 0, nil,
		discardLogger())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// A token minted against the live store: the surface holds no
	// ledger, so the acts refuse with 503.
	tok := mustMemberToken(t, mt, "ada")
	for _, tc := range []struct {
		method string
		path   string
		body   string
		key    string
	}{
		{"POST", "/invite/inv_ABCDEFGH23/redeem",
			`{"name": "ada"}`, ""},
		{"GET", "/nodes", "", tok},
		{"POST", "/nodes", "{}", tok},
		{"POST", "/nodes/n1/revoke", "{}", tok},
		{"GET", "/account/tab", "", tok},
		{"POST", "/members/ada/elevate", `{"reason": "x"}`, tok},
		{"POST", "/members/ada/opt-out", `{"reason": "x"}`, tok},
		{"POST", "/members/ada/opt-in", `{"reason": "x"}`, tok},
		{"POST", "/members/ada/draw-cap", `{"cap": 1, "reason": "x"}`, tok},
		{"POST", "/gift",
			`{"from": "ada", "to": "brin", "groats": 1}`, tok},
	} {
		sc, body := memberDo(t, srv, tc.key, tc.method, tc.path,
			tc.body)
		if sc != http.StatusServiceUnavailable {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, sc, body)
		}
	}
}

func TestMemberRedeemBodyRefusals(t *testing.T) {
	srv, led, _, _ := memberHall(t)
	inv := mintedInvitation(t, led, "newcomer",
		"inv_ABCDEFGH23")
	_ = inv
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"not json", "not json", 400},
		{"empty name", `{"name": "  "}`, 400},
		{"wrong name", `{"name": "someoneelse"}`, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, body := memberDo(t, srv, "", "POST",
				"/invite/inv_ABCDEFGH23/redeem", tc.body)
			if sc != tc.want {
				t.Fatalf("redeem: %d %s", sc, body)
			}
		})
	}
}

func TestMemberRedeemUnknownAndSpent(t *testing.T) {
	srv, led, _, _ := memberHall(t)
	// An unknown code: the route answers 404 before any fault.
	sc, body := memberDo(t, srv, "", "POST",
		"/invite/inv_WRONGCODE2/redeem", `{"name": "newcomer"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("unknown: %d %s", sc, body)
	}
	// A spent invitation reads as unknown.
	inv := mintedInvitation(t, led, "newcomer", "inv_ABCDEFGH23")
	ctx := context.Background()
	if err := led.GrantInvitation(ctx, inv.ID, "aa64"); err != nil {
		t.Fatal(err)
	}
	sc, body = memberDo(t, srv, "", "POST",
		"/invite/inv_ABCDEFGH23/redeem", `{"name": "newcomer"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("spent: %d %s", sc, body)
	}
}

func TestMemberRedeemSurvivesFaults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault func(t *testing.T, led *ledger.Store)
	}{
		{"hall side", func(t *testing.T, led *ledger.Store) {
			ddlMember(t, led, `CREATE TRIGGER no_grant
				BEFORE UPDATE ON invitations
				BEGIN SELECT RAISE(ABORT,
				'fault: no grant'); END`)
		}},
		{"token mint", func(t *testing.T, led *ledger.Store) {
			ddlMember(t, led, `CREATE TRIGGER no_mk
				BEFORE INSERT ON member_tokens
				BEGIN SELECT RAISE(ABORT,
				'fault: no token'); END`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, led, _, _ := memberHall(t)
			mintedInvitation(t, led, "newcomer", "inv_ABCDEFGH23")
			tc.fault(t, led)
			sc, body := memberDo(t, srv, "", "POST",
				"/invite/inv_ABCDEFGH23/redeem",
				`{"name": "newcomer"}`)
			if sc != http.StatusInternalServerError {
				t.Fatalf("redeem: %d %s", sc, body)
			}
		})
	}
}

func TestMemberNodeMintSurvivesFaults(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	tok := mustMemberToken(t, memberTokens, "ada")
	// The bound mint faults: a trigger refuses the insert.
	ddlMember(t, led, `CREATE TRIGGER no_node
		BEFORE INSERT ON node_tokens
		BEGIN SELECT RAISE(ABORT, 'fault: no node'); END`)
	sc, body := memberDo(t, srv, tok, "POST", "/nodes", "{}")
	if sc != http.StatusInternalServerError {
		t.Fatalf("node mint: %d %s", sc, body)
	}
	ddlMember(t, led, `DROP TRIGGER no_node`)
}

func TestMemberNodeRevokeGuardsAndRaces(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	tok := mustMemberToken(t, memberTokens, "ada")
	ctx := context.Background()
	nt := credstore.NewNodeTokens(led)
	if err := nt.Mint(ctx, "n_ada", "tok_ada"); err != nil {
		t.Fatal(err)
	}
	if err := nt.Bind(ctx, "n_ada", "ada"); err != nil {
		t.Fatal(err)
	}
	// A stranger's node answers 404.
	sc, body := memberDo(t, srv, tok, "POST", "/nodes/n_str/revoke",
		"{}")
	if sc != http.StatusNotFound {
		t.Fatalf("stranger: %d %s", sc, body)
	}
	// The revoke's own write fault.
	nt2 := credstore.NewNodeTokens(led)
	if err := nt2.Mint(ctx, "n_ada2", "tok_ada2"); err != nil {
		t.Fatal(err)
	}
	if err := nt2.Bind(ctx, "n_ada2", "ada"); err != nil {
		t.Fatal(err)
	}
	ddlMember(t, led, `CREATE TRIGGER no_rev
		BEFORE DELETE ON node_tokens
		BEGIN SELECT RAISE(ABORT, 'fault: no revoke'); END`)
	sc, body = memberDo(t, srv, tok, "POST", "/nodes/n_ada2/revoke",
		"{}")
	if sc != http.StatusInternalServerError {
		t.Fatalf("faulted revoke: %d %s", sc, body)
	}
}

func TestMemberAddressSurvivesFaults(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	// ghost holds a token but no members row: the ensure writes one.
	tok := mustMemberToken(t, memberTokens, "ghost")
	for _, tc := range []struct {
		name  string
		body  string
		fault string
		undo  string
		want  int
	}{
		{"not json", "not json", "", "", 400},
		{"bad address", `{"address": "no-at-sign"}`, "", "", 400},
		{"member ensure refused", `{"address": "ada@example.com"}`,
			`CREATE TRIGGER no_addr_member
			BEFORE INSERT ON members
			BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`,
			"DROP TRIGGER no_addr_member", 500},
		{"address write refused", `{"address": "ada@example.com"}`,
			`CREATE TRIGGER no_addr
			BEFORE INSERT ON member_events
			BEGIN SELECT RAISE(ABORT, 'fault: no event'); END`,
			"DROP TRIGGER no_addr", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.fault != "" {
				ddlMember(t, led, tc.fault)
				defer ddlMember(t, led, tc.undo)
			}
			sc, body := memberDo(t, srv, tok, "POST",
				"/account/address", tc.body)
			if sc != tc.want {
				t.Fatalf("address: %d %s", sc, body)
			}
		})
	}
}

func TestMemberTabSurvivesFaults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault string
	}{
		{"members read", "PRAGMA foreign_keys=OFF; " +
			"DROP TABLE members"},
		{"floors read", "PRAGMA foreign_keys=OFF; DROP TABLE floors"},
		{"entries read", "PRAGMA foreign_keys=OFF; " +
			"DROP TABLE member_events"},
		{"journal read", "PRAGMA foreign_keys=OFF; " +
			"DROP TABLE journal"},
		{"events read", "PRAGMA foreign_keys=OFF; " +
			"DROP TABLE member_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, led, memberTokens, _ := memberHall(t)
			tok := mustMemberToken(t, memberTokens, "ada")
			ddlMember(t, led, tc.fault)
			sc, body := memberDo(t, srv, tok, "GET", "/account/tab",
				"")
			if sc != http.StatusInternalServerError {
				t.Fatalf("tab: %d %s", sc, body)
			}
		})
	}
}

func TestMemberTabCarriesAFloorAndProposals(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	tok := mustMemberToken(t, memberTokens, "ada")
	ctx := context.Background()
	if err := led.SetFloor(ctx, "ada", -25); err != nil {
		t.Fatal(err)
	}
	prop := &protocol.ModelPropose{
		Model: "m-tab", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
		Params: 7000000000, VRAMTotalMB: 8192,
	}
	if _, _, err := led.ProposeModel(ctx, "ada", "n_ada",
		prop, prop.Params, prop.VRAMTotalMB, time.Now()); err != nil {
		t.Fatal(err)
	}
	sc, body := memberDo(t, srv, tok, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	if !strings.Contains(body, `"floor": -25`) {
		t.Fatalf("floor missing: %s", body)
	}
	if !strings.Contains(body, "m-tab") {
		t.Fatalf("proposal missing: %s", body)
	}
}

func TestMemberTabBadgesTakeTheEmptyInviteCount(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	led, err := ledger.Open(ctx, filepath.Join(dir, "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(mt, toks, led, "", -100,
		func(context.Context, string) memberapi.Invites {
			return memberapi.Invites{}
		}, 0, nil, discardLogger())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tok := mustMemberToken(t, mt, "ada")
	sc, body := memberDo(t, srv, tok, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	if strings.Contains(body, "invites") {
		t.Fatalf("badges leaked: %s", body)
	}
}
