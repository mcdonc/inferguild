package main

// The governance routes' tests (#580): the gate on every route,
// the reason verbatim in member_events, the refusals' shapes, the
// gift's journal entry and its best-effort balance echo, and the
// store's fault arms.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberapi"
)

// governanceRoutes is the five acts as one table: the path, the
// body the cohort's call carries, and the target member the act
// names. The gate test walks it route by route. The order matters:
// opt-out runs before opt-in, so the opt-in call has an exemption
// to clear when the cohort's arm acts on it.
func governanceRoutes() []struct {
	path string
	body string
} {
	return []struct {
		path string
		body string
	}{
		{"/members/bob/elevate", `{"reason":"the assembly's decision"}`},
		{"/members/bob/opt-out", `{"reason":"the member asked"}`},
		{"/members/bob/opt-in", `{"reason":"the member returned"}`},
		{"/members/bob/draw-cap", `{"cap":5,"reason":"the cap stands"}`},
		{"/gift", `{"from":"ada","to":"brin","groats":1}`},
	}
}

// TestGovernanceRoutesGate pins the acceptance criterion: the
// founding-cohort gate answers every governance route. A plain
// member's token is refused on all five, a keyless call is refused
// on all five, and the cohort's token acts on all five.
func TestGovernanceRoutesGate(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	for _, m := range []string{"brin", "bob"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinTok := mustMemberToken(t, memberTokens, "brin")
	adaTok := mustMemberToken(t, memberTokens, "ada")

	for _, r := range governanceRoutes() {
		sc, body := memberDo(t, srv, adaTok, "POST", r.path, r.body)
		if sc != http.StatusForbidden {
			t.Fatalf("plain member on %s: %d %s, want 403",
				r.path, sc, body)
		}
		sc, body = memberDo(t, srv, "", "POST", r.path, r.body)
		if sc != http.StatusUnauthorized {
			t.Fatalf("keyless on %s: %d %s, want 401", r.path, sc, body)
		}
		sc, body = memberDo(t, srv, brinTok, "POST", r.path, r.body)
		if sc != http.StatusOK {
			t.Fatalf("cohort on %s: %d %s, want 200", r.path, sc, body)
		}
	}
}

// TestGovernanceReasonLandsVerbatim pins the audit trail: each
// act's reason rides the body into member_events verbatim, and the
// draw cap lands as the row the draw reads.
func TestGovernanceReasonLandsVerbatim(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.EnsureMember(ctx, "bob"); err != nil {
		t.Fatalf("EnsureMember(bob): %v", err)
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinTok := mustMemberToken(t, memberTokens, "brin")

	acts := []struct {
		path string
		body string
	}{
		{"/members/bob/elevate", `{"reason":"late, by assembly vote"}`},
		{"/members/bob/opt-out", `{"reason":"the member asked"}`},
		{"/members/bob/opt-in", `{"reason":"the member returned"}`},
		{"/members/bob/draw-cap", `{"cap":5,"reason":"the cap stands"}`},
	}
	for _, a := range acts {
		sc, body := memberDo(t, srv, brinTok, "POST", a.path, a.body)
		if sc != http.StatusOK {
			t.Fatalf("%s: %d %s", a.path, sc, body)
		}
	}

	events, err := led.Events(ctx, "bob")
	if err != nil {
		t.Fatalf("Events(bob): %v", err)
	}
	want := []struct{ kind, detail string }{
		{ledger.EventElevated, "late, by assembly vote"},
		{ledger.EventSweepOptOut, "the member asked"},
		{ledger.EventSweepOptIn, "the member returned"},
		{ledger.EventDrawCapSet, "the cap stands"},
	}
	if len(events) != len(want) {
		t.Fatalf("bob has %d events, want %d: %+v",
			len(events), len(want), events)
	}
	for i, w := range want {
		if events[i].Kind != w.kind || events[i].Detail != w.detail {
			t.Errorf("event %d = %+v, want kind %q detail %q",
				i, events[i], w.kind, w.detail)
		}
	}
	caps, err := led.DrawCaps(ctx)
	if err != nil {
		t.Fatalf("DrawCaps: %v", err)
	}
	if len(caps) != 1 || caps[0].Member != "bob" || caps[0].Cap != 5 {
		t.Fatalf("caps = %+v, want bob at 5", caps)
	}
}

// TestGovernanceRefusals pins the edge's own answers: the state
// refusals (409), the unknown member (404), the body's faults
// (400), and the wrong method (405).
func TestGovernanceRefusals(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	for _, m := range []string{"brin", "bob", "carol"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinTok := mustMemberToken(t, memberTokens, "brin")

	// The second elevation refuses: the mark is permanent.
	sc, body := memberDo(t, srv, brinTok, "POST",
		"/members/brin/elevate", `{"reason":"again"}`)
	if sc != http.StatusConflict {
		t.Fatalf("re-elevate: %d %s, want 409", sc, body)
	}
	// The opt-in of nothing refuses: no exemption stands.
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/carol/opt-in", `{"reason":"nothing to clear"}`)
	if sc != http.StatusConflict {
		t.Fatalf("opt-in of nothing: %d %s, want 409", sc, body)
	}
	// The unknown member refuses on every member route, and on the
	// gift's giver and receiver alike.
	for _, path := range []string{
		"/members/ghost/elevate", "/members/ghost/opt-out",
		"/members/ghost/opt-in", "/members/ghost/draw-cap",
	} {
		sc, body = memberDo(t, srv, brinTok, "POST", path,
			`{"reason":"x","cap":1}`)
		if sc != http.StatusNotFound {
			t.Fatalf("%s: %d %s, want 404", path, sc, body)
		}
	}
	for _, body := range []string{
		`{"from":"ghost","to":"bob","groats":1}`,
		`{"from":"bob","to":"ghost","groats":1}`,
	} {
		sc, respBody := memberDo(t, srv, brinTok, "POST", "/gift", body)
		if sc != http.StatusNotFound {
			t.Fatalf("gift %s: %d %s, want 404", body, sc, respBody)
		}
	}
	// The blank reason refuses on the four member acts.
	for _, path := range []string{
		"/members/bob/elevate", "/members/bob/opt-out",
		"/members/bob/opt-in",
	} {
		sc, body = memberDo(t, srv, brinTok, "POST", path,
			`{"reason":"  "}`)
		if sc != http.StatusBadRequest {
			t.Fatalf("%s blank reason: %d %s, want 400", path, sc, body)
		}
	}
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/draw-cap", `{"reason":"  "}`)
	if sc != http.StatusBadRequest {
		t.Fatalf("draw-cap blank reason: %d %s, want 400", sc, body)
	}
	// The draw cap's own faults: missing, negative.
	for _, body := range []string{
		`{"reason":"x"}`,
		`{"cap":-1,"reason":"x"}`,
	} {
		sc, respBody := memberDo(t, srv, brinTok, "POST",
			"/members/bob/draw-cap", body)
		if sc != http.StatusBadRequest {
			t.Fatalf("draw-cap %s: %d %s, want 400",
				body, sc, respBody)
		}
	}
	// The gift's own faults: self, non-positive, missing ends,
	// multi-line note, and the body that is not one JSON object.
	for _, body := range []string{
		`{"from":"bob","to":"bob","groats":1}`,
		`{"from":"bob","to":"carol","groats":0}`,
		`{"from":"bob","to":"carol","groats":-5}`,
		`{"from":"","to":"carol","groats":1}`,
		`{"from":"bob","to":"","groats":1}`,
		`{"from":"bob","to":"carol","groats":1,"note":"two\nlines"}`,
		`not json`,
	} {
		sc, respBody := memberDo(t, srv, brinTok, "POST", "/gift", body)
		if sc != http.StatusBadRequest {
			t.Fatalf("gift %s: %d %s, want 400", body, sc, respBody)
		}
	}
	// The member acts' body that is not one JSON object refuses
	// too.
	for _, path := range []string{
		"/members/bob/elevate", "/members/bob/draw-cap",
	} {
		sc, body = memberDo(t, srv, brinTok, "POST", path, "not json")
		if sc != http.StatusBadRequest {
			t.Fatalf("%s not-json: %d %s, want 400", path, sc, body)
		}
	}
	// The wrong method refuses on every route.
	for _, path := range []string{
		"/members/bob/elevate", "/members/bob/opt-out",
		"/members/bob/opt-in", "/members/bob/draw-cap", "/gift",
	} {
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+brinTok)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s: %d, want 405", path, resp.StatusCode)
		}
	}
}

// TestGovernanceGiftShape pins the gift's answer and the journal
// entry it committed: the entry id, the note, and both new
// balances.
func TestGovernanceGiftShape(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	for _, m := range []string{"brin", "ada", "bob", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "ada", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	brinTok := mustMemberToken(t, memberTokens, "brin")

	sc, body := memberDo(t, srv, brinTok, "POST", "/gift",
		`{"from":"ada","to":"bob","groats":30,"note":"thanks"}`)
	if sc != http.StatusOK {
		t.Fatalf("gift: %d %s", sc, body)
	}
	var reply memberapi.GiftReply
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode gift reply: %v (%s)", err, body)
	}
	if reply.Entry == 0 || reply.From != "ada" || reply.To != "bob" ||
		reply.Groats != 30 || reply.Note != "thanks" {
		t.Fatalf("gift reply lost the gift: %s", body)
	}
	if reply.FromBalance == nil || *reply.FromBalance != 20 {
		t.Errorf("giver's balance = %v, want 20", reply.FromBalance)
	}
	if reply.ToBalance == nil || *reply.ToBalance != 30 {
		t.Errorf("receiver's balance = %v, want 30", reply.ToBalance)
	}
	entries, err := led.Entries(ctx)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	var gift *ledger.Entry
	for i := range entries {
		if entries[i].Kind == "gift" {
			gift = &entries[i]
		}
	}
	if gift == nil || gift.Note != "thanks" || gift.Groats != 30 {
		t.Fatalf("the journal lacks the gift entry: %+v", gift)
	}
}

// TestGovernanceGiftBalanceEchoIsBestEffort pins the echo's
// posture: the gift commits, and a balance read that faults leaves
// its field out instead of failing the committed act.
func TestGovernanceGiftBalanceEchoIsBestEffort(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	for _, m := range []string{"brin", "a", "b"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	// The overflowing journal rows fault the receiver's balance
	// read alone: the giver's side of the echo stays healthy.
	ddlMember(t, led, `INSERT INTO journal
		(ts, debit, credit, groats, kind)
		VALUES ('2025-01-01T00:00:00Z', 'b', 'brin', 9.0e18, 'gift'),
		       ('2025-01-01T00:00:01Z', 'b', 'brin', 9.0e18, 'gift')`)
	brinTok := mustMemberToken(t, memberTokens, "brin")

	sc, body := memberDo(t, srv, brinTok, "POST", "/gift",
		`{"from":"a","to":"b","groats":1}`)
	if sc != http.StatusOK {
		t.Fatalf("gift under fault: %d %s", sc, body)
	}
	var reply memberapi.GiftReply
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("decode gift reply: %v (%s)", err, body)
	}
	if reply.FromBalance == nil {
		t.Errorf("the giver's balance read faulted too — the echo lost both")
	}
	if reply.ToBalance != nil {
		t.Errorf("the faulted receiver's balance rode the reply: %v",
			*reply.ToBalance)
	}
}

// TestGovernanceStoreFaults pins the store's fault arms: the facts
// read's 500, the decision write's 500, the exemptions read's 500,
// and the gift's floor refusal riding the store's own words.
func TestGovernanceStoreFaults(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	for _, m := range []string{"brin", "bob", "carol"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if err := led.Elevate(ctx, "brin", "the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinTok := mustMemberToken(t, memberTokens, "brin")

	// The facts read faults: the corrupt row answers 500.
	ddlMember(t, led, `UPDATE members SET created = 'not-a-time'
		WHERE name = 'bob'`)
	sc, body := memberDo(t, srv, brinTok, "POST",
		"/members/bob/elevate", `{"reason":"x"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("elevate on a faulted facts read: %d %s", sc, body)
	}
	sc, body = memberDo(t, srv, brinTok, "POST", "/gift",
		`{"from":"bob","to":"carol","groats":1}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("gift on a faulted facts read: %d %s", sc, body)
	}
	ddlMember(t, led, `UPDATE members SET created =
		'2024-12-09T08:00:00.000000000Z' WHERE name = 'bob'`)

	// The decision write faults: the event insert refuses.
	ddlMember(t, led, `CREATE TRIGGER no_event
		BEFORE INSERT ON member_events
		BEGIN SELECT RAISE(ABORT, 'fault: no event'); END`)
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/elevate", `{"reason":"x"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("elevate under the event fault: %d %s", sc, body)
	}
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/opt-out", `{"reason":"x"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("opt-out under the event fault: %d %s", sc, body)
	}
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/draw-cap", `{"cap":5,"reason":"x"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("draw-cap under the event fault: %d %s", sc, body)
	}
	ddlMember(t, led, `DROP TRIGGER no_event`)

	// The clear's own write faults: the opt-out stands, and the
	// opt-in's event insert refuses inside the clear's transaction.
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/opt-out", `{"reason":"x"}`)
	if sc != http.StatusOK {
		t.Fatalf("opt-out before the clear fault: %d %s", sc, body)
	}
	ddlMember(t, led, `CREATE TRIGGER no_event
		BEFORE INSERT ON member_events
		BEGIN SELECT RAISE(ABORT, 'fault: no event'); END`)
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/opt-in", `{"reason":"x"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("opt-in under the event fault: %d %s", sc, body)
	}
	ddlMember(t, led, `DROP TRIGGER no_event`)

	// The exemptions read faults: the table is gone.
	ddlMember(t, led, `DROP TABLE sweep_opt_out`)
	sc, body = memberDo(t, srv, brinTok, "POST",
		"/members/bob/opt-in", `{"reason":"x"}`)
	if sc != http.StatusInternalServerError {
		t.Fatalf("opt-in under the exemptions fault: %d %s", sc, body)
	}

	// The gift past the giver's floor refuses with the store's own
	// words: the edge cannot tell the refusal from a store fault,
	// and the words carry the numbers.
	sc, body = memberDo(t, srv, brinTok, "POST", "/gift",
		`{"from":"carol","to":"bob","groats":999999}`)
	if sc != http.StatusInternalServerError ||
		!strings.Contains(body, "below the floor") {
		t.Fatalf("past-floor gift: %d %s", sc, body)
	}
}

// TestGovernanceHandlerGuards pins the arms the mount cannot
// reach: the handlers' own method guard and ledger guard, and the
// blank name's refusal. The routes mount behind method patterns
// and the founder gate, so the mux answers a wrong method and the
// gate answers a missing ledger on the cohort path; these arms
// keep the handlers correct on any mount — the house's own
// posture for the token handlers' guards.
func TestGovernanceHandlerGuards(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatal(err)
	}
	mt := credstore.NewMemberTokens(led)
	ak := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(mt, ak, led, "", -100, nil, 0, nil,
		discardLogger())

	// The blank name: the handlers' own guards answer 400.
	for _, h := range []struct {
		name string
		fn   func(http.ResponseWriter, *http.Request, string)
	}{
		{"elevate", msurf.memberElevateHandler},
		{"opt-out", msurf.memberOptOutHandler},
		{"opt-in", msurf.memberOptInHandler},
		{"draw-cap", msurf.memberDrawCapHandler},
	} {
		req, _ := http.NewRequest("POST", "/x", nil)
		req.SetPathValue("name", "")
		rr := httptest.NewRecorder()
		h.fn(rr, req, "founder")
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", h.name, rr.Code, rr.Body)
		}
	}

	// The wrong method: mounted without a method pattern, the
	// handlers' own guards answer 405.
	mount := func(
		fn func(http.ResponseWriter, *http.Request, string),
	) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter,
			req *http.Request) {
			fn(w, req, "founder")
		})
	}
	mux := http.NewServeMux()
	mux.Handle("/elevate", mount(msurf.memberElevateHandler))
	mux.Handle("/opt-out", mount(msurf.memberOptOutHandler))
	mux.Handle("/opt-in", mount(msurf.memberOptInHandler))
	mux.Handle("/draw-cap", mount(msurf.memberDrawCapHandler))
	mux.Handle("/gift", mount(msurf.giftHandler))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	for _, path := range []string{
		"/elevate", "/opt-out", "/opt-in", "/draw-cap", "/gift",
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s: %d, want 405", path, resp.StatusCode)
		}
	}

	// The ledger guard on the founder's name: the gate's
	// founder-name path lets the call through with no ledger, and
	// the handlers' own guard answers 503.
	msurf2 := memberWiringOf(mt, ak, nil, "ada", -100, nil, 0, nil,
		discardLogger())
	tok := mustMemberToken(t, mt, "ada")
	mux2 := http.NewServeMux()
	mountMemberRoutes(mux2, msurf2)
	srv2 := httptest.NewServer(mux2)
	t.Cleanup(srv2.Close)
	for _, path := range []string{
		"/members/ada/elevate", "/members/ada/opt-out",
		"/members/ada/opt-in", "/members/ada/draw-cap", "/gift",
	} {
		sc, body := memberDo(t, srv2, tok, "POST", path,
			`{"reason":"x"}`)
		if sc != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d %s, want 503", path, sc, body)
		}
	}
}
