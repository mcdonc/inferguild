package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
)

func TestInvitationFlowTwoMembers(t *testing.T) {
	ctx := context.Background()
	sender := &fakeSender{}
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", sender, "founder", "ada", "brin",
	)

	status, body := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"climbing partner"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft: %d %s", status, body)
	}
	if strings.Contains(body, `"code"`) {
		t.Fatalf("the draft leaked a code: %s", body)
	}

	inv, err := led.Invitations(ctx)
	if err != nil || len(inv) != 1 || inv[0].Code != "" {
		t.Fatalf("store after draft = %+v, %v; one codeless row", inv, err)
	}

	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusForbidden ||
		!strings.Contains(body, "two members") {
		t.Fatalf("self-cosign: %d %s", status, body)
	}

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
	sender.waitCalls(t)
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

	status, _ = inviteDo(t, srv, memberTokens["founder"], http.MethodPost,
		"/invitations/1/cosign", `{}`)
	if status != http.StatusConflict {
		t.Fatalf("post-mint cosign: %d, want 409", status)
	}
	if sender.callCount() != 1 {
		t.Fatalf("%d mails after a refused cosign; want one",
			sender.callCount())
	}

	sc, page := inviteDo(t, srv, "", http.MethodGet,
		"/invite/"+att.Code, "")
	if sc != http.StatusOK ||
		!strings.Contains(page, "invited by <strong>ada</strong>") ||
		!strings.Contains(page, "vouched by <strong>brin</strong>") ||
		!strings.Contains(page, "climbing partner") ||
		!strings.Contains(page, "cy@example.com") {
		t.Fatalf("confirm page: %d %s", sc, page)
	}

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

func TestInvitationRefusals(t *testing.T) {
	ctx := context.Background()
	srv, _, memberTokens := inviteHall(
		t, strict(), "founder", nil, "founder", "ada", "brin",
	)

	status, body := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"why"}`)
	if status != http.StatusForbidden || !strings.Contains(body, "tenure") {
		t.Fatalf("strict draft: %d %s", status, body)
	}

	srv2, led2, keys2 := inviteHall(
		t, generous(), "founder", nil, "founder", "ada", "helper",
	)
	if err := led2.EnsureMember(ctx, "helper"); err != nil {
		t.Fatalf("EnsureMember(helper): %v", err)
	}
	if _, err := led2.Append(ctx, ledger.Entry{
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

func TestMemberElevateCLI(t *testing.T) {
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, store)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := led.EnsureMember(ctx, "late"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	_ = led.Close()

	code, _, errText := execGuildhall(t, "member", "elevate", "late",
		"--reason", "contributed the disk shelf", "--ledger", store)
	if code != 0 || !strings.Contains(errText, "founding cohort") {
		t.Fatalf("elevate: exit %d, stderr %s", code, errText)
	}
	led2, err := ledger.Open(ctx, store)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = led2.Close() })
	_, elevated, ok, err := led2.MemberFacts(ctx, "late")
	if err != nil || !ok || !elevated {
		t.Fatalf("MemberFacts = ok %t elevated %t err %v", ok, elevated, err)
	}
	events, err := led2.Events(ctx, "late")
	if err != nil || len(events) != 1 ||
		events[0].Detail != "contributed the disk shelf" {
		t.Fatalf("events = %+v, %v", events, err)
	}

	if code, _, _ := execGuildhall(t, "member", "elevate", "late",
		"--reason", "again", "--ledger", store); code != 1 {
		t.Fatalf("second elevate exit = %d, want 1", code)
	}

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

	c4 := c
	c4.smtpFrom = ""
	if got := inviteNote(c4, true); !strings.Contains(
		got, "off (hand-delivery)",
	) {
		t.Errorf("relay-without-sender note = %q", got)
	}
}

func TestMailOffHints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	memberTokensPath := filepath.Join(dir, "mk.json")
	if werr := os.WriteFile(memberTokensPath, []byte("{}"), 0o600); werr != nil {
		t.Fatalf("seed memberTokens: %v", werr)
	}
	memberTokens, err := membertoken.OpenFile(memberTokensPath)
	if err != nil {
		t.Fatalf("memberTokens: %v", err)
	}
	led, err := ledger.Open(ctx, filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	var sink lockedBuffer
	log := bufferLogger(&sink)
	base := serverCfg{inv: inviteCfg{smtpAddr: "r:25"}}
	if s := inviteWiringOf(
		base, memberTokens, led, "http://127.0.0.1:1", nil, log,
		newMailSenders(log),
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
		on, memberTokens, led, "http://127.0.0.1:1", nil,
		bufferLogger(&sink2), newMailSenders(bufferLogger(&sink2)),
	)
	if !strings.Contains(sink2.String(), "founder notices") {
		t.Errorf("the aside is missing with mail on:\n%s", sink2.String())
	}

	s := inviteWiringOf(
		base, memberTokens, led, "http://127.0.0.1:1", nil,
		discardLogger(), newMailSenders(discardLogger()),
	)
	if s.mailOff != "--smtp-from" {
		t.Errorf("relay-without-sender hint = %q, want --smtp-from", s.mailOff)
	}
	bare := serverCfg{}
	s2 := inviteWiringOf(
		bare, memberTokens, led, "http://127.0.0.1:1", nil,
		discardLogger(), newMailSenders(discardLogger()),
	)
	if s2.mailOff != "--smtp-addr" {
		t.Errorf("no-relay hint = %q, want --smtp-addr", s2.mailOff)
	}
}

func TestWarnDoorbellWithoutQueue(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	fm := &founderMail{log: log}
	warnDoorbellWithoutQueue(fm, nil, false, log)
	if !strings.Contains(
		sink.String(), "no proposal queue is mounted",
	) {
		t.Errorf("no warning for the queueless doorbell:\n%s", sink.String())
	}
	if !strings.Contains(sink.String(), "--ledger and --catalog") {
		t.Errorf("the warning does not name the flags:\n%s", sink.String())
	}
	if !strings.Contains(sink.String(), "nothing will send") {
		t.Errorf("the warning does not say nothing sends:\n%s",
			sink.String())
	}
	// The cosign doorbell live over the invitation surface: the
	// warning names it instead of claiming nothing sends.
	sink.buf.Reset()
	warnDoorbellWithoutQueue(fm, nil, true, log)
	if !strings.Contains(sink.String(), "cosign mail still sends") {
		t.Errorf("the cosign-live warning lacks the claim:\n%s",
			sink.String())
	}
	if strings.Contains(sink.String(), "nothing will send") {
		t.Errorf("the cosign-live warning still claims nothing sends:\n%s",
			sink.String())
	}
	sink.buf.Reset()
	warnDoorbellWithoutQueue(nil, nil, false, log)
	warnDoorbellWithoutQueue(fm, &proposalQueue{}, false, log)
	warnDoorbellWithoutQueue(fm, &proposalQueue{}, true, log)
	if sink.String() != "" {
		t.Errorf("a quiet shape logged:\n%s", sink.String())
	}
}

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
	sender.waitCalls(t)
	if sender.callCount() != 1 {
		t.Fatalf("%d mails from the race; exactly one mint sends one",
			sender.callCount())
	}
}

func TestExpiredAndSpentCodesThroughTheRealLookup(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", nil, "founder", "ada",
	)

	status, _ := inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"a friend"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft: %d", status)
	}
	if _, err := led.CosignInvitation(ctx, 1, "founder"); err != nil {
		t.Fatalf("cosign: %v", err)
	}
	if _, err := led.MintInvitation(ctx,
		1, "inv_PASTDATE23", time.Now().Add(-time.Minute),
	); err != nil {
		t.Fatalf("mint past: %v", err)
	}
	sc, page := inviteDo(t, srv, "", http.MethodGet,
		"/invite/inv_PASTDATE23", "")
	if sc != http.StatusGone || !strings.Contains(page, "expired") {
		t.Fatalf("expired code: %d %s; want the 410 refusal", sc, page)
	}

	status, _ = inviteDo(t, srv, memberTokens["ada"], http.MethodPost,
		"/invitations",
		`{"invitee":"dee","email":"dee@example.com","reason":"another"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft 2: %d", status)
	}
	if _, err := led.CosignInvitation(ctx, 2, "founder"); err != nil {
		t.Fatalf("cosign 2: %v", err)
	}
	if _, err := led.MintInvitation(ctx,
		2, "inv_SPENTCREW3", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("mint 2: %v", err)
	}
	if err := led.GrantInvitation(ctx, 2, "aa64"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	sc, _ = inviteDo(t, srv, "", http.MethodGet,
		"/invite/inv_SPENTCREW3", "")
	if sc != http.StatusNotFound {
		t.Fatalf("spent code: %d, want 404", sc)
	}
}

func TestPendingQueue(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens := inviteHall(
		t, generous(), "founder", nil, "founder", "ada", "brin", "cy",
	)

	// The keyless call is the fixed 401 — no oracle, same sentence —
	// and the guard header the member routes' table pins lands here
	// too: the invitations guard is its own copy, and the header is
	// the one fact that must not drift from the member surface's.
	req, err := http.NewRequest(http.MethodGet,
		srv.URL+"/invitations/pending", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(string(b), "invalid or missing member token") {
		t.Fatalf("keyless pending: %d %s", resp.StatusCode, b)
	}
	if got := resp.Header.Get("WWW-Authenticate"); got !=
		`Bearer realm="guildhall"` {
		t.Fatalf("the invitations guard header = %q, want the shared realm",
			got)
	}
	status, body := inviteDo(t, srv, "not_a_token", http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusUnauthorized {
		t.Fatalf("bad-token pending: %d %s", status, body)
	}

	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("empty pending: %d %q", status, body)
	}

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

	status, body = inviteDo(t, srv, memberTokens["ada"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || !strings.Contains(body, `"id": 1`) {
		t.Fatalf("own pending: %d %s", status, body)
	}

	if _, err := led.CosignInvitation(ctx, 1, "brin"); err != nil {
		t.Fatalf("cosign: %v", err)
	}
	status, body = inviteDo(t, srv, memberTokens["cy"], http.MethodGet,
		"/invitations/pending", "")
	if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("after cosign: %d %q", status, body)
	}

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

func TestPendingQueueIsNotGatedOnCosign(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens := inviteHall(
		t, strict(), "founder", nil, "founder", "ada",
	)

	if _, err := led.DraftInvitation(ctx,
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

func TestFoyerNoteOmitsUnmountedInvitePage(t *testing.T) {
	withPage := foyerNote("", false, false, true)
	if !strings.Contains(withPage, "GET /invite/<code>") {
		t.Errorf("mounted note lacks the invite page: %q", withPage)
	}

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
