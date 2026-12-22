package main

// The signup page's wiring (#120): the journey the issue pins,
// end to end over real stores — the founder's self-executed
// invitation, the form beside the rules, the key shown once, the
// ledger's account-accepted row with the key's fingerprint, the
// minted key opening the member API's tab and approving the
// member's own machine, and the founder's provenance read. The store guards
// themselves are pinned in internal/ledger and internal/membertoken;
// the page renders and refusals in internal/foyer.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/protocol"
)

// memberTokenShape is the minted key's shape in a rendered page.
var memberTokenShape = regexp.MustCompile(membertoken.Prefix + "[0-9a-f]{64}")

// signupHall boots the surfaces the way runServer wires them —
// node, invitations, the public pages with the mint, and the
// member API — over a fresh ledger and key store.
// Returns the server, the stores, the ledger's path (the founder
// CLI's read), and the founder's key.
func signupHall(t *testing.T) (
	srv *httptest.Server,
	led *ledger.Store,
	memberTokens *membertoken.File,
	h *hub.Hub,
	ledgerPath, memberTokensPath, fkey string,
) {
	t.Helper()
	ledgerPath = filepath.Join(t.TempDir(), "ledger.db")
	var err error
	led, err = ledger.Open(ledgerPath)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokensPath = filepath.Join(t.TempDir(), "member-tokens.json")
	memberTokens, err = membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	apiKeys, err := apikey.CreateFile(
		filepath.Join(t.TempDir(), "apiKeys.json"))
	if err != nil {
		t.Fatalf("apikey.CreateFile: %v", err)
	}
	if err := led.EnsureMember("founder"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	fkey, err = memberTokens.Issue("founder")
	if err != nil {
		t.Fatalf("Issue(founder): %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h = hub.New(hub.Config{})
	t.Cleanup(func() { h.Close() })
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall", limits: invite.Limits{},
		founder: "founder", sender: nil, mailOff: "--smtp-addr",
		log: log, floorDefault: -100,
	}
	msurf := memberWiringOf(memberTokens, apiKeys, led, h, "founder", -100,
		isurf.badgesOf, log)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountInvitationRoutes(mux, isurf)
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led),
		Signup:       signupOf(isurf),
	}, "")
	mountMemberRoutes(mux, msurf)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, memberTokens, h, ledgerPath, memberTokensPath, fkey
}

// htmlDo is one call in the browser shape — the Accept header is
// the seam the HTML/plain split reads.
func htmlDo(
	t *testing.T, srv *httptest.Server, key, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// plainDo is one call without the browser's Accept — the machine
// shape the JSON-answering routes read.
func plainDo(
	t *testing.T, srv *httptest.Server, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// selfInvite runs the founder's draft through the API — the
// self-executing mint — and returns the live code.
func selfInvite(
	t *testing.T, srv *httptest.Server, fkey string,
	invitee, email string,
) string {
	t.Helper()
	sc, body := inviteDo(t, srv, fkey, http.MethodPost, "/invitations",
		`{"invitee":"`+invitee+`","email":"`+email+`",`+
			`"reason":"climbing partner"}`)
	if sc != http.StatusCreated {
		t.Fatalf("founder draft: %d %s", sc, body)
	}
	var att struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &att); err != nil {
		t.Fatalf("decode draft: %v (%s)", err, body)
	}
	return att.Code
}

// captureStdout runs fn with stdout piped and returns what it
// printed — the CLI verbs' read. (The shared captureStdout in
// invites_test.go serves the exit-code shape.)

// TestSignupJourney is the no-chat journey's Go-side pin (#120):
// invite → signup page → key shown once → the ledger's accepted
// row → the key opening the tab → the key approving the member's
// own machine. Serving rides the signup-lane script.
func TestSignupJourney(t *testing.T) {
	srv, led, memberTokens, h, _, _, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	// The page: the attestation, the rules, the form.
	sc, page := htmlDo(t, srv, "", http.MethodGet,
		"/signup/"+code, "")
	if sc != http.StatusOK {
		t.Fatalf("GET signup: %d %s", sc, page)
	}
	for _, want := range []string{
		"invited by <strong>founder</strong>",
		"the house rules",
		`value="cy@example.com" readonly`,
		`name="name" value="cy"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("signup page lacks %q", want)
		}
	}

	// The form: one POST, the key on the page — once.
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusOK {
		t.Fatalf("POST signup: %d %s", sc, page)
	}
	cyToken := memberTokenShape.FindString(page)
	if cyToken == "" {
		t.Fatalf("the joined page carries no member token: %s", page)
	}
	if n := len(memberTokenShape.FindAllString(page, -1)); n != 1 {
		t.Fatalf("the key renders %d times; once is the contract", n)
	}
	// The minted key is one credential with the CLI-minted ones:
	// it opens the member API and names its member (#158: the tab,
	// not a page).
	_, acct := htmlDo(t, srv, cyToken, http.MethodGet, "/account/tab", "")
	if !strings.Contains(acct, "cy") {
		t.Errorf("the minted key does not open the tab: %s", acct)
	}
	// The member-tokens file holds it — the founder and the ledger read one
	// credential space.
	if _, ok := memberTokens.Lookup(cyToken); !ok {
		t.Errorf("the minted key does not resolve in the key store")
	}
	if !strings.Contains(page, "shown once, and never again") {
		t.Errorf("the joined page does not say the key shows once")
	}

	// The ledger's accepted row: sponsor, reason, accepted stamp,
	// and the fingerprint of the key it minted — the same hash the
	// member-tokens file holds.
	grants, err := led.Grants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("Grants = %+v, %v; want cy's row", grants, err)
	}
	g := grants[0]
	if g.Invitee != "cy" || g.Sponsor != "founder" ||
		g.Reason != "climbing partner" || g.GrantedAt == "" ||
		g.TokenHash != membertoken.Fingerprint(cyToken) {
		t.Fatalf("accepted row = %+v; want cy under the founder's word "+
			"with the key's fingerprint", g)
	}

	// A second submission is the honest refusal, and no second key
	// lands.
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusNotFound ||
		!strings.Contains(page, "grants exactly once") {
		t.Fatalf("second POST: %d %s; want the once refusal", sc, page)
	}
	if len(memberTokenShape.FindAllString(page, -1)) != 0 {
		t.Errorf("a refused signup leaked a key: %s", page)
	}

	// The name is the attestation's word: another person cannot
	// mint themselves with a live code.
	code2 := selfInvite(t, srv, fkey, "dee", "dee@example.com")
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code2, "name=mallory&agree=yes")
	if sc != http.StatusForbidden ||
		!strings.Contains(page, "mints dee") {
		t.Fatalf("mismatch: %d %s", sc, page)
	}

	// The machine shape: the same POST without an Accept header
	// reads the mint as JSON — the redemption route's reply shape,
	// byte for byte (the tags, not struct-field luck).
	sc, body := plainDo(t, srv, http.MethodPost,
		"/signup/"+code2, "name=dee&agree=yes")
	if sc != http.StatusCreated {
		t.Fatalf("machine POST: %d %s", sc, body)
	}
	for _, want := range []string{
		`"member": "dee"`, `"token": "` + membertoken.Prefix,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("machine reply is not the redeem shape: %s", body)
		}
	}
	var reply struct {
		Member string `json:"member"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil ||
		reply.Member != "dee" || !strings.HasPrefix(reply.Token, membertoken.Prefix) {
		t.Fatalf("machine reply = %s (%v)", body, err)
	}
	if _, ok := memberTokens.Lookup(reply.Token); !ok {
		t.Errorf("the machine door's key does not resolve in the key store")
	}

	// Self-approval: the machine asks, the minted key answers —
	// no founder in the loop (#116's page, driven here through the
	// member API the confirm page shares).
	linkCode, closeLink := openLink(t, h, srv)
	defer closeLink()
	sc, body = htmlDo(t, srv, cyToken, http.MethodPost,
		"/links/"+linkCode+"/approve", "")
	if sc != http.StatusOK || !strings.Contains(body, `"member": "cy"`) {
		t.Fatalf("self-approval: %d %s", sc, body)
	}
}

// TestSignupDeadCodes pins the lifecycle's refusals on the wired
// hall: spent is the one unknown answer, expired is the honest 410
// through GET and POST alike, and a refusal mints nothing.
func TestSignupDeadCodes(t *testing.T) {
	srv, led, _, _, _, _, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	// Burn the code behind the surface's back — the store is the
	// one truth about spend.
	inv, err := led.InvitationByCode(code)
	if err != nil || inv == nil {
		t.Fatalf("InvitationByCode: %v", err)
	}
	if err := led.GrantInvitation(inv.ID, "aa64"); err != nil {
		t.Fatalf("pre-grant: %v", err)
	}
	sc, page := htmlDo(t, srv, "", http.MethodGet, "/signup/"+code, "")
	if sc != http.StatusNotFound ||
		!strings.Contains(page, "grants exactly once") {
		t.Fatalf("spent GET: %d %s", sc, page)
	}
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusNotFound {
		t.Fatalf("spent POST: %d %s", sc, page)
	}

	// An expired code: the honest 410, and nothing minted.
	if _, err := led.SelfExecuteInvitation(
		"old", "old@example.com", "gone", "founder",
		"inv_LONGPAST23", time.Now().Add(-time.Minute),
	); err != nil {
		t.Fatalf("seed expired: %v", err)
	}
	sc, page = htmlDo(t, srv, "", http.MethodGet,
		"/signup/inv_LONGPAST23", "")
	if sc != http.StatusGone || !strings.Contains(page, "expired") {
		t.Fatalf("expired GET: %d %s", sc, page)
	}
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/inv_LONGPAST23", "name=old&agree=yes")
	if sc != http.StatusGone || !strings.Contains(page, "expired") {
		t.Fatalf("expired POST: %d %s", sc, page)
	}
	// A refusal mints nothing: only the founder was ever a member.
	if members, err := led.Members(); err != nil || len(members) != 1 ||
		members[0] != "founder" {
		t.Errorf("a refused signup minted a member row: %+v, %v",
			members, err)
	}
}

// TestMemberListProvenance pins the founder's provenance read
// (#120): granted members carry their sponsor/cosigner word, the
// trust root's own line says why it has none.
func TestMemberListProvenance(t *testing.T) {
	srv, _, _, _, ledgerPath, _, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")
	sc, page := htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusOK {
		t.Fatalf("POST signup: %d %s", sc, page)
	}

	out := captureStdout(t, func() int {
		return runMemberList([]string{"--ledger", ledgerPath})
	})
	if out.code != 0 {
		t.Errorf("member list exit = %d", out.code)
	}
	if !strings.Contains(out.exit,
		"cy\tinvited by founder (the founder's own invitation)") {
		t.Errorf("member list lacks cy's provenance:\n%s", out.exit)
	}
	if !strings.Contains(out.exit,
		"founder\tno attested invitation (founder mint or token issue)") {
		t.Errorf("member list lacks the founder's honest line:\n%s", out.exit)
	}
}

// TestSignupGrantsExactlyOnceUnderRace drives the property both
// mints lean on: eight concurrent form POSTs on one live code —
// exactly one success, one token left on the member-tokens file (every loser's
// mint is revoked), one accepted row with the winner's fingerprint.
// The losers' refusals are the honest answers, whichever gate
// caught them: the pre-check's unknown, or the once-gate's 409.
func TestSignupGrantsExactlyOnceUnderRace(t *testing.T) {
	srv, led, _, _, _, memberTokensPath, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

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
				srv.URL+"/signup/"+code,
				strings.NewReader("name=cy&agree=yes"))
			if err != nil {
				results <- outcome{}
				return
			}
			req.Header.Set("Content-Type",
				"application/x-www-form-urlencoded")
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
		if r.status == http.StatusOK || r.status == http.StatusCreated {
			wins++
			if mk := memberTokenShape.FindString(r.body); mk == "" {
				t.Errorf("a winning answer carried no key: %s", r.body)
			}
		} else if strings.Contains(r.body, membertoken.Prefix) {
			t.Errorf("a refused answer leaked a key: %d %s", r.status, r.body)
		}
	}
	if wins != 1 {
		t.Fatalf("%d of %d racers minted; a code grants exactly once",
			wins, racers)
	}

	// The member-tokens file holds the winner's key and nothing else — every
	// loser's mint was revoked (the property the docs promise: the
	// loser leaves with nothing).
	raw, err := os.ReadFile(memberTokensPath)
	if err != nil {
		t.Fatalf("read member-tokens file: %v", err)
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("parse member-tokens file: %v", err)
	}
	if len(entries) != 2 {
		// The founder's key plus exactly one survivor.
		t.Fatalf("the member-tokens file holds %d entries; want the founder's "+
			"and the winner's alone", len(entries))
	}

	grants, err := led.Grants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("Grants = %+v, %v; want the one accepted account",
			grants, err)
	}
	if grants[0].Invitee != "cy" || grants[0].TokenHash == "" {
		t.Fatalf("accepted row = %+v; want cy with a fingerprint",
			grants[0])
	}
}

// openLink dials /node, sends link.request, and returns the code
// link.pending carries plus a close that ends the linking session.
// The connection stays open: the connection is the linking session,
// and its code dies with it.
func openLink(t *testing.T, h *hub.Hub, srv *httptest.Server) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	conn, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err != nil {
		cancel()
		t.Fatalf("dial /node: %v", err)
	}
	b, err := protocol.Marshal(&protocol.LinkRequest{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkRequest,
			MID: "m_t", TS: time.Now().UTC(),
		},
	})
	if err != nil {
		cancel()
		t.Fatalf("marshal link.request: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		cancel()
		t.Fatalf("write link.request: %v", err)
	}
	typ, rb, err := conn.Read(ctx)
	if err != nil {
		cancel()
		t.Fatalf("read link.pending: %v", err)
	}
	msg, err := protocol.Decode(rb)
	if err != nil || typ != websocket.MessageText {
		cancel()
		t.Fatalf("link.pending did not decode: %v", err)
	}
	p, ok := msg.(*protocol.LinkPending)
	if !ok {
		cancel()
		t.Fatalf("want link.pending, got %T", msg)
	}
	return p.Code, func() {
		cancel()
		conn.CloseNow()
	}
}
