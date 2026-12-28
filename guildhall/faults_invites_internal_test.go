package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
)

var _ = ledger.BoxMember

// The invitation surface's read arms (#443): direct calls with a
// ledger the test has faulted one read at a time.

func TestFactsOfCarriesEveryFault(t *testing.T) {
	ctx := context.Background()
	_, isurf, _, db, _ := faultInviteHall(t, "founder", "ada")

	if _, err := isurf.factsOf(ctx, "nobody"); err == nil {
		t.Fatal("a ghost member read as facts")
	}

	// A corrupt row fails the parse.
	exec(t, db, `UPDATE members SET created = 1.5 WHERE name = 'ada'`)
	if _, err := isurf.factsOf(ctx, "ada"); err == nil {
		t.Fatal("a corrupt row read as facts")
	}
	exec(t, db, `UPDATE members SET created =
		'2024-12-09T08:00:00.000000000Z' WHERE name = 'ada'`)

	// An overflowing balance fails the scan.
	exec(t, db, `INSERT INTO journal
		(ts, debit, credit, groats, kind)
		VALUES ('2025-01-01T00:00:00Z', 'ada', 'op', 9.0e18, 'gift'),
		       ('2025-01-01T00:00:01Z', 'ada', 'op', 9.0e18, 'gift')`)
	if _, err := isurf.factsOf(ctx, "ada"); err == nil {
		t.Fatal("an overflowing balance read as facts")
	}
}

func TestFactsOfReadsTheStandingFloor(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, db, _ := faultInviteHall(t, "founder", "ada")
	// A corrupt floor fails the scan; a standing floor is read.
	if err := led.SetFloor(ctx, "ada", -100); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	if _, err := isurf.factsOf(ctx, "ada"); err != nil {
		t.Fatalf("a standing floor failed the read: %v", err)
	}
	exec(t, db, `UPDATE floors SET groats = -1.5
		WHERE member = 'ada'`)
	if _, err := isurf.factsOf(ctx, "ada"); err == nil {
		t.Fatal("a corrupt floor read as facts")
	}
}

func TestFrameCarriesTheGenesisFault(t *testing.T) {
	ctx := context.Background()
	_, isurf, _, db, _ := faultInviteHall(t, "founder", "ada")
	exec(t, db, `UPDATE schema_migrations
		SET applied_at = 'garbage' WHERE version = 1`)
	if _, err := isurf.frame(ctx); err == nil {
		t.Fatal("a corrupt genesis read as a frame")
	}
}

func TestInviteLookupReadsTheUnknownCode(t *testing.T) {
	ctx := context.Background()
	_, _, _, _, _ = faultInviteHall(t, "founder", "ada")
	_, isurf, led, _, _ := faultInviteHall(t, "founder", "ada")
	lookup := inviteLookupOf(led,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := lookup(ctx, "inv_UNKNOWNXX"); !errors.Is(err,
		foyer.ErrInviteUnknown) {
		t.Fatalf("unknown code: %v, want unknown", err)
	}

	// A granted invitation reads as unknown too.
	inv, err := led.SelfExecuteInvitation(ctx, "zoe", "z@example.com",
		"r", "founder", "inv_GRANTCRW44",
		time.Now().Add(invite.CodeTTL))
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	if err := led.GrantRedeemed(ctx, inv.ID, "zoe", "hash", 0); err !=
		nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	if _, err := lookup(ctx, "inv_GRANTCRW44"); !errors.Is(err,
		foyer.ErrInviteUnknown) {
		t.Fatalf("granted code: %v, want unknown", err)
	}
	_ = isurf
}

func TestBadgesRefuseOnFactsAndCountFaults(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, db, _ := faultInviteHall(t, "founder", "ada")

	// The genesis read fails.
	exec(t, db, `UPDATE schema_migrations
		SET applied_at = 'garbage' WHERE version = 1`)
	if b := isurf.badgesOf(ctx, "ada"); b.NotInvite == "" {
		t.Fatalf("genesis fault: %+v, want the refusal", b)
	}
	exec(t, db, `UPDATE schema_migrations
		SET applied_at = '2024-12-09T08:00:00Z' WHERE version = 1`)

	// The member count fails.
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE members")
	if b := isurf.badgesOf(ctx, "ada"); b.NotInvite == "" {
		t.Fatalf("count fault: %+v, want the refusal", b)
	}
	_ = led
}

func TestSignupGrantRefusesTheStates(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, _, _ := faultInviteHall(t, "founder", "ada")

	inv, err := led.SelfExecuteInvitation(ctx, "zoe", "z@example.com",
		"r", "founder", "inv_SIGNUPCRW2",
		time.Now().Add(invite.CodeTTL))
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	grant := signupOf(isurf)

	// A granted invitation reads as unknown.
	if err := led.GrantRedeemed(ctx, inv.ID, "zoe", "hash", 0); err !=
		nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	if _, err := grant(ctx, "inv_SIGNUPCRW2", "zoe"); !errors.Is(err,
		foyer.ErrInviteUnknown) {
		t.Fatalf("granted code: %v, want unknown", err)
	}

}

func TestFounderSelfInviteFault(t *testing.T) {
	srv, _, _, db, keyBy := faultInviteHall(t, "founder", "ada")
	exec(t, db, `CREATE TRIGGER no_self_invite
		BEFORE INSERT ON invitations
		BEGIN SELECT RAISE(ABORT, 'fault: no self invite'); END`)
	// The founder inviting themselves self-executes; the refused
	// write answers the fixed sentence.
	code, _ := inviteExec(t, srv, keyBy["founder"], "POST",
		"/invitations",
		`{"invitee":"founder","email":"f@example.com","reason":"r"}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("self-exec fault: status %d, want 500", code)
	}
}

func TestCosignFaultsSecondPass(t *testing.T) {
	ctx := context.Background()
	srv, _, led, db, keyBy := faultInviteHall(
		t, "founder", "ada", "brin")

	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	path := fmt.Sprintf("/invitations/%d/cosign", inv.ID)

	// A member below the floor is not in standing: the cosign
	// gate refuses.
	if err := led.SetFloor(ctx, "brin", 0); err != nil {
		t.Fatalf("SetFloor brin: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "brin", Credit: "ada", Groats: 5, Kind: "spend",
	}); err != nil {
		t.Fatalf("sink brin: %v", err)
	}
	if code, _ := inviteExec(t, srv, keyBy["brin"], "POST", path,
		""); code != http.StatusForbidden {
		t.Fatalf("standing refusal: status %d, want 403", code)
	}

	// The founder's cosign write is refused by the store.
	exec(t, db, `CREATE TRIGGER no_cosign BEFORE UPDATE ON invitations
		BEGIN SELECT RAISE(ABORT, 'fault: no cosign'); END`)
	if code, _ := inviteExec(t, srv, keyBy["founder"], "POST", path,
		""); code != http.StatusInternalServerError {
		t.Fatalf("cosign write fault: status %d, want 500", code)
	}
	exec(t, db, `DROP TRIGGER no_cosign`)

	// The mint's own write is refused: the cosign handler answers
	// the mint's 500.
	exec(t, db, `CREATE TRIGGER no_mint_update
		BEFORE UPDATE ON invitations
		WHEN NEW.status = 'minted'
		BEGIN SELECT RAISE(ABORT, 'fault: no mint'); END`)
	if code, _ := inviteExec(t, srv, keyBy["founder"], "POST", path,
		""); code != http.StatusInternalServerError {
		t.Fatalf("mint write fault: status %d, want 500", code)
	}

	// The member's facts read fails: a corrupt row.
	exec(t, db, `UPDATE members SET created = 1.5
		WHERE name = 'brin'`)
	if code, _ := inviteExec(t, srv, keyBy["brin"], "POST", path,
		""); code != http.StatusInternalServerError {
		t.Fatalf("facts fault: status %d, want 500", code)
	}
	exec(t, db, `UPDATE members SET created =
		'2024-12-09T08:00:00.000000000Z' WHERE name = 'brin'`)

}

func TestCosignSurvivesTheGenesisFault(t *testing.T) {
	ctx := context.Background()
	srv, _, led, db, keyBy := faultInviteHall(t, "founder", "ada")
	inv, err := led.DraftInvitation(ctx, "zoe", "z@example.com", "r",
		"ada")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	exec(t, db, `UPDATE schema_migrations
		SET applied_at = 'garbage' WHERE version = 1`)
	if code, _ := inviteExec(t, srv, keyBy["founder"], "POST",
		fmt.Sprintf("/invitations/%d/cosign", inv.ID),
		""); code != http.StatusInternalServerError {
		t.Fatalf("genesis fault: status %d, want 500", code)
	}
}

func TestInviteLookupsReadCorruptExpiry(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, db, _ := faultInviteHall(t, "founder", "ada")
	inv, err := led.SelfExecuteInvitation(ctx, "zoe", "z@example.com",
		"r", "founder", "inv_EXPIRYCRW",
		time.Now().Add(invite.CodeTTL))
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	exec(t, db, `UPDATE invitations SET expires = 'garbage'
		WHERE id = `+fmt.Sprint(inv.ID))

	// A corrupt row reads as unknown in both readers.
	lookup := inviteLookupOf(led,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := lookup(ctx, "inv_EXPIRYCRW"); !errors.Is(err,
		foyer.ErrInviteUnknown) {
		t.Fatalf("lookup: %v, want unknown", err)
	}
	if _, err := signupOf(isurf)(ctx, "inv_EXPIRYCRW",
		"zoe"); !errors.Is(err, foyer.ErrInviteUnknown) {
		t.Fatalf("grant: %v, want unknown", err)
	}
}

func TestSignupGrantRefusesTheWrite(t *testing.T) {
	ctx := context.Background()
	_, isurf, led, db, _ := faultInviteHall(t, "founder", "ada")
	if _, err := led.SelfExecuteInvitation(ctx, "zoe", "z@example.com",
		"r", "founder", "inv_SIGNUPCRW4",
		time.Now().Add(invite.CodeTTL)); err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	// The grant's own write is refused: the minted member's token
	// cannot land.
	exec(t, db, `CREATE TRIGGER no_grant_token
		BEFORE INSERT ON member_tokens
		BEGIN SELECT RAISE(ABORT, 'fault: no grant token'); END`)
	if _, err := signupOf(isurf)(ctx, "inv_SIGNUPCRW4",
		"zoe"); err == nil {
		t.Fatal("a refused grant minted")
	}
}
