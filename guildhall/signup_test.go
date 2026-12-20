package main

// The signup page's wiring (#120): the journey the issue pins,
// end to end over real stores — the founder's self-executed
// invitation, the form beside the rules, the key shown once, the
// ledger's account-accepted row with the key's fingerprint, the
// minted key opening the account page and approving the member's
// own machine, and the founder's provenance read. The store guards
// themselves are pinned in internal/ledger and internal/memberkey;
// the page renders and refusals in internal/foyer.

import (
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

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/servingtoken"
)

// memberKeyShape is the minted key's shape in a rendered page.
var memberKeyShape = regexp.MustCompile(`mk_[0-9a-f]{64}`)

// signupHall boots the surfaces the way runServer wires them —
// node, invitations, the public pages with the mint, the member
// API, and the account page — over a fresh ledger and key store.
// Returns the server, the stores, the ledger's path (the founder
// CLI's read), and the founder's key.
func signupHall(t *testing.T) (
	srv *httptest.Server,
	led *ledger.Store,
	keys *memberkey.File,
	h *hub.Hub,
	ledgerPath string,
	fkey string,
) {
	t.Helper()
	ledgerPath = filepath.Join(t.TempDir(), "ledger.db")
	var err error
	led, err = ledger.Open(ledgerPath)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	keys, err = memberkey.CreateFile(keysPath)
	if err != nil {
		t.Fatalf("memberkey.CreateFile: %v", err)
	}
	toks, err := servingtoken.CreateFile(
		filepath.Join(t.TempDir(), "toks.json"))
	if err != nil {
		t.Fatalf("servingtoken.CreateFile: %v", err)
	}
	tokensPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(tokensPath, []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed tokens file: %v", err)
	}
	nodes, err := identity.OpenFile(tokensPath)
	if err != nil {
		t.Fatalf("identity.OpenFile: %v", err)
	}
	if err := led.EnsureMember("founder"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	fkey, err = keys.Issue("founder")
	if err != nil {
		t.Fatalf("Issue(founder): %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h = hub.New(hub.Config{LinkBaseURL: "http://hall.example"})
	t.Cleanup(func() { h.Close() })
	isurf := &inviteSurface{
		keys: keys, led: led, base: "http://hall.example",
		guild: "Longhall", limits: invite.Limits{},
		founder: "founder", sender: nil, mailOff: "-smtp-addr",
		log: log, floorDefault: -100,
	}
	msurf := memberWiringOf(keys, toks, led, h, "http://hall.example",
		-100, log)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountInvitationRoutes(mux, isurf)
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led),
		Signup:       signupOf(isurf),
	}, "")
	mountMemberRoutes(mux, msurf)
	mountAccountSurface(mux, keys, nodes, led, h, -100, isurf)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keys, h, ledgerPath, fkey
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
// row → the key opening the account page → the key approving the
// member's own machine. Serving rides the signup-lane script.
func TestSignupJourney(t *testing.T) {
	srv, led, keys, h, _, fkey := signupHall(t)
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
	cyKey := memberKeyShape.FindString(page)
	if cyKey == "" {
		t.Fatalf("the joined page carries no member key: %s", page)
	}
	if n := len(memberKeyShape.FindAllString(page, -1)); n != 1 {
		t.Fatalf("the key renders %d times; once is the contract", n)
	}
	// The minted key is one credential with the CLI-minted ones:
	// it opens the account page and names its member.
	_, acct := htmlDo(t, srv, cyKey, http.MethodGet, "/account", "")
	if !strings.Contains(acct, "cy") {
		t.Errorf("the minted key does not open the account page: %s", acct)
	}
	// The keys file holds it — the founder and the ledger read one
	// credential space.
	if _, ok := keys.Lookup(cyKey); !ok {
		t.Errorf("the minted key does not resolve in the key store")
	}
	if !strings.Contains(page, "shown once, and never again") {
		t.Errorf("the joined page does not say the key shows once")
	}

	// The ledger's accepted row: sponsor, reason, accepted stamp,
	// and the fingerprint of the key it minted — the same hash the
	// keys file holds.
	grants, err := led.Grants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("Grants = %+v, %v; want cy's row", grants, err)
	}
	g := grants[0]
	if g.Invitee != "cy" || g.Sponsor != "founder" ||
		g.Reason != "climbing partner" || g.GrantedAt == "" ||
		g.KeyHash != memberkey.Fingerprint(cyKey) {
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
	if len(memberKeyShape.FindAllString(page, -1)) != 0 {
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
	// reads the mint as JSON — the redemption route's reply.
	sc, body := plainDo(t, srv, http.MethodPost,
		"/signup/"+code2, "name=dee&agree=yes")
	if sc != http.StatusCreated {
		t.Fatalf("machine POST: %d %s", sc, body)
	}
	var reply struct {
		Member string `json:"member"`
		Key    string `json:"key"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil ||
		reply.Member != "dee" || !strings.HasPrefix(reply.Key, "mk_") {
		t.Fatalf("machine reply = %s (%v)", body, err)
	}

	// Self-approval: the machine asks, the minted key answers —
	// no founder in the loop (#116's page, driven here through the
	// member API the confirm page shares).
	linkCode, closeLink := openLink(t, h, srv)
	defer closeLink()
	sc, body = htmlDo(t, srv, cyKey, http.MethodPost,
		"/links/"+linkCode+"/approve", "")
	if sc != http.StatusOK || !strings.Contains(body, `"member": "cy"`) {
		t.Fatalf("self-approval: %d %s", sc, body)
	}
}

// TestSignupDeadCodes pins the lifecycle's refusals on the wired
// hall: spent is the one unknown answer, expired is the honest 410
// through GET and POST alike, and a refusal mints nothing.
func TestSignupDeadCodes(t *testing.T) {
	srv, led, _, _, _, fkey := signupHall(t)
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
	srv, _, _, _, ledgerPath, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")
	sc, page := htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusOK {
		t.Fatalf("POST signup: %d %s", sc, page)
	}

	out := captureStdout(t, func() int {
		return runMemberList([]string{"-ledger", ledgerPath})
	})
	if out.code != 0 {
		t.Errorf("member list exit = %d", out.code)
	}
	if !strings.Contains(out.exit,
		"cy\tinvited by founder (the founder's own invitation)") {
		t.Errorf("member list lacks cy's provenance:\n%s", out.exit)
	}
	if !strings.Contains(out.exit,
		"founder\tno attested invitation (founder mint or key issue)") {
		t.Errorf("member list lacks the founder's honest line:\n%s", out.exit)
	}
}
