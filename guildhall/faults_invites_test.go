package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mail"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/testutil"
)

// The invitation surface's fault arms (#443): wrong-method guards,
// refused bodies, and a faulted ledger behind every read and write
// the surface makes.

// faultInviteHall wires the invitation routes over a ledger the
// test owns, with a second connection for installing faults.
func faultInviteHall(
	t *testing.T, members ...string,
) (
	*httptest.Server, *inviteSurface, *ledger.Store, *sql.DB,
	map[string]string,
) {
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
	// The faulted hall has the same fresh-hall tenure race the
	// healthy fixture waits out (#485). The member's draft write is
	// pinned to the ledger's trigger, not to the gate, so the gate
	// must be clear before the write.
	limits := generous()
	waitTenureGate(t, led, limits, members...)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led,
		base: "http://hall.example", guild: "Longhall",
		limits: limits, founder: "founder",
		log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path))
	if err != nil {
		t.Fatalf("fault db open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return srv, isurf, led, db, keyBy
}

func inviteExec(
	t *testing.T, srv *httptest.Server, key, method, path, body string,
) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path,
		strings.NewReader(body))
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

func TestInviteWiringRefusesEmptyParts(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if inviteWiringOf(serverCfg{}, nil, nil, "", nil, log,
		newMailSenders(log)) != nil {
		t.Fatal("a surface wired without its stores")
	}
	if inviteLookupOf(nil, log) != nil {
		t.Fatal("a lookup wired without a ledger")
	}
	if signupOf(nil) != nil {
		t.Fatal("a signup wired without a surface")
	}
	// A relay with a sender wires the SMTP sender.
	s := senderOf(&inviteCfg{smtpAddr: "r:25", smtpFrom: "f@x.example"})
	if s == nil {
		t.Fatal("a configured relay wired no sender")
	}
}

func TestInviteHandlersRefuseWrongMethods(t *testing.T) {
	// The mux's method-prefixed patterns answer 405 themselves, so
	// the handlers' own guards are mounted bare here.
	_, isurf, _, _, keyBy := faultInviteHall(t, "founder", "ada")
	mux := http.NewServeMux()
	mux.Handle("/draft", isurf.auth(isurf.draftHandler))
	mux.Handle("/cosign", isurf.auth(isurf.cosignHandler))
	bare := httptest.NewServer(mux)
	t.Cleanup(bare.Close)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/draft"},
		{"PUT", "/cosign"},
	} {
		code, _ := inviteExec(t, bare, keyBy["founder"],
			tc.method, tc.path, "")
		if code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status %d, want 405", tc.method, tc.path, code)
		}
	}
}

func TestDraftRefusesBadBodies(t *testing.T) {
	srv, _, _, _, keyBy := faultInviteHall(t, "founder", "ada")
	for _, tc := range []struct{ body, why string }{
		{"not json", "the draft is one JSON object"},
		{`{"invitee":"","email":"","reason":""}`,
			"a draft needs invitee, email, and reason"},
		{`{"invitee":"x","email":"no-at","reason":"r"}`,
			"not an address"},
	} {
		code, body := inviteExec(t, srv, keyBy["founder"],
			"POST", "/invitations", tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", tc.body, code)
		}
		if !strings.Contains(body, tc.why) {
			t.Fatalf("%s: body %q, want %q", tc.body, body, tc.why)
		}
	}
	// A system member is the client's mistake, not the store's.
	code, body := inviteExec(t, srv, keyBy["founder"],
		"POST", "/invitations",
		`{"invitee":"common-box","email":"x@example.com","reason":"r"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("system member: status %d body %s, want 400", code, body)
	}
}

func TestDraftSurvivesStoreFaults(t *testing.T) {
	srv, _, _, db, keyBy := faultInviteHall(t, "founder", "ada")

	// The member ensure fails.
	exec(t, db, `CREATE TRIGGER no_member BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`)
	if code, _ := inviteExec(t, srv, keyBy["ada"], "POST",
		"/invitations",
		`{"invitee":"zoe","email":"z@example.com","reason":"r"}`); code !=
		http.StatusInternalServerError {
		t.Fatalf("ensure fault: status %d, want 500", code)
	}
	exec(t, db, `DROP TRIGGER no_member`)

}

func TestDraftSurvivesTheGenesisFault(t *testing.T) {
	srv, _, _, db, keyBy := faultInviteHall(t, "founder", "ada")
	// The genesis read fails: the frame cannot be built.
	exec(t, db, `UPDATE schema_migrations
		SET applied_at = 'garbage' WHERE version = 1`)
	if code, _ := inviteExec(t, srv, keyBy["ada"], "POST",
		"/invitations",
		`{"invitee":"zoe","email":"z@example.com","reason":"r"}`); code !=
		http.StatusInternalServerError {
		t.Fatalf("genesis fault: status %d, want 500", code)
	}
}

func TestDraftWriteFaultAnswersFiveHundred(t *testing.T) {
	srv, _, _, db, keyBy := faultInviteHall(t, "founder", "ada")
	// The founder's self-executing draft is refused by the store.
	exec(t, db, `CREATE TRIGGER no_invitation
		BEFORE INSERT ON invitations
		BEGIN SELECT RAISE(ABORT, 'fault: no invitation'); END`)
	code, _ := inviteExec(t, srv, keyBy["founder"], "POST",
		"/invitations",
		`{"invitee":"zoe","email":"z@example.com","reason":"r"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("self-exec fault: status %d, want 500", code)
	}
	exec(t, db, `DROP TRIGGER no_invitation`)

	// A member's draft write is refused the same way.
	exec(t, db, `CREATE TRIGGER no_invitation2
		BEFORE INSERT ON invitations
		BEGIN SELECT RAISE(ABORT, 'fault: no invitation'); END`)
	code, _ = inviteExec(t, srv, keyBy["ada"], "POST",
		"/invitations",
		`{"invitee":"zoe","email":"z@example.com","reason":"r"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("draft fault: status %d, want 500", code)
	}
}

func TestCosignFaults(t *testing.T) {
	ctx := context.Background()
	srv, _, led, db, keyBy := faultInviteHall(t, "founder", "ada")

	// A healthy draft to cosign.
	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	path := fmt.Sprintf("/invitations/%d/cosign", inv.ID)

	// A bad id is the client's.
	if code, _ := inviteExec(t, srv, keyBy["founder"], "POST",
		"/invitations/not-a-number/cosign", ""); code !=
		http.StatusBadRequest {
		t.Fatalf("bad id: status %d, want 400", code)
	}
	// An unknown id is a 404.
	if code, _ := inviteExec(t, srv, keyBy["founder"], "POST",
		"/invitations/999/cosign", ""); code != http.StatusNotFound {
		t.Fatalf("unknown id: status %d, want 404", code)
	}
	// The sponsor cannot cosign their own draft.
	if code, _ := inviteExec(t, srv, keyBy["ada"], "POST", path,
		""); code != http.StatusForbidden {
		t.Fatalf("self-cosign: status %d, want 403", code)
	}

	// The invitation read fails.
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE invitations")
	if code, _ := inviteExec(t, srv, keyBy["founder"], "POST", path,
		""); code != http.StatusInternalServerError {
		t.Fatalf("read fault: status %d, want 500", code)
	}
	exec(t, db, `CREATE TABLE invitations AS SELECT 1 AS placeholder`)
	_ = db.Close()

	// A faulted facts read answers the member's 500 — a fresh hall,
	// its invitation draft, and a members trigger.
	srv2, _, led2, db2, keyBy2 := faultInviteHall(t, "founder", "ada")
	inv2, err := led2.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	exec(t, db2, `CREATE TRIGGER no_cosign_member
		BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`)
	if code, _ := inviteExec(t, srv2, keyBy2["founder"],
		"POST", fmt.Sprintf("/invitations/%d/cosign", inv2.ID),
		""); code != http.StatusInternalServerError {
		t.Fatalf("facts fault: status %d, want 500", code)
	}
	exec(t, db2, `DROP TRIGGER no_cosign_member`)

	// An already-minted invitation is past the draft stage.
	signed, err := led2.CosignInvitation(ctx, inv2.ID, "founder")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := led2.MintInvitation(ctx, signed.ID, "inv_COSIGNED1",
		time.Now().Add(invite.CodeTTL)); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if code, _ := inviteExec(t, srv2, keyBy2["founder"],
		"POST", fmt.Sprintf("/invitations/%d/cosign", inv2.ID),
		""); code != http.StatusConflict {
		t.Fatalf("past-draft: status %d, want 409", code)
	}
}

func TestMintSignedRefusesTheUnsignable(t *testing.T) {
	_, isurf, led, _, _ := faultInviteHall(t, "founder", "ada")
	ctx := context.Background()
	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	signed, err := led.CosignInvitation(ctx, inv.ID, "founder")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	minted, err := led.MintInvitation(ctx, signed.ID, "inv_MINTEDXX1",
		time.Now().Add(invite.CodeTTL))
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	w := &captureWriter{header: make(http.Header)}
	if _, ok := isurf.mintSigned(ctx, w, minted); ok {
		t.Fatal("an already-minted invitation minted again")
	}
	if w.code != http.StatusConflict {
		t.Fatalf("mintSigned code %d, want 409", w.code)
	}
}

type captureWriter struct {
	header http.Header
	code   int
}

func (c *captureWriter) Header() http.Header         { return c.header }
func (c *captureWriter) WriteHeader(code int)        { c.code = code }
func (c *captureWriter) Write(b []byte) (int, error) { return len(b), nil }

func TestDeliverSkipsTheUnminted(t *testing.T) {
	_, isurf, led, _, _ := faultInviteHall(t, "founder", "ada")
	ctx := context.Background()
	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	// A draft never reaches the sender: no mail, no warning.
	isurf.deliver(inv)
}

func TestBadgesRefuseAllUnderFaults(t *testing.T) {
	ctx := context.Background()
	_, isurf, _, db, _ := faultInviteHall(t, "founder", "ada")

	// A healthy read first — waited past the tenure gate the way
	// a real guild's age does.
	testutil.Poll(t, "the fixture's member to clear the tenure gate",
		5*time.Second, func() bool {
			return isurf.badgesOf(ctx, "ada").CanInvite
		})

	// The genesis read fails.
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE journal")
	if b := isurf.badgesOf(ctx, "ada"); b.NotInvite == "" {
		t.Fatalf("genesis fault: %+v, want the refusal", b)
	}
}

func TestSignupGrantFaults(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, db, _ := faultInviteHall(t, "founder", "ada")

	// A healthy minted invitation.
	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	signed, err := led.CosignInvitation(ctx, inv.ID, "founder")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := led.MintInvitation(ctx, signed.ID, "inv_GRANTCRW33",
		time.Now().Add(invite.CodeTTL)); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}

	grant := signupOf(isurf)
	if _, err := grant(ctx, "not-a-code", "zoe"); !errors.Is(err,
		foyer.ErrInviteUnknown) {
		t.Fatalf("bad code: %v, want unknown", err)
	}
	_, gerr := grant(ctx, "inv_GRANTCRW33", "not-zoe")
	var mm *foyer.NameMismatch
	if !errors.As(gerr, &mm) {
		t.Fatalf("wrong name: %v, want the mismatch", gerr)
	}

	// The resolve read fails.
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE invitations")
	if _, err := grant(ctx, "inv_GRANTCRW33", "zoe"); err == nil ||
		errors.Is(err, foyer.ErrInviteUnknown) {
		t.Fatalf("resolve fault: %v, want the broken refusal", err)
	}

	// The admit gate's store fault.
	_, isurf2, led2, db2, _ := faultInviteHall(t, "founder", "ada")
	inv2, err := led2.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	signed2, err := led2.CosignInvitation(ctx, inv2.ID, "founder")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := led2.MintInvitation(ctx, signed2.ID, "inv_GRANTCRW2",
		time.Now().Add(invite.CodeTTL)); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	exec(t, db2, `CREATE TRIGGER no_admit BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no admit'); END`)
	grant2 := signupOf(isurf2)
	if _, err := grant2(ctx, "inv_GRANTCRW2", "zoe"); err == nil {
		t.Fatal("admit fault: the grant succeeded")
	}

	// The minted invitation is retrievable through the lookup.
	lookup := inviteLookupOf(led2,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := lookup(ctx, "inv_GRANTCRW2"); err != nil {
		t.Fatalf("lookup: %v", err)
	}
}

func TestInviteLookupReadsStates(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, _, _ := faultInviteHall(t, "founder", "ada")
	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	lookup := inviteLookupOf(led,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	// A draft is not a live code.
	if _, err := lookup(ctx, "inv_GRANTCRW33"); !errors.Is(err,
		foyer.ErrInviteUnknown) {
		t.Fatalf("draft lookup: %v, want unknown", err)
	}
	_ = inv

	// Mail off is designed degradation, not a fault.
	isurf.sender = nil
	signed, err := led.CosignInvitation(ctx, inv.ID, "founder")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	minted, err := led.MintInvitation(ctx, signed.ID, "inv_MAILOFFX1",
		time.Now().Add(invite.CodeTTL))
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	isurf.deliver(minted)
}

var _ mail.Sender = (*failSender)(nil)

type failSender struct{}

func (failSender) Send(to, subject, body string) error {
	return errors.New("relay down")
}
