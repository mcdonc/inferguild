package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

func memberHall(t *testing.T) (
	*httptest.Server,
	*ledger.Store,
	membertoken.Store,
	apikey.Store,
) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	msurf := memberWiringOf(memberTokens, toks, led, "", -100, nil, 0, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, memberTokens, toks
}

func memberDo(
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

func mintedInvitation(
	t *testing.T, led *ledger.Store, invitee, code string,
) *ledger.Invitation {
	ctx := context.Background()
	t.Helper()
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatalf("EnsureMember(founder): %v", err)
	}
	inv, err := led.SelfExecuteInvitation(ctx,
		invitee, invitee+"@example.com", "climbing partner",
		"founder", code, time.Now().Add(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	return inv
}

func TestRedeemMintsOnce(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	inv := mintedInvitation(t, led, "cy", "inv_TESTCREW23")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("first redeem: %d %s", sc, body)
	}
	var reply struct {
		Member string `json:"member"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode mint: %v (%s)", err, body)
	}
	if reply.Member != "cy" ||
		!strings.HasPrefix(reply.Token, membertoken.Prefix) {
		t.Fatalf("mint shape: %+v", reply)
	}
	if _, ok := memberTokens.Lookup(ctx, reply.Token); !ok {
		t.Fatal("the minted token does not answer its account")
	}

	// The second redeem sees a spent code: unknown, like one that
	// never existed — the no-oracle rule the confirm page holds.
	// (The 409 is the race path only: two redeems in flight, one
	// grant wins, the other's grant fails the once-gate.)
	sc, body = memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("second redeem: %d %s, want 404", sc, body)
	}

	if err := led.EnsureMember(ctx, "cy"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
}

// TestRedeemGrantsExactlyOnceUnderRace drives the JSON door's
// once-gate the way the signup form's race test drives the
// browser's: eight concurrent redeems of one code, exactly one
// mint, and the losers leave nothing behind — the ledger holds
// one member-token row, and the transaction (not a hand-undo)
// is what emptied them (#232).
func TestRedeemGrantsExactlyOnceUnderRace(t *testing.T) {
	srv, led, _, _ := memberHall(t)
	inv := mintedInvitation(t, led, "cy", "inv_RACECREW99")

	const racers = 8
	type outcome struct {
		status int
		body   string
	}
	results := make(chan outcome, racers)
	for i := 0; i < racers; i++ {
		go func() {
			// No t.Fatal here: a Goexit in a racer would hang the
			// receive loop. Errors travel through the channel as a
			// zero status and fail below, in the test goroutine.
			req, err := http.NewRequest(http.MethodPost,
				srv.URL+"/invite/"+inv.Code+"/redeem",
				strings.NewReader(`{"name":"cy"}`))
			if err != nil {
				results <- outcome{}
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := srv.Client().Do(req)
			if err != nil {
				results <- outcome{}
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				results <- outcome{}
				return
			}
			results <- outcome{resp.StatusCode, string(b)}
		}()
	}
	wins := 0
	for i := 0; i < racers; i++ {
		r := <-results
		if r.status == 0 {
			t.Errorf("a racer's request failed at the transport")
			continue
		}
		if r.status == http.StatusCreated {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d of %d racers minted; a code grants exactly once",
			wins, racers)
	}
	var rows int
	if err := led.DB().QueryRow(
		`SELECT count(*) FROM member_tokens`,
	).Scan(&rows); err != nil {
		t.Fatalf("count member_tokens: %v", err)
	}
	if rows != 1 {
		t.Fatalf("the ledger holds %d member tokens; a lost race must "+
			"leave nothing behind", rows)
	}
}

func TestRedeemRefuses(t *testing.T) {
	ctx := context.Background()
	srv, led, _, _ := memberHall(t)
	wrong := mintedInvitation(t, led, "cy", "inv_WR9NGNAME2")

	rsc, rbody := memberDo(t, srv, "", "POST",
		"/invite/"+wrong.Code+"/redeem", `{"name":"not-cy"}`)
	if rsc != http.StatusForbidden {
		t.Fatalf("wrong name: %d %s", rsc, rbody)
	}
	expired := mintedInvitation(t, led, "old", "inv_SPENTAGE23")
	if err := led.GrantInvitation(ctx, expired.ID, "aa64"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	rsc, rbody = memberDo(t, srv, "", "POST",
		"/invite/"+expired.Code+"/redeem", `{"name":"old"}`)
	if rsc != http.StatusNotFound {
		t.Fatalf("spent code: %d %s, want 404", rsc, rbody)
	}
	if sc, body := memberDo(t, srv, "", "POST",
		"/invite/inv_NEVERWAS23/redeem", `{"name":"cy"}`); sc != http.StatusNotFound {
		t.Fatalf("unknown code: %d %s, want 404", sc, body)
	}
	// The mint's alphabet refuses a never-minted shape — a code
	// the mint cannot draw answers like any unknown (no oracle).
	if sc, body := memberDo(t, srv, "", "POST",
		"/invite/inv_OLDCAFE99/redeem", `{"name":"cy"}`); sc != http.StatusNotFound {
		t.Fatalf("shape-refused code: %d %s, want 404", sc, body)
	}
}

func TestTokenMintIsMemberScoped(t *testing.T) {
	ctx := context.Background()
	srv, _, memberTokens, toks := memberHall(t)

	adaToken := mustMemberToken(t, memberTokens, "ada")
	bobToken := mustMemberToken(t, memberTokens, "bob")

	sc, body := memberDo(t, srv, adaToken, "POST", "/tokens",
		`{"label":"laptop-openai"}`)
	if sc != http.StatusCreated {
		t.Fatalf("mint: %d %s", sc, body)
	}
	var mint struct {
		Token string `json:"token"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal([]byte(body), &mint); err != nil {
		t.Fatalf("decode mint: %v (%s)", err, body)
	}
	member, label, ok, _ := toks.Lookup(ctx, mint.Token)
	if !ok || member != "ada" || label != "laptop-openai" {
		t.Fatalf("minted token bound wrong: %q %q %v", member, label, ok)
	}

	if sc, body := memberDo(t, srv, bobToken, "POST", "/tokens/revoke",
		`{"token":"`+mint.Token+`"}`); sc != http.StatusNotFound {
		t.Fatalf("foreign revoke: %d %s, want 404", sc, body)
	}
	if _, _, ok, _ := toks.Lookup(ctx, mint.Token); !ok {
		t.Fatal("a foreign revoke killed the token")
	}

	if sc, body := memberDo(t, srv, adaToken, "POST", "/tokens/revoke",
		`{"token":"`+mint.Token+`"}`); sc != http.StatusOK {
		t.Fatalf("owner revoke: %d %s", sc, body)
	}
	if _, _, ok, _ := toks.Lookup(ctx, mint.Token); ok {
		t.Fatal("the owner's revoke left the token standing")
	}
}

func TestTabIsTheMembersOwn(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember(dev): %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "ada", Credit: "dev", Groats: 5, Kind: "test-spend",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	var tab struct {
		Member  string `json:"member"`
		Balance int64  `json:"balance"`
		Entries []struct {
			Kind string `json:"kind"`
		} `json:"entries"`
		Proposals []struct {
			Model string `json:"model"`
		} `json:"proposals"`
	}
	if err := json.Unmarshal([]byte(body), &tab); err != nil {
		t.Fatalf("decode tab: %v (%s)", err, body)
	}
	if tab.Member != "ada" || tab.Balance != -5 || len(tab.Entries) != 1 {
		t.Fatalf("tab is not ada's slice: %+v", tab)
	}
	if tab.Entries[0].Kind != "test-spend" {
		t.Fatalf("entry kind: %+v", tab.Entries)
	}
}

func TestTabCarriesOnlyTheNewestEntries(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember(dev): %v", err)
	}

	const n = 25
	var ids []int64
	for i := 0; i < n; i++ {
		id, err := led.Append(ctx, ledger.Entry{
			Debit: "ada", Credit: "dev", Groats: 1, Kind: "test-spend",
		})
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	var tab struct {
		Entries []struct {
			ID int64 `json:"id"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(body), &tab); err != nil {
		t.Fatalf("decode tab: %v (%s)", err, body)
	}
	if len(tab.Entries) != 20 {
		t.Fatalf("tab carries %d entries, want 20", len(tab.Entries))
	}

	if tab.Entries[0].ID != ids[n-1] || tab.Entries[19].ID != ids[n-20] {
		t.Fatalf("tab entries are not the newest 20: head %d, tail %d; want %d, %d",
			tab.Entries[0].ID, tab.Entries[19].ID, ids[n-1], ids[n-20])
	}
}

func TestAddressLandsInTheLedger(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "POST", "/account/address",
		`{"address":"ada2@example.com"}`)
	if sc != http.StatusOK {
		t.Fatalf("address: %d %s", sc, body)
	}
	events, err := led.Events(ctx, "ada")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Kind == ledger.EventAddress && e.Detail == "ada2@example.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no address event: %+v", events)
	}

	if sc, _ := memberDo(t, srv, adaToken, "POST", "/account/address",
		`{"address":"not an address"}`); sc != http.StatusBadRequest {
		t.Fatal("a non-address was recorded")
	}

	sc, body = memberDo(t, srv, adaToken, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	var tab struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal([]byte(body), &tab); err != nil {
		t.Fatalf("decode tab: %v (%s)", err, body)
	}
	if tab.Address != "ada2@example.com" {
		t.Fatalf("tab address = %q; want the recorded word", tab.Address)
	}

	bobToken := mustMemberToken(t, memberTokens, "bob")
	if sc, body := memberDo(t, srv, bobToken, "POST", "/account/address",
		`{"address":"bob@example.com"}`); sc != http.StatusOK {
		t.Fatalf("bob's re-point: %d %s", sc, body)
	}
	adaEvents, err := led.Events(ctx, "ada")
	if err != nil {
		t.Fatalf("ada events: %v", err)
	}
	adaWords := 0
	for _, e := range adaEvents {
		if e.Kind == ledger.EventAddress {
			adaWords++
			if e.Detail != "ada2@example.com" {
				t.Fatalf("ada's address row moved: %+v", e)
			}
		}
	}
	if adaWords != 1 {
		t.Fatalf("ada carries %d address rows, want 1: %+v", adaWords, adaEvents)
	}
	sc, body = memberDo(t, srv, bobToken, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("bob's tab: %d %s", sc, body)
	}
	if err := json.Unmarshal([]byte(body), &tab); err != nil {
		t.Fatalf("decode bob's tab: %v (%s)", err, body)
	}
	if tab.Address != "bob@example.com" {
		t.Fatalf("bob's tab address = %q; want his own word", tab.Address)
	}
}

func TestNodeMintRoutePinsTheShapes(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusCreated {
		t.Fatalf("mint: %d %s, want 201", sc, body)
	}
	var minted struct {
		Member string `json:"member"`
		NodeID string `json:"node_id"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &minted); err != nil ||
		minted.Member != "ada" ||
		!strings.HasPrefix(minted.NodeID, "n_") ||
		!strings.HasPrefix(minted.Token, "ntok_") {
		t.Fatalf("mint reply = %s (%v), want ada's node identity", body, err)
	}

	tok, member, ok, _ := credstore.NewNodeTokens(led).Lookup(ctx, minted.NodeID)
	_ = tok
	if !ok || member != "ada" {
		t.Fatalf("the minted identity did not bind: lookup (%q, %q, %v)",
			tok, member, ok)
	}

	sc, body = memberDo(t, srv, adaToken, "POST", "/nodes", "")
	var second struct {
		NodeID string `json:"node_id"`
	}
	if sc != http.StatusCreated ||
		json.Unmarshal([]byte(body), &second) != nil {
		t.Fatalf("second mint: %d %s, want 201", sc, body)
	}
	if second.NodeID == minted.NodeID {
		t.Fatalf("two mints returned one node id: %s", minted.NodeID)
	}

	for i := 0; i < credstore.MaxNodeTokensPerMember-2; i++ {
		sc, _ = memberDo(t, srv, adaToken, "POST", "/nodes", "")
		if sc != http.StatusCreated {
			t.Fatalf("mint %d below the cap: %d", i+3, sc)
		}
	}
	sc, body = memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusConflict {
		t.Fatalf("mint past the cap: %d %s, want 409", sc, body)
	}
	if !strings.Contains(body, "quota of live node identities") {
		t.Fatalf("the quota's sentence: %s", body)
	}
	if !strings.Contains(body, "sweeps the member's tokens and keys") {
		t.Fatalf("the quota's sentence hides the remedy's cost: %s", body)
	}

	sc, _ = memberDo(t, srv, adaToken, "GET", "/links", "")
	if sc != http.StatusNotFound {
		t.Fatalf("GET /links: %d, want 404 (retired, #242)", sc)
	}
	sc, _ = memberDo(t, srv, adaToken, "POST",
		"/links/ABCD-1234/approve", "")
	if sc != http.StatusNotFound {
		t.Fatalf("approve on a retired route: %d, want 404", sc)
	}
}

func mustMemberToken(
	t *testing.T, memberTokens membertoken.Store, member string,
) string {
	ctx := context.Background()
	t.Helper()
	k, err := memberTokens.Issue(ctx, member)
	if err != nil {
		t.Fatalf("Issue(%s): %v", member, err)
	}
	return k
}

func TestFounderTokenRoutes(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, toks := memberHall(t)
	if err := led.EnsureMember(ctx, "brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinToken := mustMemberToken(t, memberTokens, "brin")
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, brinToken, "POST",
		"/members/ada/tokens", `{"label":"laptop-openai"}`)
	if sc != http.StatusCreated {
		t.Fatalf("founder mint: %d %s", sc, body)
	}
	var minted struct {
		Member string `json:"member"`
		Label  string `json:"label"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &minted); err != nil {
		t.Fatalf("mint reply: %v", err)
	}
	if minted.Member != "ada" || minted.Label != "laptop-openai" ||
		minted.Token == "" {
		t.Fatalf("mint reply lost the mint: %s", body)
	}
	if m, label, ok, _ := toks.Lookup(ctx, minted.Token); !ok ||
		m != "ada" || label != "laptop-openai" {
		t.Fatalf("the minted token does not answer as ada's")
	}

	sc, body = memberDo(t, srv, adaToken, "POST",
		"/members/ada/tokens", `{"label":"second"}`)
	if sc != http.StatusForbidden {
		t.Fatalf("plain-member mint: %d %s, want 403", sc, body)
	}

	sc, _ = memberDo(t, srv, "", "POST",
		"/members/ada/tokens", `{"label":"second"}`)
	if sc != http.StatusUnauthorized {
		t.Fatalf("keyless mint: %d, want 401", sc)
	}

	sc, _ = memberDo(t, srv, brinToken, "POST",
		"/members/ghost/tokens", `{"label":"app"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("ghost mint: %d, want 404", sc)
	}

	sc, body = memberDo(t, srv, brinToken, "POST",
		"/members/ada/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusOK {
		t.Fatalf("founder revoke: %d %s", sc, body)
	}
	if !strings.Contains(body, `"revoked": 1`) {
		t.Fatalf("revoke reply lost the count: %s", body)
	}
	if _, _, ok, _ := toks.Lookup(ctx, minted.Token); ok {
		t.Fatal("the revoked token still answers")
	}
	sc, _ = memberDo(t, srv, brinToken, "POST",
		"/members/ada/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("re-revoke: %d, want 404", sc)
	}

	sc, _ = memberDo(t, srv, adaToken, "POST",
		"/members/ada/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusForbidden {
		t.Fatalf("plain-member revoke: %d, want 403", sc)
	}
}

func TestFounderGateHonorsTheFounderName(t *testing.T) {
	ctx := context.Background()

	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "first"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	memberTokens, err := membertoken.CreateFile(
		filepath.Join(t.TempDir(), "member-tokens.json"),
	)
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	toks, err := apikey.CreateFile(
		filepath.Join(t.TempDir(), "toks.json"),
	)
	if err != nil {
		t.Fatalf("apikey.CreateFile: %v", err)
	}
	msurf := memberWiringOf(memberTokens, toks, led,
		"first", -100, nil, 0, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)

	firstToken := mustMemberToken(t, memberTokens, "first")
	sc, body := memberDo(t, srv2, firstToken, "POST",
		"/members/first/tokens", `{"label":"boot"}`)
	if sc != http.StatusCreated {
		t.Fatalf("the founder-name mint: %d %s, want 201", sc, body)
	}
}

// TestIsFounder pins the delist's founder predicate (#504): the
// --founder name answers true without touching the ledger, a
// founding-cohort member answers true through the ledger's mark, a
// plain member answers false, and a surface with no ledger knows
// only the name.
func TestIsFounder(t *testing.T) {
	ctx := context.Background()
	led := mustLedger(t)
	if err := led.EnsureMember(ctx, "brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember(ada): %v", err)
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	s := &memberSurface{led: led, founder: "founder"}

	for _, tc := range []struct {
		member string
		want   bool
	}{
		{"founder", true},
		{"brin", true},
		{"ada", false},
		{"nobody", false},
	} {
		got, err := s.isFounder(ctx, tc.member)
		if err != nil {
			t.Fatalf("isFounder(%s): %v", tc.member, err)
		}
		if got != tc.want {
			t.Errorf("isFounder(%s) = %v, want %v", tc.member, got, tc.want)
		}
	}

	bare := &memberSurface{founder: "founder"}
	if got, err := bare.isFounder(ctx, "brin"); err != nil || got {
		t.Errorf("no ledger: isFounder(brin) = (%v, %v), want (false, nil)",
			got, err)
	}
}
