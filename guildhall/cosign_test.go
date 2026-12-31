package main

// The cosign doorbell's tests (#517): the recipient rule — cohort
// waiver, tenure share, fairness floor, sponsor exclusion, the
// founder on the same rule — the mail's content, the
// self-executing exclusion, and the degradation: mail off and a
// dead relay both leave the draft standing, with the log line the
// #121 doorbell's own failure carries.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/testutil"
)

func TestCosignNoticeMail(t *testing.T) {
	inv := &ledger.Invitation{
		ID: 7, Sponsor: "paul", Invitee: "cy",
		Email: "cy@example.com", Reason: "my brother",
	}
	subject, body := cosignNoticeMail("Longhall", inv)
	if subject != "Longhall: invitation cosign pending - paul / cy" {
		t.Errorf("subject = %q", subject)
	}
	for _, want := range []string{
		"id         7",
		"sponsor    paul",
		"invitee    cy",
		"mailbox    cy@example.com",
		"reason     my brother",
		"guild invite show 7",
		"guild invite cosign 7",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("mail lacks %q:\n%s", want, body)
		}
	}
}

func TestCosignMailOf(t *testing.T) {
	log := discardLogger()
	ms := newMailSenders(log)
	if m := cosignMailOf(
		notifyCfg{}, "127.0.0.1:25", "G", log, ms,
	); m != nil {
		t.Errorf("an off doorbell built %v", m)
	}
	m := cosignMailOf(
		notifyCfg{email: "founder@g.example"}, "relay:25", "G", log, ms,
	)
	if m == nil || m.guild != "G" {
		t.Fatalf("the doorbell did not wire: %+v", m)
	}
	smtp, ok := m.sender.(*mail.SMTP)
	if !ok || smtp.Addr != "relay:25" ||
		smtp.From != "founder@g.example" {
		t.Errorf("sender = %+v", m.sender)
	}
	// The From falls back to the inbox, and the empty relay to
	// the loopback default.
	m2 := cosignMailOf(
		notifyCfg{email: "f@g.example", from: "hall@g.example"},
		"", "G", log, ms,
	)
	smtp2, ok := m2.sender.(*mail.SMTP)
	if !ok || smtp2.From != "hall@g.example" ||
		smtp2.Addr != defaultRelay {
		t.Errorf("sender = %+v", m2.sender)
	}
}

func TestCosignMailLane(t *testing.T) {
	s := serveScratch(t)
	var sink lockedBuffer
	cosign := testCosignMail(
		&mail.SMTP{
			Addr: s.ln.Addr().String(), From: "hall@g.example",
		},
		bufferLogger(&sink),
	)
	srv, led, keys := cosignHall(t, generous(), nil, cosign,
		bufferLogger(&sink), "founder", "paul", "ada", "brin")
	recordAddresses(t, led, "founder", "paul", "ada", "brin")
	id := cosignDraft(t, srv, keys["paul"], "cy")

	got := map[string]string{}
	for range 3 {
		msg := s.wait(t)
		got[msg.to] = msg.data
	}
	if body, ok := got["<paul@g.example>"]; ok {
		t.Errorf("the sponsor got the cosign notice:\n%s", body)
	}
	for _, want := range []string{
		"<ada@g.example>", "<brin@g.example>", "<founder@g.example>",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("eligible cosigner %s got no notice", want)
		}
	}
	body := got["<ada@g.example>"]
	for _, want := range []string{
		"Subject: Longhall: invitation cosign pending - paul / cy",
		"To: ada@g.example",
		fmt.Sprintf("  id         %d", id),
		"sponsor    paul",
		"invitee    cy",
		"mailbox    cy@example.com",
		"reason     the reason line",
		fmt.Sprintf("guild invite show %d", id),
		fmt.Sprintf("guild invite cosign %d", id),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("mail lacks %q:\n%s", want, body)
		}
	}
	// One mail per draft per cosigner: the sleep only bounds how
	// long the test listens for a duplicate.
	time.Sleep(250 * time.Millisecond)
	select {
	case extra := <-s.mails:
		t.Errorf("one draft mailed a notice twice:\n%s", extra.data)
	default:
	}
	if !strings.Contains(sink.String(), "cosign notice mailed") {
		t.Errorf("no mailed line:\n%s", sink.String())
	}
}

// TestCosignMailRecipientRule pins the rulebook's own gates as
// the doorbell reads them: the strict cosign leg refuses the
// tenure-short on a fresh hall, the founder passes
// MayCosign unconditionally, the sponsor is out, and the
// elevated member joins once the cohort mark stands.
func TestCosignMailRecipientRule(t *testing.T) {
	limits := invite.Limits{
		SponsorPct: 10, CosignerPct: 100,
		SponsorMaxWait:  90 * 24 * time.Hour,
		CosignerMaxWait: 0,
	}
	var sink lockedBuffer
	log := bufferLogger(&sink)
	sender := &fakeSender{}
	cosign := testCosignMail(sender, log)
	srv, led, keys := cosignHall(t, limits, nil, cosign, log,
		"founder", "paul", "ada", "brin")
	recordAddresses(t, led, "founder", "paul", "ada", "brin")

	cosignDraft(t, srv, keys["paul"], "cy")
	waitForSends(t, sender, 1)
	time.Sleep(250 * time.Millisecond)
	assertTo(t, sender, "founder@g.example")

	if err := led.Elevate(
		context.Background(), "brin", "the assembly's minutes",
	); err != nil {
		t.Fatalf("Elevate: %v", err)
	}
	cosignDraft(t, srv, keys["paul"], "dee")
	waitForSends(t, sender, 3)
	time.Sleep(250 * time.Millisecond)
	assertTo(t, sender,
		"founder@g.example", "founder@g.example", "brin@g.example")
}

func TestCosignMailFairnessFloor(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	sender := &fakeSender{}
	cosign := testCosignMail(sender, log)
	srv, led, keys := cosignHall(t, generous(), nil, cosign,
		log, "founder", "paul", "ada", "brin")
	recordAddresses(t, led, "founder", "paul", "ada", "brin")
	ctx := context.Background()
	if err := led.Elevate(ctx, "brin", "the assembly's minutes"); err != nil {
		t.Fatalf("Elevate: %v", err)
	}
	// The cohort waives the tenure, never the floor: brin past
	// it is refused, ada (tenure cleared) and the founder are not.
	if err := led.SetFloor(ctx, "brin", -5); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "brin", Credit: "ada", Groats: 10, Kind: "gift",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	cosignDraft(t, srv, keys["paul"], "cy")
	waitForSends(t, sender, 2)
	time.Sleep(250 * time.Millisecond)
	assertTo(t, sender, "ada@g.example", "founder@g.example")
}

func TestCosignMailNoAddress(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	sender := &fakeSender{}
	cosign := testCosignMail(sender, log)
	srv, led, keys := cosignHall(t, generous(), nil, cosign,
		log, "paul", "ada", "brin")
	recordAddresses(t, led, "ada")
	cosignDraft(t, srv, keys["paul"], "cy")
	waitForSends(t, sender, 1)
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "no address on file")
	}) {
		t.Fatalf("no skip line for the addressless member:\n%s",
			sink.String())
	}
	time.Sleep(250 * time.Millisecond)
	assertTo(t, sender, "ada@g.example")
}

func TestCosignMailSelfExecuting(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	inviteSender := &fakeSender{}
	cosignSender := &fakeSender{}
	cosign := testCosignMail(cosignSender, log)
	srv, _, keys := cosignHall(t, strict(), inviteSender,
		cosign, log, "founder")
	status, body := inviteDo(t, srv, keys["founder"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated || !strings.Contains(body, `"code"`) {
		t.Fatalf("founder draft: %d %s", status, body)
	}
	inviteSender.waitCalls(t)
	if to, _, _ := inviteSender.snapshot(); len(to) != 1 ||
		to[0] != "cy@example.com" {
		t.Errorf("invite mail envelope = %q, want the invitee", to)
	}
	// The self-executing draft mints a code with no cosign to
	// mail about: the doorbell stays silent.
	time.Sleep(250 * time.Millisecond)
	if n := cosignSender.callCount(); n != 0 {
		t.Errorf("%d cosign notices for a self-executing draft", n)
	}
}

func TestCosignMailOff(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	srv, _, keys := cosignHall(t, generous(), nil, nil, log,
		"paul")
	status, body := inviteDo(t, srv, keys["paul"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft with mail off: %d %s", status, body)
	}
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "cosign mail is off")
	}) {
		t.Fatalf("no warn line for the mail-off doorbell:\n%s",
			sink.String())
	}
}

func TestCosignMailSendFails(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	sender := &fakeSender{fail: errors.New("relay down")}
	cosign := testCosignMail(sender, log)
	srv, led, keys := cosignHall(t, generous(), nil, cosign,
		log, "paul", "ada")
	recordAddresses(t, led, "paul", "ada")
	status, body := inviteDo(t, srv, keys["paul"], http.MethodPost,
		"/invitations",
		`{"invitee":"cy","email":"cy@example.com","reason":"my brother"}`)
	if status != http.StatusCreated {
		t.Fatalf("draft against a dead relay: %d %s", status, body)
	}
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(sink.String(), "cosign notice failed")
	}) {
		t.Fatalf("no warn line for the dead relay:\n%s", sink.String())
	}
	// The row is the record: the draft stands in the queue.
	pending, err := led.PendingInvitations(context.Background())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v, %v; want the draft standing",
			pending, err)
	}
}

func TestCosignMailFactsFault(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	sender := &fakeSender{}
	cosign := testCosignMail(sender, log)
	srv, _, db, keys := cosignFaultHall(t, log, cosign,
		"paul", "ada")
	// A corrupt join row fails the facts read; the notice skips
	// the member and the draft stands.
	exec(t, db, `UPDATE members SET created = 1.5 WHERE name = 'ada'`)
	cosignDraft(t, srv, keys["paul"], "cy")
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(
			sink.String(), "the facts could not be read",
		)
	}) {
		t.Fatalf("no skip line for the unreadable member:\n%s",
			sink.String())
	}
}

func TestCosignMailAddressFault(t *testing.T) {
	var sink lockedBuffer
	log := bufferLogger(&sink)
	sender := &fakeSender{}
	cosign := testCosignMail(sender, log)
	srv, led, db, keys := cosignFaultHall(t, log, cosign,
		"paul", "ada")
	recordAddresses(t, led, "ada")
	exec(t, db, "DROP TABLE member_events")
	cosignDraft(t, srv, keys["paul"], "cy")
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return strings.Contains(
			sink.String(), "the address lookup failed",
		)
	}) {
		t.Fatalf("no skip line for the failed lookup:\n%s",
			sink.String())
	}
}

// cosignHall serves the invitation routes with a cosign doorbell
// wired, over httptest — the inviteHall shape with the #517 mail
// bolted on.
func cosignHall(
	t *testing.T,
	limits invite.Limits,
	sender mail.Sender,
	cosign *cosignMail,
	log *slog.Logger,
	members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	t.Helper()
	mux, led, keyBy := inviteMux(
		t, limits, "founder", sender, cosign, log, members...,
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keyBy
}

// cosignFaultHall wires the invitation routes over a ledger the
// test owns, with a second connection for installing faults — the
// faultInviteHall shape with the #517 mail bolted on.
func cosignFaultHall(
	t *testing.T,
	log *slog.Logger,
	cosign *cosignMail,
	members ...string,
) (*httptest.Server, *ledger.Store, *sql.DB, map[string]string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens, err := membertoken.CreateFile(
		filepath.Join(t.TempDir(), "member-tokens.json"))
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	keyBy := map[string]string{}
	for _, m := range members {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := memberTokens.Issue(ctx, m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	limits := generous()
	waitTenureGate(t, led, limits, members...)
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led,
		base: "http://hall.example", guild: "Longhall",
		limits: limits, founder: "founder",
		log: log, floorDefault: -100, cosign: cosign,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
		path))
	if err != nil {
		t.Fatalf("fault db open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return srv, led, db, keyBy
}

func testCosignMail(
	sender mail.Sender, log *slog.Logger,
) *cosignMail {
	return &cosignMail{
		sender: sender, guild: "Longhall", log: log,
		senders: newMailSenders(log),
	}
}

func recordAddresses(t *testing.T, led *ledger.Store, names ...string) {
	t.Helper()
	ctx := context.Background()
	for _, n := range names {
		if err := led.RecordAddress(ctx, n, n+"@g.example"); err != nil {
			t.Fatalf("RecordAddress(%s): %v", n, err)
		}
	}
}

func cosignDraft(
	t *testing.T, srv *httptest.Server, key, invitee string,
) int64 {
	t.Helper()
	status, body := inviteDo(t, srv, key, http.MethodPost,
		"/invitations",
		fmt.Sprintf(
			`{"invitee":%q,"email":%q,"reason":"the reason line"}`,
			invitee, invitee+"@example.com",
		))
	if status != http.StatusCreated {
		t.Fatalf("draft as %s: %d %s", key, status, body)
	}
	var att struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &att); err != nil {
		t.Fatalf("decode draft reply: %v", err)
	}
	return att.ID
}

func waitForSends(t *testing.T, f *fakeSender, n int) {
	t.Helper()
	if !testutil.WaitUntil(5*time.Second, func() bool {
		return f.callCount() >= n
	}) {
		t.Fatalf("sender took %d sends; want %d", f.callCount(), n)
	}
}

// assertTo checks the recipient set, order-insensitive. The sleep
// the caller runs before it bounds how long the test listens for
// a send that should not be there.
func assertTo(t *testing.T, f *fakeSender, want ...string) {
	t.Helper()
	to, _, _ := f.snapshot()
	got := slices.Clone(to)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("recipients = %q, want %q", got, want)
	}
}
