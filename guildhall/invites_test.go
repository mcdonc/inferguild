package main

// The guildhall side of #117: the invitation API over a real ledger
// and key store, the two-signature gate end to end, and the CLI's
// shapes. The rulebook's arithmetic is pinned in internal/invite;
// the store's guards in internal/ledger. These tests pin the
// wiring. The founder's self-execution and the mail lanes live in
// invites_mail_test.go; the fakeSender helper below serves both
// files (one package, two files).

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

// fakeSender records what the mint sent; fail makes every Send
// fail (the dead relay). The send rides the mint's own goroutine
// (#323), so every field is locked: reads go through callCount,
// snapshot, or waitCalls.
type fakeSender struct {
	mu      sync.Mutex
	to      []string
	subject string
	body    string
	calls   int
	fail    error
}

func (f *fakeSender) Send(to, subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.fail != nil {
		return f.fail
	}
	f.to = append(f.to, to)
	f.subject = subject
	f.body = body
	return nil
}

// callCount reports how many sends the sender has taken.
func (f *fakeSender) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// snapshot reads the recorded recipients and body.
func (f *fakeSender) snapshot() (to []string, subject, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.to, f.subject, f.body
}

// waitCalls blocks until the sender has taken at least n sends. A
// call count read right after the handler returns is a race, not
// a fact: the mint's send rides its own goroutine (#323).
func (f *fakeSender) waitCalls(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if f.callCount() >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sender took %d sends; want %d",
				f.callCount(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// inviteHall boots the surfaces the way runServer wires them: a
// fresh ledger, a key store with one key per member, the foyer
// pages with the real lookup, and the invitation routes. Returns
// the server, the store, and a member → key map.
func inviteHall(
	t *testing.T,
	limits invite.Limits,
	founder string,
	sender mail.Sender,
	members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	t.Helper()
	return inviteHallLog(t, limits, founder, sender,
		slog.New(slog.NewTextHandler(io.Discard, nil)), members...)
}

// inviteHallLog is inviteHall with the hall's logger under the
// test's hand — the mail lanes read the log to pin its lines.
func inviteHallLog(
	t *testing.T,
	limits invite.Limits,
	founder string,
	sender mail.Sender,
	log *slog.Logger,
	members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokensPath := filepath.Join(t.TempDir(), "member-tokens.json")
	memberTokens, err := membertoken.CreateFile(memberTokensPath)
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(memberTokensPath) })
	keyBy := map[string]string{}
	for _, m := range members {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := memberTokens.Issue(m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	// The tenure gate is a percentage of the hall's lifetime at
	// request time, and these members were born microseconds after
	// the ledger opened. Under load the setup window stretches, and
	// a fresh member's tenure can land below a fresh hall's
	// percentage — a race a real guild never sees, because members
	// join guilds that are already old. Wait the window out: the
	// percentage gate clears deterministically once the hall is old
	// enough. Strict halls (a percentage at 100) skip the wait —
	// their tenure refusal is the point, and it holds forever:
	// no member's tenure outruns a threshold equal to the guild's
	// whole life.
	if pct := limits.SponsorPct; pct > 0 && pct < 100 {
		if limits.CosignerPct > pct {
			pct = limits.CosignerPct
		}
		genesis, err := led.Genesis()
		if err != nil {
			t.Fatalf("Genesis: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			tenured := true
			for _, m := range members {
				joined, _, _, err := led.MemberFacts(m)
				if err != nil {
					t.Fatalf("MemberFacts(%s): %v", m, err)
				}
				if time.Since(joined) < invite.Threshold(
					pct, time.Since(genesis), limits.SponsorMaxWait,
				) {
					tenured = false
					break
				}
			}
			if tenured {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf(
					"the fixture's members never cleared the %g%% tenure gate",
					pct,
				)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall", limits: limits, founder: founder,
		sender: sender, log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	f := &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led),
		Signup:       signupOf(isurf),
	}
	mountFoyerSurface(mux, f, "")
	tokensPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(tokensPath, []byte("{}"), 0o600); err != nil {
		t.Fatalf("seed tokens file: %v", err)
	}
	nodes, err := identity.OpenFile(tokensPath)
	if err != nil {
		t.Fatalf("identity.OpenFile: %v", err)
	}
	mountAccountSurface(
		mux, nodes, led, hub.New(hub.Config{}), -100,
	)
	msurf := memberWiringOf(memberTokens, nil, led,
		founder, -100, isurf.badgesOf, 0, log)
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keyBy
}

// generous admits everyone: the guild is seconds old, so 10% of
// its lifetime is nothing.
func generous() invite.Limits {
	return invite.Limits{
		SponsorPct: 10, CosignerPct: 10,
		SponsorMaxWait:  90 * 24 * time.Hour,
		CosignerMaxWait: 180 * 24 * time.Hour,
	}
}

// strict admits nobody but the founder: the pure 100% rule with no
// cap outruns every tenure a fresh member can hold.
func strict() invite.Limits {
	return invite.Limits{
		SponsorPct: 100, CosignerPct: 100,
		SponsorMaxWait: 0, CosignerMaxWait: 0,
	}
}

// inviteDo is one authenticated call of the invitation API.
func inviteDo(
	t *testing.T, srv *httptest.Server, key, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	// The page assertions are the browser shape; the API routes are
	// indifferent. A machine client's invite GET now answers JSON
	// (#157), so the header decides which render the test reads.
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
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
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// TestInvitationFlowTwoMembers walks the issue's core: the draft
// carries no code, the sponsor cannot vouch for themselves, the
// cosign mints without founder action, exactly one mail leaves, the
// confirm page renders the attestation, and the chain reads — the
// founder sees all, the two signatures' holders see the row.
func TestInvitationFlowTwoMembers(t *testing.T) {
	sender := &fakeSender{}
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", sender, "founder", "ada", "brin",
	)

	// ada drafts: 201, attestation only — no code exists yet.
	status, body := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"climbing partner"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft: %d %s", status, body)
	}
	if strings.Contains(body, `"code"`) {
		t.Fatalf("the draft leaked a code: %s", body)
	}

	// The store holds no code to find, either.
	inv, err := led.Invitations()
	if err != nil || len(inv) != 1 || inv[0].Code != "" {
		t.Fatalf("store after draft = %+v, %v; one codeless row", inv, err)
	}

	// The sponsor cannot be their own cosigner.
	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusForbidden ||
		!strings.Contains(body, "two members") {
		t.Fatalf("self-cosign: %d %s", status, body)
	}

	// brin cosigns: the mint follows, the code rides the reply, and
	// exactly one mail goes to the attested mailbox.
	status, body = inviteDo(t, srv, memberTokens["brin"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusOK {
		t.Fatalf("cosign: %d %s", status, body)
	}
	var att struct {
		Code      string `json:"code"`
		SignupURL string `json:"signup_url"`
	}
	if err := json.Unmarshal([]byte(body), &att); err != nil {
		t.Fatalf("decode cosign reply: %v", err)
	}
	if !invite.ValidCode(att.Code) {
		t.Fatalf("minted code %q is not the pinned shape", att.Code)
	}
	if att.SignupURL != "http://hall.example/signup/"+att.Code {
		t.Fatalf("signup url = %q", att.SignupURL)
	}
	sender.waitCalls(t, 1)
	to, _, body := sender.snapshot()
	if len(to) != 1 || to[0] != "cy@example.com" {
		t.Fatalf("mail = %d calls to %v; exactly one, to the invitee",
			sender.callCount(), to)
	}
	for _, want := range []string{"ada", "brin", "climbing partner"} {
		if !strings.Contains(body, want) {
			t.Errorf("mail body lacks %q:\n%s", want, body)
		}
	}

	// A cosign after the mint is a 409: nothing re-mints, no
	// second mail.
	status, _ = inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusConflict {
		t.Fatalf("post-mint cosign: %d, want 409", status)
	}
	if sender.callCount() != 1 {
		t.Fatalf("%d mails after a refused cosign; want one",
			sender.callCount())
	}

	// The confirm page renders the attestation the two signatures
	// made.
	sc, page := inviteDo(t, srv, "", http.MethodGet,
		"/invite/"+att.Code, "")
	if sc != http.StatusOK ||
		!strings.Contains(page, "invited by <strong>ada</strong>") ||
		!strings.Contains(page, "vouched by <strong>brin</strong>") ||
		!strings.Contains(page, "climbing partner") ||
		!strings.Contains(page, "cy@example.com") {
		t.Fatalf("confirm page: %d %s", sc, page)
	}

	// The sponsor reads the code back (the hand-off tool).
	sc, body = inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations/1", "")
	if sc != http.StatusOK || !strings.Contains(body, att.Code) {
		t.Fatalf("show: %d %s", sc, body)
	}

	// The founder reads the whole chain; ada sees her own row; a
	// stranger's list is empty and a stranger's show is a 404 with
	// no oracle.
	sc, body = inviteDo(t, srv, memberTokens["founder"], http.MethodGet,
		"/invitations", "")
	if sc != http.StatusOK || !strings.Contains(body, "cy@example.com") {
		t.Fatalf("founder list: %d %s", sc, body)
	}
	sc, body = inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations", "")
	if sc != http.StatusOK || !strings.Contains(body, "cy@example.com") {
		t.Fatalf("member list: %d %s", sc, body)
	}
	srv4, _, keys4 := inviteHall(t, generous(), "", nil, "zed")
	sc, body = inviteDo(t, srv4, keys4["zed"], http.MethodGet,
		"/invitations", "")
	if sc != http.StatusOK || strings.Contains(body, "cy@example.com") {
		t.Fatalf("stranger list: %d %s", sc, body)
	}
	sc, _ = inviteDo(t, srv4, keys4["zed"], http.MethodGet,
		"/invitations/1", "")
	if sc != http.StatusNotFound {
		t.Fatalf("stranger show: %d, want 404", sc)
	}
}

// TestInvitationRefusals pins the gate's refusals at the API: below
// the percentage cannot draft or cosign, a member past the fairness
// floor is refused, a keyless call is the fixed 401, a ghost id is
// a 404, and a shapeless draft is a 400.
func TestInvitationRefusals(t *testing.T) {
	srv, _, memberTokens := inviteHall(
		t, strict(), "founder", nil, "founder", "ada", "brin",
	)

	status, body := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"why"}`)
	if status != http.StatusForbidden || !strings.Contains(body, "tenure") {
		t.Fatalf("strict draft: %d %s", status, body)
	}

	// An out-of-standing member is refused with the floor's
	// sentence, whatever their tenure: push ada's tab 150 groats
	// past zero against a -100 floor — on the hall that will judge
	// her, its own ledger.
	srv2, led2, keys2 := inviteHall(
		t, generous(), "founder", nil, "founder", "ada", "helper",
	)
	if err := led2.EnsureMember("helper"); err != nil {
		t.Fatalf("EnsureMember(helper): %v", err)
	}
	if _, err := led2.Append(ledger.Entry{
		Debit: "ada", Credit: "helper", Groats: 150, Kind: "spend",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	status, body = inviteDo(t, srv2, keys2["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"why"}`)
	if status != http.StatusForbidden ||
		!strings.Contains(body, "fairness floor") {
		t.Fatalf("out-of-standing draft: %d %s", status, body)
	}

	// No key, wrong key: the one fixed 401.
	status, _ = inviteDo(t, srv, "", http.MethodPost, "/invitations",
		`{"invitee":"a","email":"b","reason":"c"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("keyless draft: %d, want 401", status)
	}
	status, _ = inviteDo(t, srv, "mt_wrong", http.MethodPost,
		"/invitations",
		`{"invitee":"a","email":"b","reason":"c"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d, want 401", status)
	}

	// A ghost id is a 404; a shapeless draft is a 400; a bad id is
	// a 400.
	status, _ = inviteDo(t, srv, memberTokens["brin"], http.MethodPost,
		"/invitations/99/cosign", `{}`)
	if status != http.StatusNotFound {
		t.Fatalf("ghost cosign: %d, want 404", status)
	}
	status, _ = inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations", `{"invitee":"cy","reason":"no email"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("email-less draft: %d, want 400", status)
	}
	status, _ = inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations/x/cosign", `{}`)
	if status != http.StatusBadRequest {
		t.Fatalf("bad id: %d, want 400", status)
	}
}

// TestInviteBadges pins the tab's eligibility section (#117's
// badges, carried by the member API since #158 retracted the page
// that rendered them): the two server-computed answers with a no's
// reason, and no section at all when the rulebook refuses the
// member nothing the tab would still name.
func TestInviteBadges(t *testing.T) {
	srv, _, memberTokens := inviteHall(
		t, generous(), "founder", nil, "founder", "ada",
	)
	sc, tab := inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/account/tab", "")
	if sc != http.StatusOK ||
		!strings.Contains(tab, `"can_invite": true`) ||
		!strings.Contains(tab, `"can_cosign": true`) {
		t.Fatalf("badges: %d %s", sc, tab)
	}

	srv2, _, keys2 := inviteHall(t, strict(), "founder", nil, "ada")
	sc, tab = inviteDo(t, srv2, keys2["ada"], http.MethodGet,
		"/account/tab", "")
	if sc != http.StatusOK ||
		!strings.Contains(tab, `"can_invite": false`) ||
		!strings.Contains(tab, "tenure") {
		t.Fatalf("refusal badge: %d %s", sc, tab)
	}
}

// TestMemberElevateCLI pins the founder's elevation command: the
// mark lands, the decision is in the ledger, and the refusals
// (ghost, no reason, double mark) exit 1 or 2 without half-writes.
func TestMemberElevateCLI(t *testing.T) {
	store := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(store)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := led.EnsureMember("late"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	_ = led.Close()

	code, _, errText := execGuildhall(t, "member", "elevate", "late",
		"--reason", "contributed the disk shelf", "--ledger", store)
	if code != 0 || !strings.Contains(errText, "founding cohort") {
		t.Fatalf("elevate: exit %d, stderr %s", code, errText)
	}
	led2, err := ledger.Open(store)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = led2.Close() })
	_, elevated, ok, err := led2.MemberFacts("late")
	if err != nil || !ok || !elevated {
		t.Fatalf("MemberFacts = ok %t elevated %t err %v", ok, elevated, err)
	}
	events, err := led2.Events("late")
	if err != nil || len(events) != 1 ||
		events[0].Detail != "contributed the disk shelf" {
		t.Fatalf("events = %+v, %v", events, err)
	}
	// The mark is permanent: a second elevate fails the CLI.
	if code, _, _ := execGuildhall(t, "member", "elevate", "late",
		"--reason", "again", "--ledger", store); code != 1 {
		t.Fatalf("second elevate exit = %d, want 1", code)
	}
	// A ghost and a reasonless call are refused.
	if code, _, _ := execGuildhall(t, "member", "elevate", "ghost",
		"--reason", "why", "--ledger", store); code != 1 {
		t.Fatalf("ghost elevate exit = %d, want 1", code)
	}
	if code, _, _ := execGuildhall(t, "member", "elevate", "late",
		"--ledger", store); code != 2 {
		t.Fatalf("reasonless elevate exit = %d, want 2", code)
	}
	if code, _, _ := execGuildhall(t, "member", "elevate", "late",
		"--reason", "why"); code != 2 {
		t.Fatalf("ledgerless elevate exit = %d, want 2", code)
	}
}

// TestInviteFlagValidation pins the boot gate: percentages outside
// (0, 100] are refused, a negative cap is refused, a negative
// member cap is refused (#280), and a sender named without its
// relay is refused. A relay named without its
// sender is accepted — the transport is shared (#121), so the
// relay may stand for the founder's notices alone; invite mail
// then degrades to hand-delivery.
func TestInviteFlagValidation(t *testing.T) {
	day := 24 * time.Hour
	for name, c := range map[string]*inviteCfg{
		"sane defaults": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: 90 * day, cosignerWait: 180 * day},
		"caps disabled": {sponsorPct: 10, cosignerPct: 50},
		"member cap set": {sponsorPct: 10, cosignerPct: 50,
			maxMembers: 20},
		"relay + from": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: 90 * day, cosignerWait: 180 * day,
			smtpAddr: "relay.example:25", smtpFrom: "hall@g.example"},
		"relay without from": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: day, cosignerWait: day, smtpAddr: "r:25"},
	} {
		if err := c.validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]*inviteCfg{
		"zero pct": {cosignerPct: 50, sponsorWait: day, cosignerWait: day},
		"over pct": {sponsorPct: 10, cosignerPct: 101},
		"negative cap": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: -day, cosignerWait: day},
		"negative member cap": {sponsorPct: 10, cosignerPct: 50,
			maxMembers: -1},
		"from without relay": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: day, cosignerWait: day, smtpFrom: "h@g.example"},
	} {
		if err := c.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestInviteNote pins the boot block's invitation line: the limits
// in force, the member cap (#280), the founder, and the mail
// posture — and silence when the surface is not mounted.
func TestInviteNote(t *testing.T) {
	c := inviteCfg{sponsorPct: 10, cosignerPct: 50,
		sponsorWait: 90 * 24 * time.Hour, cosignerWait: 180 * 24 * time.Hour,
		founder: "founder", smtpAddr: "relay.example:25",
		smtpFrom: "hall@g.example"}
	note := inviteNote(c, true)
	for _, want := range []string{
		"sponsor 10% or 90d", "cosign 50% or 180d",
		"member cap off", "founder founder",
		"mail via relay.example:25",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
	}
	// The cap set (#280): the boot block carries the number.
	cCap := c
	cCap.maxMembers = 20
	if got := inviteNote(cCap, true); !strings.Contains(
		got, "member cap 20",
	) {
		t.Errorf("capped note = %q; want the member cap", got)
	}
	if got := inviteNote(c, false); got != "" {
		t.Errorf("unmounted note = %q, want silence", got)
	}
	c2 := c
	c2.smtpAddr = ""
	if got := inviteNote(c2, true); !strings.Contains(
		got, "off (hand-delivery)",
	) {
		t.Errorf("mail-off note = %q", got)
	}
	c3 := c
	c3.founder = ""
	if got := inviteNote(c3, true); !strings.Contains(got, "none set") {
		t.Errorf("founderless note = %q", got)
	}
	// The newly-legal shape (#121): a relay without a sender keeps
	// the mail-off invitation line — the relay alone carries no mail.
	c4 := c
	c4.smtpFrom = ""
	if got := inviteNote(c4, true); !strings.Contains(
		got, "off (hand-delivery)",
	) {
		t.Errorf("relay-without-sender note = %q", got)
	}
}

// TestMailOffHints pins the two mail-off log lines against the
// shapes #121 legalized: the boot warning's founder-notices aside
// is present only when founder mail is on, and the per-mint
// warning hints at the flag that is actually missing (--smtp-from
// for a relay without a sender, --smtp-addr for no relay).
func TestMailOffHints(t *testing.T) {
	dir := t.TempDir()
	memberTokensPath := filepath.Join(dir, "mk.json")
	if werr := os.WriteFile(memberTokensPath, []byte("{}"), 0o600); werr != nil {
		t.Fatalf("seed memberTokens: %v", werr)
	}
	memberTokens, err := membertoken.OpenFile(memberTokensPath)
	if err != nil {
		t.Fatalf("memberTokens: %v", err)
	}
	led, err := ledger.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	var sink lockedBuffer
	log := bufferLogger(&sink)
	base := serverCfg{inv: inviteCfg{smtpAddr: "r:25"}}
	if s := inviteWiringOf(
		base, memberTokens, led, "http://127.0.0.1:1", log,
	); s == nil {
		t.Fatal("the surface did not wire")
	}
	for _, want := range []string{
		"invite mail is off", "--smtp-from names no sender",
	} {
		if !strings.Contains(sink.String(), want) {
			t.Errorf("boot warning lacks %q:\n%s", want, sink.String())
		}
	}
	if strings.Contains(sink.String(), "founder notices") {
		t.Errorf("the aside fired with founder mail off:\n%s", sink.String())
	}
	on := base
	on.notify = notifyCfg{email: "founder@g.example"}
	var sink2 lockedBuffer
	inviteWiringOf(
		on, memberTokens, led, "http://127.0.0.1:1", bufferLogger(&sink2),
	)
	if !strings.Contains(sink2.String(), "founder notices") {
		t.Errorf("the aside is missing with mail on:\n%s", sink2.String())
	}
	// The per-mint hint follows the shape.
	s := inviteWiringOf(
		base, memberTokens, led, "http://127.0.0.1:1", discardLogger(),
	)
	if s.mailOff != "--smtp-from" {
		t.Errorf("relay-without-sender hint = %q, want --smtp-from", s.mailOff)
	}
	bare := serverCfg{}
	s2 := inviteWiringOf(
		bare, memberTokens, led, "http://127.0.0.1:1", discardLogger(),
	)
	if s2.mailOff != "--smtp-addr" {
		t.Errorf("no-relay hint = %q, want --smtp-addr", s2.mailOff)
	}
}

// TestWarnDoorbellWithoutQueue pins the queueless doorbell's boot
// warning: a configured inbox with no queue gets the one line
// naming the missing flags, and a queue's presence keeps the log
// quiet.
func TestWarnDoorbellWithoutQueue(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	fm := &founderMail{log: log}
	warnDoorbellWithoutQueue(fm, nil, log)
	if !strings.Contains(
		sink.String(), "no proposal queue is mounted",
	) {
		t.Errorf("no warning for the queueless doorbell:\n%s", sink.String())
	}
	if !strings.Contains(sink.String(), "--ledger and --catalog") {
		t.Errorf("the warning does not name the flags:\n%s", sink.String())
	}
	sink.buf.Reset()
	warnDoorbellWithoutQueue(nil, nil, log)
	warnDoorbellWithoutQueue(fm, &proposalQueue{}, log)
	if sink.String() != "" {
		t.Errorf("a quiet shape logged:\n%s", sink.String())
	}
}

// intToStr is the tests' id-to-path formatter.
func intToStr(n int64) string {
	return strconv.FormatInt(n, 10)
}

// TestConcurrentCosignRace pins the race the store's WHERE clause
// exists for: two eligible cosigners racing one draft produce
// exactly one mint, exactly one mail, one 200, and one 409 — no
// double code, no double send.
func TestConcurrentCosignRace(t *testing.T) {
	sender := &fakeSender{}
	srv, _, memberTokens := inviteHall(
		t, generous(), "founder", sender, "founder", "ada", "brin", "cy",
	)
	status, body := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"dee","email":"dee@example.com","reason":"a friend"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft: %d %s", status, body)
	}
	type result struct {
		status int
		body   string
	}
	results := make(chan result, 2)
	for _, m := range []string{"brin", "cy"} {
		go func(member string) {
			sc, b := inviteDo(t, srv, memberTokens[member], http.MethodPost,
				"/invitations/1/cosign", `{}`)
			results <- result{sc, b}
		}(m)
	}
	winners, conflicts := 0, 0
	for i := 0; i < 2; i++ {
		r := <-results
		switch r.status {
		case http.StatusOK:
			winners++
			if !strings.Contains(r.body, `"code": "inv_`) &&
				!strings.Contains(r.body, `"code":"inv_`) {
				t.Fatalf("winner reply carries no code: %s", r.body)
			}
		case http.StatusConflict:
			conflicts++
		default:
			t.Fatalf("race produced %d: %s", r.status, r.body)
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("race = %d winners, %d conflicts; want one each",
			winners, conflicts)
	}
	sender.waitCalls(t, 1)
	if sender.callCount() != 1 {
		t.Fatalf("%d mails from the race; exactly one mint sends one",
			sender.callCount())
	}
}

// TestExpiredAndSpentCodesThroughTheRealLookup drives
// inviteLookupOf over real ledger rows — a past expiry answers 410,
// a spent code answers 404, and the RFC3339 round-trip in the
// lookup is the code under test, not a fake seam.
func TestExpiredAndSpentCodesThroughTheRealLookup(t *testing.T) {
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", nil, "founder", "ada",
	)
	// Mint a past-expiry code directly in the store: the API always
	// stamps a week out, so the dead code is built at the ledger's
	// own door.
	status, _ := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"a friend"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft: %d", status)
	}
	if _, err := led.CosignInvitation(1, "founder"); err != nil {
		t.Fatalf("cosign: %v", err)
	}
	if _, err := led.MintInvitation(
		1, "inv_PASTCODE23", time.Now().Add(-time.Minute),
	); err != nil {
		t.Fatalf("mint past: %v", err)
	}
	sc, page := inviteDo(t, srv, "", http.MethodGet,
		"/invite/inv_PASTCODE23", "")
	if sc != http.StatusGone || !strings.Contains(page, "expired") {
		t.Fatalf("expired code: %d %s; want the 410 refusal", sc, page)
	}

	// A spent code is unknown — grants exactly once.
	status, _ = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"dee","email":"dee@example.com","reason":"another"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft 2: %d", status)
	}
	if _, err := led.CosignInvitation(2, "founder"); err != nil {
		t.Fatalf("cosign 2: %v", err)
	}
	if _, err := led.MintInvitation(
		2, "inv_SPENTCOD34", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("mint 2: %v", err)
	}
	if err := led.GrantInvitation(2, "aa64"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	sc, _ = inviteDo(t, srv, "", http.MethodGet,
		"/invite/inv_SPENTCOD34", "")
	if sc != http.StatusNotFound {
		t.Fatalf("spent code: %d, want 404", sc)
	}
}

// TestPendingQueue pins #321's route: GET /invitations/pending
// answers the drafted rows every authenticated member reads, each
// with its full attestation and id. Cosigned and minted rows leave
// the queue, an empty queue answers [], and a keyless or bad-token
// call is the fixed 401.
func TestPendingQueue(t *testing.T) {
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", nil, "founder", "ada", "brin", "cy",
	)

	// The keyless call is the fixed 401 — no oracle, same sentence.
	status, body := inviteDo(t, srv, "", http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusUnauthorized ||
		!strings.Contains(body, "invalid or missing member token") {
		t.Fatalf("keyless pending: %d %s", status, body)
	}
	status, body = inviteDo(t, srv, "not_a_token", http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusUnauthorized {
		t.Fatalf("bad-token pending: %d %s", status, body)
	}

	// An empty queue answers [] — the list shape, not null.
	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("empty pending: %d %q", status, body)
	}

	// ada drafts: the queue answers the full attestation, and any
	// member reads it — visibility is not eligibility.
	status, _ = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"climbing partner"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft: %d", status)
	}
	status, body = inviteDo(t, srv, memberTokens["cy"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK {
		t.Fatalf("pending: %d %s", status, body)
	}
	var queue []attestation
	if err := json.Unmarshal([]byte(body), &queue); err != nil {
		t.Fatalf("decode pending: %v", err)
	}
	if len(queue) != 1 {
		t.Fatalf("pending queue = %+v; want one row", queue)
	}
	q := queue[0]
	if q.ID != 1 || q.Invitee != "cy" || q.Sponsor != "ada" ||
		q.Reason != "climbing partner" || q.Status != "drafted" ||
		q.DraftedAt == "" || q.Email != "cy@example.com" {
		t.Fatalf("pending row = %+v; want the full attestation", q)
	}

	// The caller's own draft appears too — the caller cannot
	// cosign it, and the cosign gate refuses at signing time.
	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || !strings.Contains(body, `"id": 1`) {
		t.Fatalf("own pending: %d %s", status, body)
	}

	// A signed row (cosigned, not yet minted) is past cosign and
	// leaves the queue; so does a minted one.
	if _, err := led.CosignInvitation(1, "brin"); err != nil {
		t.Fatalf("cosign: %v", err)
	}
	status, body = inviteDo(t, srv, memberTokens["cy"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("after cosign: %d %q", status, body)
	}

	// A second draft cosigned through the API mints at once and
	// never lingers in the queue.
	status, _ = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"dee","email":"dee@example.com","reason":"again"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft 2: %d", status)
	}
	status, body = inviteDo(t, srv, memberTokens["brin"], http.MethodPost,
		"/invitations/2/cosign", `{}`)
	if status != http.StatusOK {
		t.Fatalf("cosign 2: %d %s", status, body)
	}
	status, body = inviteDo(t, srv, memberTokens["cy"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("after mint: %d %q", status, body)
	}
}

// TestPendingQueueIsNotGatedOnCosign pins "visibility is not
// eligibility" (#321): a member who cannot cosign — the strict
// hall's tenure gate refuses everyone but the founder — still
// reads the queue. The read path never consults the rulebook.
func TestPendingQueueIsNotGatedOnCosign(t *testing.T) {
	srv, led, memberTokens := inviteHall(
		t, strict(), "founder", nil, "founder", "ada",
	)
	// A drafted row seeded past the API: the draft gate would
	// refuse ada in a strict hall, but the queue is a read.
	if _, err := led.DraftInvitation(
		"cy", "cy@example.com", "why", "ada",
	); err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	status, body := inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || !strings.Contains(body, `"id": 1`) {
		t.Fatalf("strict-member pending: %d %s", status, body)
	}
}

// TestFoyerNoteOmitsUnmountedInvitePage pins the boot block's
// honesty: a ledgerless guildhall does not advertise the invite
// page it would 404 on.
func TestFoyerNoteOmitsUnmountedInvitePage(t *testing.T) {
	withPage := foyerNote("", false, false, true)
	if !strings.Contains(withPage, "GET /invite/<code>") {
		t.Errorf("mounted note lacks the invite page: %q", withPage)
	}
	// The signup page (#120) is named only when the mint is mounted:
	// a ledger without a key store resolves codes but mints nothing.
	withSignup := foyerNote("", true, false, true)
	if !strings.Contains(withSignup, "GET and POST /signup/<code>") {
		t.Errorf("note with the mint lacks the signup page: %q", withSignup)
	}
	if strings.Contains(withPage, "signup") {
		t.Errorf("note without the mint advertises the signup page: %q",
			withPage)
	}
	prefixed := foyerNote("/guildhall", true, false, true)
	if !strings.Contains(
		prefixed, "GET /guildhall/invite/<code>",
	) || !strings.Contains(
		prefixed, "GET and POST /guildhall/signup/<code>",
	) {
		t.Errorf("prefixed note lost the prefix: %q", prefixed)
	}
	without := foyerNote("", false, false, false)
	if strings.Contains(without, "invite") {
		t.Errorf("unmounted note advertises the invite page: %q", without)
	}
}
