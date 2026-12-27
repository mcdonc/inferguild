package relay_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func fundBoxAndCap(t *testing.T, s *ledger.Store, cap int64) {
	ctx := context.Background()
	t.Helper()
	if err := s.EnsureMember(ctx, "sponsor"); err != nil {
		t.Fatalf("EnsureMember sponsor: %v", err)
	}
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "sponsor", Credit: ledger.BoxMember, Groats: 100, Kind: "gift",
	}); err != nil {
		t.Fatalf("fund the box: %v", err)
	}
	if err := s.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := s.SetDrawCap(ctx, "dev", cap,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
}

func drawBilling() *relay.Billing {
	return &relay.Billing{
		RateDefault:    1,
		FloorDefault:   0,
		MaxTokens:      500,
		DrawCycle:      24 * time.Hour,
		DrawCapDefault: 0,
	}
}

func TestFloorGateDrawsFromTheBoxWhenItCanFund(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	fundBoxAndCap(t, led, 50)

	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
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
	jobs := serveEvents(n, []string{"hello guild"}, protocol.UsageReport{})

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the box draw funds the gate", resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}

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
	if bal, err := led.Balance(ctx, ledger.BoxMember); err != nil || bal != 99 {
		t.Errorf("box balance %d (err %v), want 99 — the draw drew one grot",
			bal, err)
	}
}

func TestFloorGateRefusesWhenTheBoxIsDry(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)

	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := led.SetDrawCap(ctx, "dev", 50,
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

	events, err := led.Events(ctx, "dev")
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

	if es, _ := led.Entries(ctx); len(es) != 0 {
		t.Errorf("journal holds %d entries, want none — a refused draw posts nothing",
			len(es))
	}
	if bal, _ := led.Balance(ctx, "dev"); bal != 0 {
		t.Errorf("dev balance %d, want 0 — a refused draw moves no groats", bal)
	}
}

func TestFloorGateRefusesWhenNoCapIsGranted(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	if err := led.EnsureMember(ctx, "dev"); err != nil {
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
	events, err := led.Events(ctx, "dev")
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
	if es, _ := led.Entries(ctx); len(es) != 0 {
		t.Errorf("journal holds %d entries, want none", len(es))
	}
}

func TestFloorGateRefusesWhenTheCapCannotFund(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)

	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := led.SetDrawCap(ctx, "dev", 1,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led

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

	events, err := led.Events(ctx, "dev")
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

	if !strings.Contains(detail, "cap") ||
		strings.Contains(detail, "box") {
		t.Errorf("refusal detail = %q, want it to name the cap, "+
			"not the box", detail)
	}

	if es, _ := led.Entries(ctx); len(es) != 0 {
		t.Errorf("journal holds %d entries, want none", len(es))
	}
	if bal, _ := led.Balance(ctx, ledger.BoxMember); bal != 0 {
		t.Errorf("box balance %d, want 0 — the cap bound, "+
			"the box was never consulted", bal)
	}
}
