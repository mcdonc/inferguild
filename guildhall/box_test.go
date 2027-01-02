package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestBoxCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Gift(ctx,
		"alice", ledger.BoxMember, 30, "sweep", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if exit, _, _ := execGuildhall(t, "box"); exit != 2 {
		t.Fatalf("no-ledger box exit = %d, want 2", exit)
	}

	if exit, _, _ := execGuildhall(t, "box",
		"extra", "--ledger", path,
	); exit != 2 {
		t.Fatalf("positional box exit = %d, want 2", exit)
	}

	code, out, _ := execGuildhall(t, "box", "--ledger", path)
	if code != 0 {
		t.Fatalf("box exit = %d, want 0", code)
	}
	if !strings.Contains(out, "the common box") ||
		!strings.Contains(out, "30 groats") {
		t.Fatalf("box output %q lacks the depth", out)
	}
}

// The box route's tests (#582): the member surface answers the
// depth to any member's token, and the posture — the gate's refusal
// of the keyless call, the 200's shape, the handler's own guards,
// the store's fault — is pinned the way the member surface's other
// routes are.

func TestBoxRoute(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	for _, m := range []string{"ada", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "ada", Groats: 500, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Gift(ctx, "ada", ledger.BoxMember, 400,
		"the assembly's gift", -100); err != nil {
		t.Fatalf("gift: %v", err)
	}
	adaTok := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaTok, "GET", "/box", "")
	if sc != http.StatusOK {
		t.Fatalf("box: %d %s", sc, body)
	}
	var reply struct {
		Balance int64 `json:"balance"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode box reply: %v (%s)", err, body)
	}
	if reply.Balance != 400 {
		t.Fatalf("box depth: %d, want 400", reply.Balance)
	}
}

func TestBoxRouteGate(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)

	// The keyless call: the member gate refuses — the depth is the
	// guild's shared number, but it is not for the street.
	sc, body := memberDo(t, srv, "", "GET", "/box", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("box without a token: %d %s, want 401", sc, body)
	}

	// The handler's own method guard, called directly — the mux
	// pattern would answer the same 405, but the handler stays
	// correct on any mount.
	surf := memberWiringOf(memberTokens, nil, led, "", -100,
		nil, 0, nil, discardLogger())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/box", nil)
	surf.boxHandler(rec, req, "ada")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("box PUT: %d, want 405", rec.Code)
	}

	// The ledger that is not there: the surface's own 503.
	nilSurf := memberWiringOf(memberTokens, nil, nil, "", -100,
		nil, 0, nil, discardLogger())
	rec = httptest.NewRecorder()
	nilSurf.boxHandler(rec,
		httptest.NewRequest(http.MethodGet, "/box", nil), "ada")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("box without a ledger: %d, want 503", rec.Code)
	}
}

func TestBoxRouteStoreFault(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	adaTok := mustMemberToken(t, memberTokens, "ada")
	// The overflowing journal rows fault the box's balance read —
	// the depth cannot be replayed, and the route answers the
	// member surface's fixed sentence with the fault logged.
	ddlMember(t, led, `INSERT INTO journal
		(ts, debit, credit, groats, kind)
		VALUES ('2025-01-01T00:00:00Z', 'ada', 'common-box', 9.0e18, 'gift'),
		       ('2025-01-01T00:00:01Z', 'ada', 'common-box', 9.0e18, 'gift')`)
	sc, body := memberDo(t, srv, adaTok, "GET", "/box", "")
	if sc != http.StatusInternalServerError {
		t.Fatalf("box under fault: %d %s, want 500", sc, body)
	}
	if !strings.Contains(body, "the depth failed") {
		t.Fatalf("box fault body lost the sentence: %s", body)
	}
}
