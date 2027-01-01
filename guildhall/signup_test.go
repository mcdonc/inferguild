package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

var memberTokenShape = regexp.MustCompile(membertoken.Prefix + "[0-9a-f]{64}")

func signupHall(t *testing.T) (
	srv *httptest.Server,
	led *ledger.Store,
	memberTokens membertoken.Store,
	ledgerPath, fkey string,
) {
	ctx := context.Background()
	t.Helper()
	ledgerPath = filepath.Join(t.TempDir(), "ledger.db")
	var err error
	led, err = ledger.Open(ctx, ledgerPath)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens = credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	if err := led.EnsureMember(ctx, "founder"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	fkey, err = memberTokens.Issue(ctx, "founder")
	if err != nil {
		t.Fatalf("Issue(founder): %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(hub.Config{})
	t.Cleanup(func() { h.Close() })
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall", limits: invite.Limits{},
		founder: "founder", sender: nil, mailOff: "--smtp-addr",
		log: log, floorDefault: -100,
	}
	msurf := memberWiringOf(memberTokens, apiKeys, led, "founder", -100,
		isurf.badgesOf, 0, nil, log)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mountInvitationRoutes(mux, isurf)
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led, log),
		Signup:       signupOf(isurf),
	}, "")
	mountMemberRoutes(mux, msurf)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, memberTokens, ledgerPath, fkey
}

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

func TestSignupJourney(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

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

	_, acct := htmlDo(t, srv, cyToken, http.MethodGet, "/account/tab", "")
	if !strings.Contains(acct, "cy") {
		t.Errorf("the minted key does not open the tab: %s", acct)
	}

	if _, ok := memberTokens.Lookup(ctx, cyToken); !ok {
		t.Errorf("the minted key does not resolve in the key store")
	}
	if !strings.Contains(page, "shown once, and never again") {
		t.Errorf("the joined page does not say the key shows once")
	}

	grants, err := led.Grants(ctx)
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

	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusNotFound ||
		!strings.Contains(page, "grants exactly once") {
		t.Fatalf("second POST: %d %s; want the once refusal", sc, page)
	}
	if len(memberTokenShape.FindAllString(page, -1)) != 0 {
		t.Errorf("a refused signup leaked a key: %s", page)
	}

	code2 := selfInvite(t, srv, fkey, "dee", "dee@example.com")
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code2, "name=mallory&agree=yes")
	if sc != http.StatusForbidden ||
		!strings.Contains(page, "mints dee") {
		t.Fatalf("mismatch: %d %s", sc, page)
	}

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
	if _, ok := memberTokens.Lookup(ctx, reply.Token); !ok {
		t.Errorf("the machine door's key does not resolve in the key store")
	}

	sc, body = htmlDo(t, srv, cyToken, http.MethodPost, "/nodes", "")
	if sc != http.StatusCreated {
		t.Fatalf("node mint: %d %s", sc, body)
	}
	for _, want := range []string{
		`"member": "cy"`, `"node_id": "n_`, `"token": "ntok_`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("node mint reply lacks %q: %s", want, body)
		}
	}
}

func TestSignupDeadCodes(t *testing.T) {
	ctx := context.Background()
	srv, led, _, _, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")

	inv, err := led.InvitationByCode(ctx, code)
	if err != nil || inv == nil {
		t.Fatalf("InvitationByCode: %v", err)
	}
	if err := led.GrantInvitation(ctx, inv.ID, "aa64"); err != nil {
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

	if _, err := led.SelfExecuteInvitation(ctx,
		"old", "old@example.com", "gone", "founder",
		"inv_PASTCASE99", time.Now().Add(-time.Minute),
	); err != nil {
		t.Fatalf("seed expired: %v", err)
	}
	sc, page = htmlDo(t, srv, "", http.MethodGet,
		"/signup/inv_PASTCASE99", "")
	if sc != http.StatusGone || !strings.Contains(page, "expired") {
		t.Fatalf("expired GET: %d %s", sc, page)
	}
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/inv_PASTCASE99", "name=old&agree=yes")
	if sc != http.StatusGone || !strings.Contains(page, "expired") {
		t.Fatalf("expired POST: %d %s", sc, page)
	}

	if members, err := led.Members(ctx); err != nil || len(members) != 2 ||
		members[0] != ledger.BoxMember || members[1] != "founder" {
		t.Errorf("a refused signup minted a member row: %+v, %v",
			members, err)
	}
}

func TestMemberListProvenance(t *testing.T) {
	srv, _, _, ledgerPath, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")
	sc, page := htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusOK {
		t.Fatalf("POST signup: %d %s", sc, page)
	}

	exit, out, _ := execGuildhall(t, "member", "list",
		"--ledger", ledgerPath)
	if exit != 0 {
		t.Errorf("member list exit = %d", exit)
	}
	if !strings.Contains(out,
		"cy\tinvited by founder (the founder's own invitation)") {
		t.Errorf("member list lacks cy's provenance:\n%s", out)
	}
	if !strings.Contains(out,
		"founder\tno attested invitation (founder mint or token issue)") {
		t.Errorf("member list lacks the founder's honest line:\n%s", out)
	}
}

func TestMemberListMarksTheFoundingCohort(t *testing.T) {
	srv, led, _, ledgerPath, fkey := signupHall(t)
	code := selfInvite(t, srv, fkey, "cy", "cy@example.com")
	sc, page := htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=cy&agree=yes")
	if sc != http.StatusOK {
		t.Fatalf("POST signup: %d %s", sc, page)
	}
	// deb joins too and stays out of the cohort: a granted member
	// the founder did not elevate. This is the case that tells
	// "tag the elevated" from "tag the granted".
	code = selfInvite(t, srv, fkey, "deb", "deb@example.com")
	sc, page = htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+code, "name=deb&agree=yes")
	if sc != http.StatusOK {
		t.Fatalf("POST signup: %d %s", sc, page)
	}
	ctx := context.Background()
	if err := led.Elevate(ctx, "cy",
		"the assembly's decision"); err != nil {
		t.Fatalf("Elevate(cy): %v", err)
	}
	// The founder has no attested invitation; elevating him pins
	// the tag on the no-invitation line shape.
	if err := led.Elevate(ctx, "founder",
		"the assembly's decision"); err != nil {
		t.Fatalf("Elevate(founder): %v", err)
	}

	exit, out, _ := execGuildhall(t, "member", "list",
		"--ledger", ledgerPath)
	if exit != 0 {
		t.Errorf("member list exit = %d", exit)
	}
	// cy is of the founding cohort: the tag trails the line, and the
	// provenance and accepted columns stay as they were.
	cy := memberLine(t, out, "cy")
	if !strings.HasPrefix(cy,
		"cy\tinvited by founder (the founder's own invitation)\taccepted ") {
		t.Errorf("cy's line lost its provenance: %q", cy)
	}
	if !strings.HasSuffix(cy, "\tfounding cohort") {
		t.Errorf("cy's line lacks the trailing cohort tag: %q", cy)
	}
	// deb is granted but not elevated: no tag.
	if strings.Contains(memberLine(t, out, "deb"), "founding cohort") {
		t.Errorf("deb is not of the cohort but carries the tag:\n%s", out)
	}
	// The founder is elevated and has no attested invitation: the
	// tag trails the no-invitation line.
	if !strings.Contains(out, "founder\tno attested invitation "+
		"(founder mint or token issue)\tfounding cohort\n") {
		t.Errorf("the founder's line lacks the cohort tag:\n%s", out)
	}
}

// memberLine returns the member list's line for one member.
func memberLine(t *testing.T, out, member string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, member+"\t") {
			return line
		}
	}
	t.Fatalf("member list lacks a line for %q:\n%s", member, out)
	return ""
}

func TestSignupGrantsExactlyOnceUnderRace(t *testing.T) {
	srv, led, _, _, fkey := signupHall(t)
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

	var entries int
	if err := led.DB().QueryRow(
		"SELECT count(*) FROM member_tokens",
	).Scan(&entries); err != nil {
		t.Fatalf("count member_tokens: %v", err)
	}
	if entries != 2 {

		t.Fatalf("the ledger holds %d member tokens; want the founder's "+
			"plus one survivor", entries)
	}
}

// TestPublicReadDoorsAnswerABrokenLedger pins the read doors'
// fault posture through the hall's real seam: a ledger that stopped
// answering must not read as "unknown code" — the invitee holding
// a live link would take that answer to their sponsor, who can
// find nothing wrong. The pages answer 500 with the fixed
// sentence, and the log carries the store's own fault, the mint
// doors' line for the same break.
func TestPublicReadDoorsAnswerABrokenLedger(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	inv := mintedInvitation(t, led, "cy", "inv_BRKN234567")
	var sink lockedBuffer
	log := bufferLogger(&sink)
	isurf := &inviteSurface{
		memberTokens: credstore.NewMemberTokens(led), led: led,
		base: "http://hall.example", guild: "Longhall",
		limits: invite.Limits{}, founder: "founder",
		mailOff: "--smtp-addr", log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led, log),
		Signup:       signupOf(isurf),
	}, "")
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// The doors answer before the break: the code is live.
	sc, body := plainDo(t, srv, http.MethodGet, "/invite/"+inv.Code, "")
	if sc != http.StatusOK {
		t.Fatalf("confirm page before the break: %d %s", sc, body)
	}

	// The break: the ledger is closed under the running hall.
	if err := led.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}
	for _, path := range []string{
		"/invite/" + inv.Code,
		"/signup/" + inv.Code,
	} {
		sc, body := plainDo(t, srv, http.MethodGet, path, "")
		if sc != http.StatusInternalServerError ||
			!strings.Contains(body, "could not read this invitation") {
			t.Fatalf("%s under the closed ledger: %d %s, want the 500 "+
				"fixed sentence", path, sc, body)
		}
		if strings.Contains(body, "never minted") {
			t.Errorf("%s called the live code unknown: %s", path, body)
		}
	}
	if !strings.Contains(sink.String(), "invite lookup failed") {
		t.Fatalf("no fault line for the closed ledger:\n%s", sink.String())
	}
}
