package main

// The guildhall side of #117: the invitation API over a real ledger
// and key store, the two-signature gate end to end, the founder's
// self-execution, the mail posture, and the CLI's shapes. The
// rulebook's arithmetic is pinned in internal/invite; the store's
// guards in internal/ledger. These tests pin the wiring.

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/memberkey"
)

// fakeSender records what the mint sent; fail makes every Send
// fail (the dead relay).
type fakeSender struct {
	to      []string
	subject string
	body    string
	calls   int
	fail    error
}

func (f *fakeSender) Send(to, subject, body string) error {
	f.calls++
	if f.fail != nil {
		return f.fail
	}
	f.to = append(f.to, to)
	f.subject = subject
	f.body = body
	return nil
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
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	keys, err := memberkey.CreateFile(keysPath)
	if err != nil {
		t.Fatalf("memberkey.CreateFile: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(keysPath) })
	keyBy := map[string]string{}
	for _, m := range members {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := keys.Issue(m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	isurf := &inviteSurface{
		keys: keys, led: led, base: "http://hall.example",
		guild: "Longhall", limits: limits, founder: founder,
		sender: sender, log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	f := &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led),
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
		mux, keys, nodes, led, hub.New(hub.Config{}), -100, isurf,
	)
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
	srv, led, keys := inviteHall(
		t, generous(), "founder", sender, "founder", "ada", "brin",
	)

	// ada drafts: 201, attestation only — no code exists yet.
	status, body := inviteDo(t, srv, keys["ada"], http.MethodPost,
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
	status, body = inviteDo(t, srv, keys["ada"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusForbidden ||
		!strings.Contains(body, "two members") {
		t.Fatalf("self-cosign: %d %s", status, body)
	}

	// brin cosigns: the mint follows, the code rides the reply, and
	// exactly one mail goes to the attested mailbox.
	status, body = inviteDo(t, srv, keys["brin"], http.MethodPost,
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
	if att.SignupURL != "http://hall.example/invite/"+att.Code {
		t.Fatalf("signup url = %q", att.SignupURL)
	}
	if sender.calls != 1 || len(sender.to) != 1 ||
		sender.to[0] != "cy@example.com" {
		t.Fatalf("mail = %d calls to %v; exactly one, to the invitee",
			sender.calls, sender.to)
	}
	for _, want := range []string{"ada", "brin", "climbing partner"} {
		if !strings.Contains(sender.body, want) {
			t.Errorf("mail body lacks %q:\n%s", want, sender.body)
		}
	}

	// A cosign after the mint is a 409: nothing re-mints, no
	// second mail.
	status, _ = inviteDo(t, srv, keys["founder"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusConflict {
		t.Fatalf("post-mint cosign: %d, want 409", status)
	}
	if sender.calls != 1 {
		t.Fatalf("%d mails after a refused cosign; want one", sender.calls)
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
	sc, body = inviteDo(t, srv, keys["ada"], http.MethodGet,
		"/invitations/1", "")
	if sc != http.StatusOK || !strings.Contains(body, att.Code) {
		t.Fatalf("show: %d %s", sc, body)
	}

	// The founder reads the whole chain; ada sees her own row; a
	// stranger's list is empty and a stranger's show is a 404 with
	// no oracle.
	sc, body = inviteDo(t, srv, keys["founder"], http.MethodGet,
		"/invitations", "")
	if sc != http.StatusOK || !strings.Contains(body, "cy@example.com") {
		t.Fatalf("founder list: %d %s", sc, body)
	}
	sc, body = inviteDo(t, srv, keys["ada"], http.MethodGet,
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
	srv, _, keys := inviteHall(
		t, strict(), "founder", nil, "founder", "ada", "brin",
	)

	status, body := inviteDo(t, srv, keys["ada"], http.MethodPost,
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
	status, _ = inviteDo(t, srv, "mk_wrong", http.MethodPost,
		"/invitations",
		`{"invitee":"a","email":"b","reason":"c"}`)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d, want 401", status)
	}

	// A ghost id is a 404; a shapeless draft is a 400; a bad id is
	// a 400.
	status, _ = inviteDo(t, srv, keys["brin"], http.MethodPost,
		"/invitations/99/cosign", `{}`)
	if status != http.StatusNotFound {
		t.Fatalf("ghost cosign: %d, want 404", status)
	}
	status, _ = inviteDo(t, srv, keys["founder"], http.MethodPost,
		"/invitations", `{"invitee":"cy","reason":"no email"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("email-less draft: %d, want 400", status)
	}
	status, _ = inviteDo(t, srv, keys["founder"], http.MethodPost,
		"/invitations/x/cosign", `{}`)
	if status != http.StatusBadRequest {
		t.Fatalf("bad id: %d, want 400", status)
	}
}

// TestFounderSelfExecutes pins the prerogative: a one-member
// guild's founder drafts and the invitation is minted at once —
// sponsor and cosigner both the founder — while a non-founder's
// draft waits at drafted even on the same hall.
func TestFounderSelfExecutes(t *testing.T) {
	sender := &fakeSender{}
	srv, led, keys := inviteHall(
		t, generous(), "founder", sender, "founder", "ada",
	)
	status, body := inviteDo(t, srv, keys["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated {
		t.Fatalf("founder draft: %d %s", status, body)
	}
	if !strings.Contains(body, `"status":"minted"`) &&
		!strings.Contains(body, `"status": "minted"`) {
		t.Fatalf("founder draft did not self-execute: %s", body)
	}
	if sender.calls != 1 {
		t.Fatalf("%d mails for the founder's mint; want one", sender.calls)
	}
	inv, err := led.Invitations()
	if err != nil || len(inv) != 1 ||
		inv[0].Sponsor != "founder" || inv[0].Cosigner != "founder" {
		t.Fatalf("attestation = %+v, %v; founder on both legs", inv, err)
	}

	// A non-founder on the same hall drafts into the gate.
	status, body = inviteDo(t, srv, keys["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"dee","email":"dee@example.com","reason":"a friend"}`)
	if status != http.StatusCreated ||
		strings.Contains(body, `"status":"minted"`) {
		t.Fatalf("non-founder self-execute: %d %s", status, body)
	}
}

// TestMailPosture pins the degradation paths: no relay configured —
// the mint stands, the code is retrievable, no mail is pretended;
// a dead relay — an error path, and the mint still stands with its
// code.
func TestMailPosture(t *testing.T) {
	// Mail off: the founder's mint answers 201 with the code, and
	// nothing was sent because nothing could be.
	srv, _, keys := inviteHall(t, strict(), "founder", nil, "founder")
	status, body := inviteDo(t, srv, keys["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"code"`) {
		t.Fatalf("mail-off mint: %d %s", status, body)
	}

	// Dead relay: the mint keeps the code minted, single-use, and
	// retrievable — the response carries it, and show returns it.
	dead := &fakeSender{fail: errors.New("relay down")}
	srv2, _, keys2 := inviteHall(
		t, strict(), "founder", dead, "founder",
	)
	status, body = inviteDo(t, srv2, keys2["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"code"`) {
		t.Fatalf("dead-relay mint: %d %s", status, body)
	}
	var att struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &att); err != nil {
		t.Fatalf("decode: %v", err)
	}
	sc, body := inviteDo(t, srv2, keys2["founder"], http.MethodGet,
		"/invitations/"+intToStr(att.ID), "")
	if sc != http.StatusOK || !strings.Contains(body, `"code"`) {
		t.Fatalf("retrieval after dead relay: %d %s", sc, body)
	}
}

// TestInviteBadges pins the account page's eligibility section: the
// two server-computed answers with a no's reason, and no section at
// all when the hall mints no invitations (no invite surface wired).
func TestInviteBadges(t *testing.T) {
	srv, _, keys := inviteHall(
		t, generous(), "founder", nil, "founder", "ada",
	)
	sc, page := inviteDo(t, srv, keys["ada"], http.MethodGet,
		"/account", "")
	if sc != http.StatusOK ||
		!strings.Contains(page, "<h2>invitations</h2>") ||
		!strings.Contains(page, "<dt>can invite</dt><dd>yes</dd>") ||
		!strings.Contains(page, "<dt>can cosign</dt><dd>yes</dd>") {
		t.Fatalf("badges: %d %s", sc, page)
	}

	srv2, _, keys2 := inviteHall(t, strict(), "founder", nil, "ada")
	sc, page = inviteDo(t, srv2, keys2["ada"], http.MethodGet,
		"/account", "")
	if sc != http.StatusOK ||
		!strings.Contains(page, "can invite</dt><dd>no") ||
		!strings.Contains(page, "tenure") {
		t.Fatalf("refusal badge: %d %s", sc, page)
	}
}

// TestInviteCLI walks the members' CLI against the real API: draft,
// cosign, show, list — the key rides --key, the attestation JSON
// prints, and a refusal exits 1 with the API's sentence.
func TestInviteCLI(t *testing.T) {
	sender := &fakeSender{}
	srv, _, keys := inviteHall(
		t, generous(), "founder", sender, "founder", "ada", "brin",
	)
	addr := strings.TrimPrefix(srv.URL, "http://")
	draftOut := captureStdout(t, func() int {
		return runInvite([]string{"draft", "--to", "cy@example.com",
			"--name", "cy", "--reason", "climbing partner",
			"--addr", addr, "--key", keys["ada"]})
	})
	if !strings.Contains(draftOut.exit, `"status": "drafted"`) &&
		!strings.Contains(draftOut.exit, `"status":"drafted"`) {
		t.Fatalf("draft output: %s", draftOut.exit)
	}
	if draftOut.code != 0 {
		t.Fatalf("draft exit = %d, output %s", draftOut.code, draftOut.exit)
	}
	cosignOut := captureStdout(t, func() int {
		return runInvite([]string{"cosign", "1", "--addr", addr,
			"--key", keys["brin"]})
	})
	if cosignOut.code != 0 ||
		!strings.Contains(cosignOut.exit, `"code": "inv_`) {
		t.Fatalf("cosign: exit %d, output %s", cosignOut.code, cosignOut.exit)
	}
	if sender.calls != 1 {
		t.Fatalf("%d mails from the CLI flow; want one", sender.calls)
	}
	showOut := captureStdout(t, func() int {
		return runInvite([]string{"show", "1", "--addr", addr,
			"--key", keys["ada"]})
	})
	if showOut.code != 0 || !strings.Contains(showOut.exit, "inv_") {
		t.Fatalf("show: exit %d, output %s", showOut.code, showOut.exit)
	}
	listOut := captureStdout(t, func() int {
		return runInvite([]string{"list", "--addr", addr,
			"--key", keys["founder"]})
	})
	if listOut.code != 0 ||
		!strings.Contains(listOut.exit, "cy@example.com") {
		t.Fatalf("list: exit %d, output %s", listOut.code, listOut.exit)
	}
	// The refusal keeps the CLI honest: strict limits, 403, exit 1,
	// and the API's sentence on stderr.
	srv2, _, keys2 := inviteHall(t, strict(), "founder", nil, "ada")
	bad := captureStderr(t, func() int {
		return runInvite([]string{"draft", "--to", "x@y.io",
			"--name", "x", "--reason", "why",
			"--addr", strings.TrimPrefix(srv2.URL, "http://"),
			"--key", keys2["ada"]})
	})
	if bad.code != 1 || !strings.Contains(bad.err, "tenure") {
		t.Fatalf("refused CLI: exit %d, stderr %s", bad.code, bad.err)
	}
	// No key anywhere is a usage error before any request.
	if code := runInvite([]string{"draft", "--to", "x@y.io",
		"--name", "x", "--reason", "why", "--addr", addr}); code != 2 {
		t.Fatalf("keyless CLI exit = %d, want 2", code)
	}
	if code := runInvite([]string{}); code != 2 {
		t.Fatalf("bare CLI exit = %d, want 2", code)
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

	errOut := captureStderr(t, func() int {
		return runMember([]string{"elevate", "late",
			"-reason", "contributed the disk shelf", "-ledger", store})
	})
	if errOut.code != 0 || !strings.Contains(errOut.err, "founding cohort") {
		t.Fatalf("elevate: exit %d, stderr %s", errOut.code, errOut.err)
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
	if code := runMember([]string{"elevate", "late",
		"-reason", "again", "-ledger", store}); code != 1 {
		t.Fatalf("second elevate exit = %d, want 1", code)
	}
	// A ghost and a reasonless call are refused.
	if code := runMember([]string{"elevate", "ghost",
		"-reason", "why", "-ledger", store}); code != 1 {
		t.Fatalf("ghost elevate exit = %d, want 1", code)
	}
	if code := runMember([]string{"elevate", "late",
		"-ledger", store}); code != 2 {
		t.Fatalf("reasonless elevate exit = %d, want 2", code)
	}
	if code := runMember([]string{"elevate", "late",
		"-reason", "why"}); code != 2 {
		t.Fatalf("ledgerless elevate exit = %d, want 2", code)
	}
}

// TestInviteFlagValidation pins the boot gate: percentages outside
// (0, 100] are refused, a negative cap is refused, and a sender
// named without its relay is refused. A relay named without its
// sender is accepted — the transport is shared (#121), so the
// relay may stand for the founder's notices alone; invite mail
// then degrades to hand-delivery.
func TestInviteFlagValidation(t *testing.T) {
	day := 24 * time.Hour
	for name, c := range map[string]*inviteCfg{
		"sane defaults": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: 90 * day, cosignerWait: 180 * day},
		"caps disabled": {sponsorPct: 10, cosignerPct: 50},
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
		"from without relay": {sponsorPct: 10, cosignerPct: 50,
			sponsorWait: day, cosignerWait: day, smtpFrom: "h@g.example"},
	} {
		if err := c.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestInviteNote pins the boot line's segment: the limits in force,
// the founder, and the mail posture — and silence when the surface
// is not mounted.
func TestInviteNote(t *testing.T) {
	c := inviteCfg{sponsorPct: 10, cosignerPct: 50,
		sponsorWait: 90 * 24 * time.Hour, cosignerWait: 180 * 24 * time.Hour,
		founder: "founder", smtpAddr: "relay.example:25",
		smtpFrom: "hall@g.example"}
	note := inviteNote(c, true)
	for _, want := range []string{
		"sponsor 10% or 90d", "cosign 50% or 180d",
		"founder founder", "mail via relay.example:25",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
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
	// the mail-off boot line — the relay alone carries no mail.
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
// warning hints at the flag that is actually missing (-smtp-from
// for a relay without a sender, -smtp-addr for no relay).
func TestMailOffHints(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "mk.json")
	if werr := os.WriteFile(keysPath, []byte("{}"), 0o600); werr != nil {
		t.Fatalf("seed keys: %v", werr)
	}
	keys, err := memberkey.OpenFile(keysPath)
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	led, err := ledger.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	var sink lockedBuffer
	log := bufferLogger(&sink)
	base := serverCfg{inv: inviteCfg{smtpAddr: "r:25"}}
	if s := inviteWiringOf(base, keys, led, "http://127.0.0.1:1", log); s == nil {
		t.Fatal("the surface did not wire")
	}
	for _, want := range []string{
		"invite mail is off", "-smtp-from names no sender",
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
	inviteWiringOf(on, keys, led, "http://127.0.0.1:1", bufferLogger(&sink2))
	if !strings.Contains(sink2.String(), "founder notices") {
		t.Errorf("the aside is missing with mail on:\n%s", sink2.String())
	}
	// The per-mint hint follows the shape.
	s := inviteWiringOf(base, keys, led, "http://127.0.0.1:1", discardLogger())
	if s.mailOff != "-smtp-from" {
		t.Errorf("relay-without-sender hint = %q, want -smtp-from", s.mailOff)
	}
	bare := serverCfg{}
	s2 := inviteWiringOf(bare, keys, led, "http://127.0.0.1:1", discardLogger())
	if s2.mailOff != "-smtp-addr" {
		t.Errorf("no-relay hint = %q, want -smtp-addr", s2.mailOff)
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
	if !strings.Contains(sink.String(), "-ledger and -catalog") {
		t.Errorf("the warning does not name the flags:\n%s", sink.String())
	}
	sink.buf.Reset()
	warnDoorbellWithoutQueue(nil, nil, log)
	warnDoorbellWithoutQueue(fm, &proposalQueue{}, log)
	if sink.String() != "" {
		t.Errorf("a quiet shape logged:\n%s", sink.String())
	}
}

// captureStdout runs fn with os.Stdout through a pipe and returns
// the captured text plus fn's exit code.
func captureStdout(t *testing.T, fn func() int) (got struct {
	exit string
	code int
}) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := fn()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got.exit, got.code = string(b), code
	return got
}

// captureStderr runs fn with os.Stderr through a pipe and returns
// the captured text plus fn's exit code.
func captureStderr(t *testing.T, fn func() int) (got struct {
	err  string
	code int
}) {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	code := fn()
	os.Stderr = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got.err, got.code = string(b), code
	return got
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
	srv, _, keys := inviteHall(
		t, generous(), "founder", sender, "founder", "ada", "brin", "cy",
	)
	status, body := inviteDo(t, srv, keys["ada"], http.MethodPost,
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
			sc, b := inviteDo(t, srv, keys[member], http.MethodPost,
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
	if sender.calls != 1 {
		t.Fatalf("%d mails from the race; exactly one mint sends one",
			sender.calls)
	}
}

// TestExpiredAndSpentCodesThroughTheRealLookup drives
// inviteLookupOf over real ledger rows — a past expiry answers 410,
// a spent code answers 404, and the RFC3339 round-trip in the
// lookup is the code under test, not a fake seam.
func TestExpiredAndSpentCodesThroughTheRealLookup(t *testing.T) {
	srv, led, keys := inviteHall(
		t, generous(), "founder", nil, "founder", "ada",
	)
	// Mint a past-expiry code directly in the store: the API always
	// stamps a week out, so the dead code is built at the ledger's
	// own door.
	status, _ := inviteDo(t, srv, keys["ada"], http.MethodPost,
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
	status, _ = inviteDo(t, srv, keys["ada"], http.MethodPost,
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
	if err := led.GrantInvitation(2); err != nil {
		t.Fatalf("grant: %v", err)
	}
	sc, _ = inviteDo(t, srv, "", http.MethodGet,
		"/invite/inv_SPENTCOD34", "")
	if sc != http.StatusNotFound {
		t.Fatalf("spent code: %d, want 404", sc)
	}
}

// TestFoyerNoteOmitsUnmountedInvitePage pins the boot line's
// honesty: a ledgerless guildhall does not advertise the invite
// page it would 404 on.
func TestFoyerNoteOmitsUnmountedInvitePage(t *testing.T) {
	withPage := foyerNote("", false, false, true)
	if !strings.Contains(withPage, "GET /invite/<code>") {
		t.Errorf("mounted note lacks the invite page: %q", withPage)
	}
	prefixed := foyerNote("/guildhall", false, false, true)
	if !strings.Contains(
		prefixed, "GET /guildhall/invite/<code>",
	) {
		t.Errorf("prefixed note lost the prefix: %q", prefixed)
	}
	without := foyerNote("", false, false, false)
	if strings.Contains(without, "invite") {
		t.Errorf("unmounted note advertises the invite page: %q", without)
	}
}
