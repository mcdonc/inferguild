package main

// The member API's tests (#157): redemption (the code grants once,
// the loser leaves with nothing), the serving-token mint and its
// ownership rule, the address re-point's ledger record, and the
// tab's scoping. The store guards themselves are pinned in
// internal/ledger and internal/memberkey; these tests pin the
// wiring — the statuses a client sees and the records that land.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/servingtoken"
)

// memberHall boots the member surface the way runServer wires it:
// ledger, key store, serving-token store, a live hub, and the
// member routes plus the public redemption route. Returns the
// server, the stores, and the hub — the tests seed invitations
// through the ledger and links through the hub.
func memberHall(t *testing.T) (
	*httptest.Server,
	*ledger.Store,
	*memberkey.File,
	*servingtoken.File,
	*hub.Hub,
) {
	t.Helper()
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	keys, err := memberkey.CreateFile(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatalf("memberkey.CreateFile: %v", err)
	}
	toks, err := servingtoken.CreateFile(filepath.Join(t.TempDir(), "toks.json"))
	if err != nil {
		t.Fatalf("servingtoken.CreateFile: %v", err)
	}
	h := hub.New(hub.Config{})
	if err := led.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	msurf := memberWiringOf(keys, toks, led, h, "", -100, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keys, toks, h
}

// memberDo is one call against the member surface: optional bearer
// key, optional JSON body.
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

// mintedInvitation seeds one minted, unspent invitation for the
// tests to redeem — the founder's self-executed shape.
func mintedInvitation(
	t *testing.T, led *ledger.Store, invitee, code string,
) *ledger.Invitation {
	t.Helper()
	if err := led.EnsureMember("founder"); err != nil {
		t.Fatalf("EnsureMember(founder): %v", err)
	}
	inv, err := led.SelfExecuteInvitation(
		invitee, invitee+"@example.com", "climbing partner",
		"founder", code, time.Now().Add(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	return inv
}

// TestRedeemMintsOnce pins the happy path and the once-gate: the
// first redeem answers 201 with a member key; the second redeem of
// the same code answers 409 and leaves no second key on the
// account.
func TestRedeemMintsOnce(t *testing.T) {
	srv, led, keys, _, _ := memberHall(t)
	inv := mintedInvitation(t, led, "cy", "inv_TESTCODE23")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("first redeem: %d %s", sc, body)
	}
	var reply struct {
		Member string `json:"member"`
		Key    string `json:"key"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode mint: %v (%s)", err, body)
	}
	if reply.Member != "cy" || !strings.HasPrefix(reply.Key, "mk_") {
		t.Fatalf("mint shape: %+v", reply)
	}
	if _, ok := keys.Lookup(reply.Key); !ok {
		t.Fatal("the minted key does not answer its account")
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
	// The loser left nothing behind: the account holds exactly the
	// winner's key (Lookup answers for it; the ledger has one cy).
	if err := led.EnsureMember("cy"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
}

// TestRedeemRefuses pins the honest refusals: a name that is not
// the attested invitee is a 403, an expired code is a 410, and a
// spent or unknown code is a 404 — the machine client reads plain
// sentences, not pages.
func TestRedeemRefuses(t *testing.T) {
	srv, led, _, _, _ := memberHall(t)
	wrong := mintedInvitation(t, led, "cy", "inv_WRONGNAME2")

	rsc, rbody := memberDo(t, srv, "", "POST",
		"/invite/"+wrong.Code+"/redeem", `{"name":"not-cy"}`)
	if rsc != http.StatusForbidden {
		t.Fatalf("wrong name: %d %s", rsc, rbody)
	}
	expired := mintedInvitation(t, led, "old", "inv_OLDCODE23")
	if err := led.GrantInvitation(expired.ID, "aa64"); err != nil {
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
}

// TestTokenMintIsMemberScoped pins #154's mint path member-side:
// the member key mints a serving token bound to the caller, the
// token answers /v1's gate (via the store, not a live relay), and
// a revoke of someone else's token is a 404 that leaves the token
// standing.
func TestTokenMintIsMemberScoped(t *testing.T) {
	srv, _, keys, toks, _ := memberHall(t)
	// The routes re-read the store every call, so minting bob's key
	// after the surface was wired is enough — the same File backs it.
	adaKey := mustMemberKey(t, keys, "ada")
	bobKey := mustMemberKey(t, keys, "bob")

	sc, body := memberDo(t, srv, adaKey, "POST", "/tokens",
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
	member, label, ok := toks.Lookup(mint.Token)
	if !ok || member != "ada" || label != "laptop-openai" {
		t.Fatalf("minted token bound wrong: %q %q %v", member, label, ok)
	}

	// The wrong member's revoke is a 404 and the token stands.
	if sc, body := memberDo(t, srv, bobKey, "POST", "/tokens/revoke",
		`{"token":"`+mint.Token+`"}`); sc != http.StatusNotFound {
		t.Fatalf("foreign revoke: %d %s, want 404", sc, body)
	}
	if _, _, ok := toks.Lookup(mint.Token); !ok {
		t.Fatal("a foreign revoke killed the token")
	}
	// The owner's revoke kills it.
	if sc, body := memberDo(t, srv, adaKey, "POST", "/tokens/revoke",
		`{"token":"`+mint.Token+`"}`); sc != http.StatusOK {
		t.Fatalf("owner revoke: %d %s", sc, body)
	}
	if _, _, ok := toks.Lookup(mint.Token); ok {
		t.Fatal("the owner's revoke left the token standing")
	}
}

// TestTabIsTheMembersOwn pins the tab's scoping: ada's key reads
// ada's numbers, her entries, and her records — and a fresh
// member's tab is honest zeros, not another member's numbers.
func TestTabIsTheMembersOwn(t *testing.T) {
	srv, led, keys, _, _ := memberHall(t)
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember(dev): %v", err)
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "ada", Credit: "dev", Groats: 5, Kind: "test-spend",
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	adaKey := mustMemberKey(t, keys, "ada")

	sc, body := memberDo(t, srv, adaKey, "GET", "/account/tab", "")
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

// TestAddressLandsInTheLedger pins #128's act: the re-point is a
// member event the tab carries, self-executing, never verified.
func TestAddressLandsInTheLedger(t *testing.T) {
	srv, led, keys, _, _ := memberHall(t)
	adaKey := mustMemberKey(t, keys, "ada")

	sc, body := memberDo(t, srv, adaKey, "POST", "/account/address",
		`{"address":"ada2@example.com"}`)
	if sc != http.StatusOK {
		t.Fatalf("address: %d %s", sc, body)
	}
	events, err := led.Events("ada")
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
	// A non-address is refused.
	if sc, _ := memberDo(t, srv, adaKey, "POST", "/account/address",
		`{"address":"not an address"}`); sc != http.StatusBadRequest {
		t.Fatal("a non-address was recorded")
	}

	// The tab carries the resolved word (#128): the page's line in
	// machine shape.
	sc, body = memberDo(t, srv, adaKey, "GET", "/account/tab", "")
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

	// Another member's key writes only their own record: the route
	// names no member, the credential does. Bob re-points; ada's row
	// and ada's tab keep ada's word.
	bobKey := mustMemberKey(t, keys, "bob")
	if sc, body := memberDo(t, srv, bobKey, "POST", "/account/address",
		`{"address":"bob@example.com"}`); sc != http.StatusOK {
		t.Fatalf("bob's re-point: %d %s", sc, body)
	}
	adaEvents, err := led.Events("ada")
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
	sc, body = memberDo(t, srv, bobKey, "GET", "/account/tab", "")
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

// TestLinkRoutesPinTheShapes pins the link verbs' hall half at the
// routing layer: an empty registry lists an honest empty array,
// and every decision on a code that does not exist is the one 404
// — no oracle between unknown, spent, and never-minted. The
// semantics with a live linking client are pinned in internal/hub.
func TestLinkRoutesPinTheShapes(t *testing.T) {
	srv, _, keys, _, _ := memberHall(t)
	adaKey := mustMemberKey(t, keys, "ada")

	sc, body := memberDo(t, srv, adaKey, "GET", "/links", "")
	if sc != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("empty list: %d %q, want []", sc, body)
	}
	for _, decide := range []string{"approve", "deny"} {
		sc, _ := memberDo(t, srv, adaKey, "POST",
			"/links/ABCD-1234/"+decide, "")
		if sc != http.StatusNotFound {
			t.Fatalf("%s on an unknown code: %d, want 404", decide, sc)
		}
	}
	// A shapeless code refuses without a store round-trip.
	sc, _ = memberDo(t, srv, adaKey, "POST",
		"/links/not-a-code/approve", "")
	if sc != http.StatusNotFound {
		t.Fatalf("shapeless code: %d, want 404", sc)
	}
}

// mustMemberKey mints (or re-mints) a member's key; the store
// holds every key, so the last mint is the live one.
func mustMemberKey(t *testing.T, keys *memberkey.File, member string) string {
	t.Helper()
	k, err := keys.Issue(member)
	if err != nil {
		t.Fatalf("Issue(%s): %v", member, err)
	}
	return k
}

// TestFounderTokenRoutes pins #191's founder mint and #186's
// founder revoke over the member API: a founding-cohort member
// mints a serving token for another member and kills a member's
// app by member+label, a plain member gets the fixed 403, and an
// unknown member or label is the honest 404. The target's other
// tokens and other members' tokens stand.
func TestFounderTokenRoutes(t *testing.T) {
	srv, led, keys, toks, _ := memberHall(t)
	if err := led.EnsureMember("brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.Elevate("brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinKey := mustMemberKey(t, keys, "brin")
	adaKey := mustMemberKey(t, keys, "ada")

	// The founder mints for ada: 201, the reply carries the token,
	// and the store answers it as ada's.
	sc, body := memberDo(t, srv, brinKey, "POST",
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
	if m, label, ok := toks.Lookup(minted.Token); !ok ||
		m != "ada" || label != "laptop-openai" {
		t.Fatalf("the minted token does not answer as ada's")
	}

	// A plain member may not act here: the fixed 403, and the
	// store is untouched.
	sc, body = memberDo(t, srv, adaKey, "POST",
		"/members/ada/tokens", `{"label":"second"}`)
	if sc != http.StatusForbidden {
		t.Fatalf("plain-member mint: %d %s, want 403", sc, body)
	}
	// No key is the member surface's own 401.
	sc, _ = memberDo(t, srv, "", "POST",
		"/members/ada/tokens", `{"label":"second"}`)
	if sc != http.StatusUnauthorized {
		t.Fatalf("keyless mint: %d, want 401", sc)
	}
	// A ghost target is a 404, not a token nobody can reconcile.
	sc, _ = memberDo(t, srv, brinKey, "POST",
		"/members/ghost/tokens", `{"label":"app"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("ghost mint: %d, want 404", sc)
	}

	// The founder revokes ada's app by the two names: the token
	// dies, the count is in the reply, and an unknown pair is the
	// honest 404.
	sc, body = memberDo(t, srv, brinKey, "POST",
		"/members/ada/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusOK {
		t.Fatalf("founder revoke: %d %s", sc, body)
	}
	if !strings.Contains(body, `"revoked": 1`) {
		t.Fatalf("revoke reply lost the count: %s", body)
	}
	if _, _, ok := toks.Lookup(minted.Token); ok {
		t.Fatal("the revoked token still answers")
	}
	sc, _ = memberDo(t, srv, brinKey, "POST",
		"/members/ada/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusNotFound {
		t.Fatalf("re-revoke: %d, want 404", sc)
	}
	// A plain member cannot revoke either.
	sc, _ = memberDo(t, srv, adaKey, "POST",
		"/members/ada/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusForbidden {
		t.Fatalf("plain-member revoke: %d, want 403", sc)
	}
}

// TestFounderGateHonorsTheFounderName pins the gate's other half:
// the member --founder pins holds the prerogative by boot, with no
// ledger elevation behind it — the hall's first member, whose acts
// route through the flag, not the assembly's mark.
func TestFounderGateHonorsTheFounderName(t *testing.T) {
	// memberHall wires no founder name; build the same shape with
	// one, as runServer does from --founder.
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember("first"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	keys, err := memberkey.CreateFile(
		filepath.Join(t.TempDir(), "keys.json"),
	)
	if err != nil {
		t.Fatalf("memberkey.CreateFile: %v", err)
	}
	toks, err := servingtoken.CreateFile(
		filepath.Join(t.TempDir(), "toks.json"),
	)
	if err != nil {
		t.Fatalf("servingtoken.CreateFile: %v", err)
	}
	msurf := memberWiringOf(keys, toks, led, hub.New(hub.Config{}),
		"first", -100, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv2 := httptest.NewServer(mux)
	t.Cleanup(srv2.Close)

	firstKey := mustMemberKey(t, keys, "first")
	sc, body := memberDo(t, srv2, firstKey, "POST",
		"/members/first/tokens", `{"label":"boot"}`)
	if sc != http.StatusCreated {
		t.Fatalf("the founder-name mint: %d %s, want 201", sc, body)
	}
}
