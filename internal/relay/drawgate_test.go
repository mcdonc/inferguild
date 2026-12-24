package relay_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #266: the floor gate is no longer a refusal it cannot
// --- answer. When a request's worst case would breach the floor,
// --- the gate asks the common box to draw the member the shortfall
// --- and lets the request through on the draw. The box is the
// --- buffer, the draw is the mechanism, and the per-cycle cap is
// --- the bound on what one member can take.

// fundBox puts groats in the common box so a draw has something to
// draw, and grants dev a per-cycle cap. Both are the assembly's
// doing: the box is filled by contribution, the cap is decided at
// assembly night.
func fundBoxAndCap(t *testing.T, s *ledger.Store, cap int64) {
	t.Helper()
	if err := s.EnsureMember("sponsor"); err != nil {
		t.Fatalf("EnsureMember sponsor: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit: "sponsor", Credit: ledger.BoxMember, Groats: 100, Kind: "gift",
	}); err != nil {
		t.Fatalf("fund the box: %v", err)
	}
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := s.SetDrawCap("dev", cap,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
}

// drawBilling is the gate's billing for these tests: a 500-token
// budget at 1 grot per K prices the worst case at 1 grot, against a
// floor of 0. A member at 0 cannot pay it, so the gate would refuse
// — the draw is what answers instead.
func drawBilling() *relay.Billing {
	return &relay.Billing{
		RateDefault:    1,
		FloorDefault:   0,
		MaxTokens:      500,
		DrawCycle:      24 * time.Hour,
		DrawCapDefault: 0,
	}
}

// TestFloorGateDrawsFromTheBoxWhenItCanFund pins the buffer working:
// a member at the floor, a box that can pay the shortfall, and a cap
// that allows it — the gate draws instead of refusing, the request
// runs, and the draw is one journal entry, box down and member up.
func TestFloorGateDrawsFromTheBoxWhenItCanFund(t *testing.T) {
	led := openTestLedger(t)
	fundBoxAndCap(t, led, 50)

	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = drawBilling()
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	jobs := serveEvents(n, []string{"hello guild"}, protocol.UsageReport{}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the box draw funds the gate", resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}

	// The draw landed as its own journal entry: the box paid, dev
	// was credited, and the amount is the shortfall the gate needed
	// (floor 0 + estimate 1 − balance 0).
	es := waitEntries(t, led, 2)
	var draw *ledger.Entry
	for i := range es {
		if es[i].Kind == "draw" {
			draw = &es[i]
		}
	}
	if draw == nil {
		t.Fatal("no draw entry — the gate refused instead of drawing")
	}
	if draw.Debit != ledger.BoxMember || draw.Credit != "dev" {
		t.Errorf("draw runs %s → %s, want the common box → dev",
			draw.Debit, draw.Credit)
	}
	if draw.Groats != 1 {
		t.Errorf("draw of %d groats, want 1 — the exact shortfall", draw.Groats)
	}
	if bal, err := led.Balance(ledger.BoxMember); err != nil || bal != 99 {
		t.Errorf("box balance %d (err %v), want 99 — the draw drew one grot",
			bal, err)
	}
}

// TestFloorGateRefusesWhenTheBoxIsDry pins the box's limit: the cap
// allows the draw, but the box has no groats to give, so the
// refusal stands — and the assembly hears of it as a member event.
func TestFloorGateRefusesWhenTheBoxIsDry(t *testing.T) {
	led := openTestLedger(t)
	// A cap, so the box — not the cap — is what binds.
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := led.SetDrawCap("dev", 50,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = drawBilling()
	})

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402 — the box is dry", resp.StatusCode)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "below_floor" || typ != "insufficient_quota" {
		t.Errorf("envelope = %q/%q, want below_floor/insufficient_quota", code, typ)
	}

	// The refusal is recorded: the assembly sees a member who was
	// refused a draw, not a silent 402.
	events, err := led.Events("dev")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	var refused bool
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawRefused {
			refused = true
		}
	}
	if !refused {
		t.Error("a dry-box refusal wrote no member event")
	}
	// Nothing moved: no draw entry, dev's balance untouched.
	if es, _ := led.Entries(); len(es) != 0 {
		t.Errorf("journal holds %d entries, want none — a refused draw posts nothing",
			len(es))
	}
	if bal, _ := led.Balance("dev"); bal != 0 {
		t.Errorf("dev balance %d, want 0 — a refused draw moves no groats", bal)
	}
}

// TestFloorGateRefusesWhenNoCapIsGranted pins the default: no cap
// row and a zero guild default means nothing is granted, so the
// refusal stands — and the assembly hears of it as a member event,
// like every other refusal.
func TestFloorGateRefusesWhenNoCapIsGranted(t *testing.T) {
	led := openTestLedger(t)
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = drawBilling()
	})

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402 — no cap is granted", resp.StatusCode)
	}
	events, err := led.Events("dev")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	var refused bool
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawRefused {
			refused = true
		}
	}
	if !refused {
		t.Error("a no-cap refusal wrote no member event — the assembly " +
			"hears of every refusal")
	}
	if es, _ := led.Entries(); len(es) != 0 {
		t.Errorf("journal holds %d entries, want none", len(es))
	}
}

// TestFloorGateRefusesWhenTheCapCannotFund pins the cap's limit: the
// worst case asks the box for more than the member's cap allows, so
// the cap binds — before the box is even consulted — the refusal
// stands, and the assembly hears of it as a member event.
func TestFloorGateRefusesWhenTheCapCannotFund(t *testing.T) {
	led := openTestLedger(t)
	// A cap of 1 against a worst case of 2: the draw needs 2, the
	// cap funds at most 1.
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := led.SetDrawCap("dev", 1,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		// 1500 tokens at 1 grot per K prices the worst case at 2.
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: 0, MaxTokens: 1500,
			DrawCycle: 24 * time.Hour, DrawCapDefault: 0,
		}
	})

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402 — the cap cannot fund the draw",
			resp.StatusCode)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "below_floor" || typ != "insufficient_quota" {
		t.Errorf("envelope = %q/%q, want below_floor/insufficient_quota",
			code, typ)
	}

	// The refusal is recorded: the assembly sees a member whose cap
	// could not fund the draw.
	events, err := led.Events("dev")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	var detail string
	var refused bool
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawRefused {
			refused = true
			detail = ev.Detail
		}
	}
	if !refused {
		t.Error("a cap refusal wrote no member event")
	}
	// The detail names the cap, not the box: the cap bound before
	// the box was consulted, even though the box is dry too.
	if !strings.Contains(detail, "cap") ||
		strings.Contains(detail, "box") {
		t.Errorf("refusal detail = %q, want it to name the cap, "+
			"not the box", detail)
	}
	// Nothing moved: the cap bound before the box, so the box is
	// untouched and dev's balance is too.
	if es, _ := led.Entries(); len(es) != 0 {
		t.Errorf("journal holds %d entries, want none", len(es))
	}
	if bal, _ := led.Balance(ledger.BoxMember); bal != 0 {
		t.Errorf("box balance %d, want 0 — the cap bound, "+
			"the box was never consulted", bal)
	}
}
