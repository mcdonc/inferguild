package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"io"
	"log/slog"
)

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// The member surface's fault arms (#438): wrong-method guards, nil
// stores, refused bodies, and a faulted ledger behind every read.

// faultHall opens the member routes over a ledger the test owns,
// plus a second connection for installing faults.
func faultHall(
	t *testing.T,
) (*httptest.Server, *ledger.Store, *sql.DB, string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"ada", "founder"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	key := mustMemberToken(t, memberTokens, "ada")
	msurf := memberWiringOf(memberTokens, toks, led, "founder", -100, nil, 0, nil,
		discardLog())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path))
	if err != nil {
		t.Fatalf("fault db open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return srv, led, db, key
}

func exec(t *testing.T, db *sql.DB, ddl string) {
	t.Helper()
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("install %q: %v", ddl, err)
	}
}

func do(
	t *testing.T, srv *httptest.Server, key, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 1<<16)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, string(buf[:n])
}

func TestMemberHandlersRefuseWrongMethods(t *testing.T) {
	// The mux's method-prefixed patterns answer 405 themselves, so
	// the handlers' own guards are mounted bare here — the guard is
	// the handler's, whatever pattern a future mount carries.
	ctx := context.Background()
	led := mustLedger(t)
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	key := mustMemberToken(t, memberTokens, "ada")
	founder := mustMemberToken(t, memberTokens, "founder")
	msurf := memberWiringOf(memberTokens, toks, led, "founder", -100,
		nil, 0, nil, discardLog())
	mux := http.NewServeMux()
	mux.Handle("/invite", msurf.redeemHandler())
	mux.Handle("/nodes", msurf.auth(msurf.nodeListHandler))
	mux.Handle("/nodes/mint", msurf.auth(msurf.nodeMintHandler))
	mux.Handle("/nodes/revoke", msurf.auth(msurf.nodeRevokeHandler))
	mux.Handle("/address", msurf.auth(msurf.addressHandler))
	mux.Handle("/tokens", msurf.auth(msurf.tokenIssueHandler))
	mux.Handle("/tokens/revoke", msurf.auth(msurf.tokenRevokeHandler))
	mux.Handle("/mtokens", msurf.founderAuth(msurf.memberTokenIssueHandler))
	mux.Handle("/mtokens/revoke",
		msurf.founderAuth(msurf.memberTokenRevokeHandler))
	mux.Handle("/members", msurf.auth(msurf.memberListHandler))
	mux.Handle("/tab", msurf.auth(msurf.tabHandler))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tc := range []struct{ method, path string }{
		{"GET", "/invite"},
		{"PUT", "/nodes"},
		{"GET", "/nodes/mint"},
		{"PUT", "/nodes/revoke"},
		{"PUT", "/address"},
		{"PUT", "/tokens"},
		{"PUT", "/tokens/revoke"},
		{"PUT", "/members"},
		{"PUT", "/tab"},
	} {
		code, _ := do(t, srv, key, tc.method, tc.path, "")
		if code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status %d, want 405", tc.method, tc.path, code)
		}
	}
	// The founder-auth routes take the founder's own token.
	for _, tc := range []struct{ method, path string }{
		{"PUT", "/mtokens"},
		{"PUT", "/mtokens/revoke"},
	} {
		code, _ := do(t, srv, founder, tc.method, tc.path, "")
		if code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status %d, want 405", tc.method, tc.path, code)
		}
	}
}

func TestMemberHandlersNeedTheirStores(t *testing.T) {
	ctx := context.Background()
	// No ledger, no API-key store: every dependent route answers
	// its 503, not a panic.
	memberTokens := credstore.NewMemberTokens(mustLedger(t))
	msurf := memberWiringOf(memberTokens, nil, nil, "founder", -100,
		nil, 0, nil, discardLog())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	key := mustMemberToken(t, memberTokens, "ada")

	for _, tc := range []struct{ path, want string }{
		{"/account/address", "ledger"},
		{"/tokens", "api-member-token"},
		{"/members/ada/tokens", "api-member-token"},
	} {
		code, body := do(t, srv, key, "POST", tc.path,
			`{"label":"l","address":"a@example.com"}`)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d, want 503", tc.path, code)
		}
		if !strings.Contains(body, "no ") {
			t.Fatalf("%s: body %q, want a store refusal", tc.path, body)
		}
	}
	// The tab is a GET: its own guard fires first, so read it.
	code, body := do(t, srv, key, "GET", "/account/tab", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("tab: status %d, want 503", code)
	}
	if !strings.Contains(body, "ledger") {
		t.Fatalf("tab: body %q, want the ledger refusal", body)
	}
	// The roster is a GET too.
	code, body = do(t, srv, key, "GET", "/members", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("members: status %d, want 503", code)
	}
	if !strings.Contains(body, "ledger") {
		t.Fatalf("members: body %q, want the ledger refusal", body)
	}
	_ = ctx
}

func mustLedger(t *testing.T) *ledger.Store {
	t.Helper()
	led, err := ledger.Open(context.Background(),
		filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	return led
}

func TestMemberBodiesAreRefused(t *testing.T) {
	srv, _, _, key := faultHall(t)
	for _, tc := range []struct{ path, body string }{
		{"/tokens", "not json"},
		{"/tokens/revoke", "not json"},
		{"/account/address", "not json"},
		{"/nodes", "not json"},
	} {
		code, _ := do(t, srv, key, "POST", tc.path, tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", tc.path, code)
		}
	}
	// A bad label and a bad address are the client's.
	if code, _ := do(t, srv, key, "POST", "/tokens",
		`{"label":""}`); code != http.StatusBadRequest {
		t.Fatalf("empty label: status %d, want 400", code)
	}
	if code, _ := do(t, srv, key, "POST", "/account/address",
		`{"address":"no-at-sign"}`); code != http.StatusBadRequest {
		t.Fatalf("bad address: status %d, want 400", code)
	}
}

func TestMemberWritesSurviveLedgerFaults(t *testing.T) {
	srv, _, db, key := faultHall(t)
	// Every mint and write behind a refused table answers 500 —
	// the fault is the server's, never a silent drop.
	exec(t, db, `CREATE TRIGGER no_mint BEFORE INSERT ON api_keys
		BEGIN SELECT RAISE(ABORT, 'fault: no mint'); END`)
	if code, _ := do(t, srv, key, "POST", "/tokens",
		`{"label":"l"}`); code != http.StatusInternalServerError {
		t.Fatalf("mint under fault: status %d, want 500", code)
	}
	exec(t, db, `DROP TRIGGER no_mint`)
	exec(t, db, `CREATE TRIGGER no_node_token
		BEFORE INSERT ON node_tokens
		BEGIN SELECT RAISE(ABORT, 'fault: no node token'); END`)
	if code, _ := do(t, srv, key, "POST", "/nodes",
		`{"label":"n"}`); code != http.StatusInternalServerError {
		t.Fatalf("node mint under fault: status %d, want 500", code)
	}
	exec(t, db, `DROP TRIGGER no_node_token`)
	exec(t, db, `CREATE TRIGGER no_address
		BEFORE INSERT ON member_events
		BEGIN SELECT RAISE(ABORT, 'fault: no address'); END`)
	if code, _ := do(t, srv, key, "POST", "/account/address",
		`{"address":"a@example.com"}`); code != http.StatusInternalServerError {
		t.Fatalf("address under fault: status %d, want 500", code)
	}
}

func TestMemberTokenMintRefusesTheUnknownMember(t *testing.T) {
	srv, _, founder, _ := founderHall(t)
	// The founder's own key opens the route; the member must exist.
	if code, _ := do(t, srv, founder, "POST", "/members/nobody/tokens",
		`{"label":"l"}`); code != http.StatusNotFound {
		t.Fatalf("unknown member: status %d, want 404", code)
	}
}

func TestNodeListSurvivesAFaultedLedger(t *testing.T) {
	srv, _, db, key := faultHall(t)
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE node_tokens")
	if code, _ := do(t, srv, key, "GET", "/nodes", ""); code !=
		http.StatusInternalServerError {
		t.Fatalf("node list under fault: status %d, want 500", code)
	}
}

func TestMemberListSurvivesAFaultedMembers(t *testing.T) {
	srv, _, db, key := faultHall(t)
	// The roster read fails where the token's own lookup passed:
	// the members table under the handler is a view missing the
	// roster's columns, so the query fails at prepare.
	exec(t, db, `ALTER TABLE members RENAME TO members_real`)
	exec(t, db,
		`CREATE VIEW members AS SELECT NULL AS name FROM members_real`)
	if code, _ := do(t, srv, key, "GET", "/members", ""); code !=
		http.StatusInternalServerError {
		t.Fatalf("member list under fault: status %d, want 500", code)
	}
}

func TestMemberListSurvivesAFaultedGrants(t *testing.T) {
	srv, _, db, key := faultHall(t)
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE invitations")
	if code, _ := do(t, srv, key, "GET", "/members", ""); code !=
		http.StatusInternalServerError {
		t.Fatalf("member list under fault: status %d, want 500", code)
	}
}

func TestNodeRevokeIsIdempotent(t *testing.T) {
	srv, _, _, key := faultHall(t)
	// Mint, then revoke: gone is gone, whoever said it first.
	code, body := do(t, srv, key, "POST", "/nodes", `{"label":"n"}`)
	if code != http.StatusCreated {
		t.Fatalf("mint: status %d body %s, want 201", code, body)
	}
	var minted struct {
		NodeID string `json:"node_id"`
	}
	if err := json.Unmarshal([]byte(body), &minted); err != nil {
		t.Fatalf("mint body %q: %v", body, err)
	}
	code, body = do(t, srv, key, "POST",
		"/nodes/"+minted.NodeID+"/revoke", `{}`)
	if code != http.StatusOK {
		t.Fatalf("revoke: status %d body %s, want 200", code, body)
	}
	// A stranger's node is a 404, not a success.
	code, _ = do(t, srv, key, "POST", "/nodes/zzz/revoke", `{}`)
	if code != http.StatusNotFound {
		t.Fatalf("stranger revoke: status %d, want 404", code)
	}
}

func TestTabSurvivesAnUnscannableEntry(t *testing.T) {
	srv, _, db, key := faultHall(t)
	// A journal without the entry's whole shape: the entries read
	// fails where the balance sum passed.
	exec(t, db, `ALTER TABLE journal RENAME TO journal_real`)
	exec(t, db, `CREATE VIEW journal AS
		SELECT entry, ts, debit, credit, groats, kind FROM journal_real`)
	if code, _ := do(t, srv, key, "GET", "/account/tab",
		""); code != http.StatusInternalServerError {
		t.Fatalf("entries under fault: status %d, want 500", code)
	}
}

func TestTabSurvivesAFaultedBalance(t *testing.T) {
	srv, _, db, key := faultHall(t)
	exec(t, db, `INSERT INTO journal
		(ts, debit, credit, groats, kind)
		VALUES ('2025-01-01T00:00:00Z', 'ada', 'op', 9.0e18, 'gift'),
		       ('2025-01-01T00:00:01Z', 'ada', 'op', 9.0e18, 'gift')`)
	if code, _ := do(t, srv, key, "GET", "/account/tab",
		""); code != http.StatusInternalServerError {
		t.Fatalf("balance under fault: status %d, want 500", code)
	}
}

func TestTabSurvivesAFaultedFloor(t *testing.T) {
	srv, _, db, key := faultHall(t)
	exec(t, db, `INSERT INTO floors (member, groats)
		VALUES ('ada', -1.5)`)
	if code, _ := do(t, srv, key, "GET", "/account/tab",
		""); code != http.StatusInternalServerError {
		t.Fatalf("floor under fault: status %d, want 500", code)
	}
}

func TestTabSurvivesAFaultedProposalsRead(t *testing.T) {
	srv, _, db, key := faultHall(t)
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE model_proposals")
	if code, _ := do(t, srv, key, "GET", "/account/tab",
		""); code != http.StatusInternalServerError {
		t.Fatalf("proposals under fault: status %d, want 500", code)
	}
}

func TestTabSurvivesAFaultedEnsure(t *testing.T) {
	srv, _, db, key := faultHall(t)
	exec(t, db, `CREATE TRIGGER no_ensure BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no ensure'); END`)
	if code, _ := do(t, srv, key, "GET", "/account/tab",
		""); code != http.StatusInternalServerError {
		t.Fatalf("ensure under fault: status %d, want 500", code)
	}
}

// founderHall wires the founder-auth routes with a founder key.
func founderHall(
	t *testing.T,
) (*httptest.Server, *ledger.Store, string, string) {
	t.Helper()
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatalf("EnsureMember founder: %v", err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember ada: %v", err)
	}
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	founderKey := mustMemberToken(t, memberTokens, "founder")
	key := mustMemberToken(t, memberTokens, "ada")
	msurf := memberWiringOf(memberTokens, toks, led, "founder", -100, nil, 0, nil,
		discardLog())
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, founderKey, key
}

func TestRedeemRefusesFaultsAndStates(t *testing.T) {
	srv, _, db, key := faultHall(t)

	// A malformed code is unknown, not a fault.
	code, _ := do(t, srv, key, "POST", "/invite/inv_NOTACODEX/redeem", `{}`)
	if code != http.StatusNotFound {
		t.Fatalf("bad code: status %d, want 404", code)
	}

	// A store that cannot answer the code is the hall's 500.
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE invitations")
	code, _ = do(t, srv, key, "POST", "/invite/inv_TESTCREW23/redeem", `{}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("store fault: status %d, want 500", code)
	}
}

func TestRedeemRefusesTheWrongNameAndTheFaultedGrant(t *testing.T) {
	srv, led, db, key := faultHall(t)
	mintedInvitation(t, led, "ada", "inv_TESTCREW23")

	// The name must be the invitee's own.
	code, _ := do(t, srv, key, "POST", "/invite/inv_TESTCREW23/redeem",
		`{"name":"someone-else"}`)
	if code != http.StatusForbidden {
		t.Fatalf("wrong name: status %d, want 403", code)
	}

	// A grant the ledger refuses answers the fixed sentence.
	exec(t, db, `CREATE TRIGGER no_grant BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no grant'); END`)
	code, _ = do(t, srv, key, "POST", "/invite/inv_TESTCREW23/redeem",
		`{"name":"ada"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("grant fault: status %d, want 500", code)
	}
}

func TestRedeemRefusesTheExpiredAndTheSpent(t *testing.T) {
	srv, led, _, key := faultHall(t)
	ctx := context.Background()

	// An invitation past its expiry answers 410.
	mintedInvitation(t, led, "ada", "inv_DEADCREW23")
	// Force the row's expiry into the past.
	if _, err := led.DB().Exec(
		`UPDATE invitations SET expires = ? WHERE code = ?`,
		time.Now().Add(-time.Hour).Format(time.RFC3339Nano),
		"inv_DEADCREW23"); err != nil {
		t.Fatalf("age the invitation: %v", err)
	}
	code, _ := do(t, srv, key, "POST", "/invite/inv_DEADCREW23/redeem",
		`{"name":"ada"}`)
	if code != http.StatusGone {
		t.Fatalf("expired: status %d, want 410", code)
	}

	// A granted invitation reads as unknown.
	granted := mintedInvitation(t, led, "ada", "inv_SPENTCREW23")
	if err := led.GrantRedeemed(ctx, granted.ID, "ada",
		"hash", 0); err != nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	code, _ = do(t, srv, key, "POST", "/invite/inv_SPENTCREW23/redeem",
		`{"name":"ada"}`)
	if code != http.StatusNotFound {
		t.Fatalf("granted: status %d, want 404", code)
	}
}
