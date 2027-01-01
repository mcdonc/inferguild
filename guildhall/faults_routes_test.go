package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/protocol"
)

func TestMemberApiTokenRoutesRefusals(t *testing.T) {
	srv, led, memberTokens, apiKeys := memberHall(t)
	_ = apiKeys
	// The founding cohort: ada's facts say elevated.
	if _, err := led.DB().Exec(
		`UPDATE members SET elevated = 1 WHERE name = 'ada'`); err != nil {
		t.Fatal(err)
	}
	tok := mustMemberToken(t, memberTokens, "ada")
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{"revoke not json", "POST", "/tokens/revoke", "not json", 400},
		{"revoke empty token", "POST", "/tokens/revoke", `{}`, 400},
		{"issue no label", "POST", "/members/ada/tokens",
			`{"label": "  "}`, 400},
		{"issue control label", "POST", "/members/ada/tokens",
			"{\"label\": \"a\tb\"}", 400},
		{"issue unknown member", "POST", "/members/ghost/tokens",
			`{"label": "cli"}`, 404},
		{"revoke label not json", "POST",
			"/members/ada/tokens/revoke", "not json", 400},
		{"revoke empty label", "POST",
			"/members/ada/tokens/revoke", `{}`, 400},
		{"revoke missing label", "POST",
			"/members/ada/tokens/revoke",
			`{"label": "nope"}`, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, body := memberDo(t, srv, tok, tc.method, tc.path,
				tc.body)
			if sc != tc.want {
				t.Fatalf("%s: %d %s", tc.name, sc, body)
			}
		})
	}
}

func TestMemberApiTokenRoutesFaults(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	if _, err := led.DB().Exec(
		`UPDATE members SET elevated = 1 WHERE name = 'ada'`); err != nil {
		t.Fatal(err)
	}
	tok := mustMemberToken(t, memberTokens, "ada")
	// The founder's facts read faults: a corrupt row answers 500.
	if _, err := led.DB().Exec(
		`UPDATE members SET created = X'00FF'
		WHERE name = 'ada'`); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(
		`UPDATE members SET created = X'00FF'
		WHERE name != 'ada'`); err != nil {
		t.Fatal(err)
	}
	sc, body := memberDo(t, srv, tok, "POST", "/members/ada/tokens",
		`{"label": "cli"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("facts fault: %d %s", sc, body)
	}
	// The facts read heals for the mint fault below.
	if _, err := led.DB().Exec(
		`UPDATE members SET created =
		'2024-12-09T08:00:00.000000000Z'`); err != nil {
		t.Fatal(err)
	}
	// The mint write faults: a trigger refuses the insert.
	if _, err := led.DB().Exec(`CREATE TRIGGER no_key
		BEFORE INSERT ON api_keys
		BEGIN SELECT RAISE(ABORT, 'fault: no key'); END`); err != nil {
		t.Fatal(err)
	}
	sc, body = memberDo(t, srv, tok, "POST", "/members/ada/tokens",
		`{"label": "cli"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("mint fault: %d %s", sc, body)
	}
	if _, err := led.DB().Exec(`DROP TRIGGER no_key`); err != nil {
		t.Fatal(err)
	}
	// The founder revoke's write faults the same way: a standing
	// key first, then the refusal.
	if _, err := led.DB().Exec(`DROP TRIGGER IF EXISTS no_key`); err != nil {
		t.Fatal(err)
	}
	if _, err := credstore.NewAPIKeys(led).Issue(
		context.Background(), "ada", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(`CREATE TRIGGER no_key_upd
		BEFORE DELETE ON api_keys
		BEGIN SELECT RAISE(ABORT, 'fault: no delete'); END`); err != nil {
		t.Fatal(err)
	}
	sc, body = memberDo(t, srv, tok, "POST",
		"/members/ada/tokens/revoke", `{"label": "cli"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("revoke fault: %d %s", sc, body)
	}
}

func TestMemberApiTokenRoutesNeedStores(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	tok, err := mt.Issue(ctx, "ada")
	if err != nil {
		t.Fatal(err)
	}
	// No API-key store: the token routes refuse with 503. The
	// founder gate passes on the founder's own name.
	msurf := memberWiringOf(mt, nil, led, "ada", -100, nil, 0, nil,
		discardLogger())
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/tokens/revoke", `{}`},
		{"/members/ada/tokens", `{"label": "cli"}`},
		{"/members/ada/tokens/revoke", `{"label": "cli"}`},
	} {
		sc, body := memberDoOn(t, msurf, tok, "POST", tc.path,
			tc.body)
		if sc != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d %s", tc.path, sc, body)
		}
	}
	// A key store but no ledger: the founder mint refuses too.
	ak := credstore.NewAPIKeys(led)
	msurf2 := memberWiringOf(mt, ak, nil, "ada", -100, nil, 0, nil,
		discardLogger())
	sc, body := memberDoOn(t, msurf2, tok, "POST",
		"/members/ada/tokens", `{"label": "cli"}`)
	if sc != http.StatusServiceUnavailable {
		t.Fatalf("no ledger: %d %s", sc, body)
	}
}

func TestMemberApiTokenHandlersGuardEmptyNames(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	ak := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(mt, ak, led, "", -100, nil, 0, nil,
		discardLogger())
	// An empty path value: the handlers' own guards answer 400.
	for _, h := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request, string)
	}{
		{"mint", msurf.memberTokenIssueHandler},
		{"revoke", msurf.memberTokenRevokeHandler},
	} {
		req, _ := http.NewRequest("POST", "/x", nil)
		req.SetPathValue("name", "")
		rr := httptest.NewRecorder()
		h.fn(rr, req, "founder")
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", h.name, rr.Code, rr.Body)
		}
	}
}

// memberDoOn mounts the member routes on the surface and issues
// one request with the bearer token.
func memberDoOn(
	t *testing.T,
	msurf *memberSurface,
	key, method, path, body string,
) (int, string) {
	t.Helper()
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return memberDo(t, srv, key, method, path, body)
}

func TestInvitesPendingAndGetFaults(t *testing.T) {
	srv, isurf, led, db, keyBy := faultInviteHall(t, "founder")
	ctx := context.Background()
	_ = isurf
	// A minted invitation with a corrupt expiry: the pending list
	// renders it as the zero time.
	if _, err := led.SelfExecuteInvitation(ctx, "newbie",
		"newbie@example.com", "a note", "founder", "inv_ABCDEFGH23",
		time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(
		`UPDATE invitations SET expires = 'garbage'`); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/invitations/pending",
		nil)
	req.Header.Set("Authorization", "Bearer "+keyBy["founder"])
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pending: %d", resp.StatusCode)
	}
	// An id that is not an invitation's: the get returns without a
	// row.
	req2, _ := http.NewRequest("GET", srv.URL+"/invitations/zzz",
		nil)
	req2.Header.Set("Authorization", "Bearer "+keyBy["founder"])
	resp2, err := srv.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("get: %d", resp2.StatusCode)
	}
	// The pending read faults: the table is gone.
	if _, err := db.Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE invitations"); err != nil {
		t.Fatal(err)
	}
	req3, _ := http.NewRequest("GET",
		srv.URL+"/invitations/pending", nil)
	req3.Header.Set("Authorization", "Bearer "+keyBy["founder"])
	resp3, err := srv.Client().Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusInternalServerError {
		t.Fatalf("pending fault: %d", resp3.StatusCode)
	}
}

func TestFleetRouteBindsNodes(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(mt, toks, led, "", -100, nil, 0, nil,
		discardLogger())
	store := credstore.NewNodeTokens(led)
	if err := store.Mint(ctx, "n_a", "tok_a"); err != nil {
		t.Fatal(err)
	}
	if err := store.Bind(ctx, "n_a", "ada"); err != nil {
		t.Fatal(err)
	}
	h := hub.New(hub.Config{Store: store, Log: discardLogger()})
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountFleetRoute(mux, h, msurf, store, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// A node session: the fleet view binds it.
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	conn, _, derr := websocket.Dial(dctx, srv.URL+"/node", nil)
	dcancel()
	if derr != nil {
		t.Fatalf("dial /node: %v", derr)
	}
	t.Cleanup(func() { conn.CloseNow() })
	hello := &protocol.Hello{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeHello,
			MID: "m_fl", TS: time.Now().UTC(),
		},
		NodeID: "n_a", Token: "tok_a",
	}
	hb, merr := protocol.Marshal(hello)
	if merr != nil {
		t.Fatal(merr)
	}
	wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
	defer wcancel()
	if err := conn.Write(wctx, websocket.MessageText, hb); err != nil {
		t.Fatalf("hello: %v", err)
	}
	// Let the hub process the hello before the token and the fleet
	// reads land.
	time.Sleep(200 * time.Millisecond)
	tok := mustMemberToken(t, mt, "ada")
	get := func() int {
		req, _ := http.NewRequest("GET", srv.URL+"/fleet", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if sc := get(); sc != http.StatusOK {
		t.Fatalf("fleet: %d", sc)
	}
	// The binding lookup faults: the row keeps its member blank,
	// loudly.
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE node_tokens"); err != nil {
		t.Fatal(err)
	}
	if sc := get(); sc != http.StatusOK {
		t.Fatalf("fleet fault: %d", sc)
	}
}

func TestMaxMembersDraftGateFactsFault(t *testing.T) {
	srv, led, keyBy := capHall(t, 5, "ada")
	// The facts read faults: the member's balance cannot read.
	if _, err := led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE journal"); err != nil {
		t.Fatal(err)
	}
	sc, body := inviteDo(t, srv, keyBy["founder"], "POST",
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com",`+
			`"reason":"climbing partner"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("draft gate: %d %s", sc, body)
	}
}

func TestSignupSeamFaultsAndRefusals(t *testing.T) {
	ctx := context.Background()
	// The unknown-code arm: a shape-valid code nobody minted.
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatal(err)
	}
	memberTokens, err := membertoken.CreateFile(
		filepath.Join(t.TempDir(), "mt.json"))
	if err != nil {
		t.Fatal(err)
	}
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led,
		base: "http://hall.example", guild: "Longhall",
		limits: generous(), founder: "founder",
		log: discardLogger(), floorDefault: -100,
	}
	signup := signupOf(isurf)
	if _, err := signup(ctx, "inv_ZZZZZZZZZZ", "newbie"); !errors.Is(
		err, foyer.ErrInviteUnknown) {
		t.Fatalf("unknown code: %v", err)
	}
	// A spent invitation reads as unknown: the row stands, its
	// grant is spent.
	if _, err := led.SelfExecuteInvitation(ctx, "spent",
		"spent@example.com", "a note", "founder", "inv_SPENTAGE23",
		time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	gid := int64(invitationIDOf(t, led, "inv_SPENTAGE23"))
	gerr := led.GrantInvitation(ctx, gid, "aa64")
	t.Logf("grant id=%d err=%v", gid, gerr)
	if gerr != nil {
		t.Fatal(gerr)
	}
	if _, err := signup(ctx, "inv_SPENTAGE23", "spent"); !errors.Is(
		err, foyer.ErrInviteUnknown) {
		t.Fatalf("spent code: %v", err)
	}
	// A corrupt expiry reads as unknown.
	if _, err := led.SelfExecuteInvitation(ctx, "corrupt",
		"corrupt@example.com", "a note", "founder", "inv_CORRUPTAG3",
		time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(
		`UPDATE invitations SET expires = '3026-01-01 00:00:00'
		WHERE code = 'inv_CORRUPTAG3'`); err != nil {
		t.Fatal(err)
	}
	if _, cerr := signup(ctx, "inv_CORRUPTAG3", "corrupt"); !errors.Is(
		cerr, foyer.ErrInviteUnknown) {
		t.Fatalf("corrupt expiry: %v", cerr)
	}
	// The mint's write faults: the member row cannot land.
	if _, err := led.DB().Exec(`CREATE TRIGGER no_admit
		BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := led.SelfExecuteInvitation(ctx, "newbie",
		"newbie@example.com", "a note", "founder", "inv_ABCDEFGH23",
		time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := signup(ctx, "inv_ABCDEFGH23", "newbie"); err == nil {
		t.Fatal("the admit fault passed")
	}
	// The token mint faults: the hash cannot land.
	if _, err := led.DB().Exec(`DROP TRIGGER no_admit`); err != nil {
		t.Fatal(err)
	}
	if _, err := led.DB().Exec(`CREATE TRIGGER no_mk
		BEFORE INSERT ON member_tokens
		BEGIN SELECT RAISE(ABORT, 'fault: no token'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := signup(ctx, "inv_ABCDEFGH23", "newbie"); err == nil {
		t.Fatal("the token mint fault passed")
	}
}

func invitationIDOf(t *testing.T, led interface{}, code string) int {
	t.Helper()
	rows, err := led.(*ledger.Store).DB().Query(
		`SELECT id FROM invitations WHERE code = ?`, code)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("no invitation for %s", code)
	}
	var id int
	if err := rows.Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
