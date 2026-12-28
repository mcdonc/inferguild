package relay_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func errorEnvelope(
	t *testing.T,
	resp *http.Response,
) (message, typ, code string) {
	t.Helper()
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	return e.Error.Message, e.Error.Type, e.Error.Code
}

func TestFloorRejectsBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: 0,
			MaxTokens:    500,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want 402", resp.StatusCode)
	}
	msg, typ, code := errorEnvelope(t, resp)
	if code != "below_floor" || typ != "insufficient_quota" {
		t.Fatalf(
			"envelope = %q/%q, want code below_floor, type insufficient_quota",
			code,
			typ,
		)
	}
	for _, want := range []string{
		"balance 0 groats",
		"m-q4",
		"floor of 0 groats",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q does not name %q", msg, want)
		}
	}

	if m := n.recvMaybe(200 * time.Millisecond); m != nil {
		t.Fatalf("node saw %T after a 402 — no dispatch below the floor", m)
	}
	if es, err := led.Entries(ctx); err != nil || len(es) != 0 {
		t.Fatalf("entries = %v (err %v), want none", es, err)
	}
	if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
		t.Fatalf("balance %d (err %v), want 0", bal, err)
	}
}

func TestFloorRowOverridesConfigDefault(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led

		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -10,
			MaxTokens:    3000,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d, want 200 — the config default floor admits the request",
			resp.StatusCode,
		)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}

	if err := led.SetFloor(ctx, "dev", -2); err != nil {
		t.Fatalf("set floor: %v", err)
	}
	resp = postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"status %d, want 402 — the floors row tightens past the estimate",
			resp.StatusCode,
		)
	}
}

func TestUnboundNodeSelfDeals(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)

	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    2048,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		es := waitEntries(t, led, 1)
		want := groatsFor(row.Prompt+row.Output, 1)
		wantSpendEntry(t, es[0], "dev", "dev", job.Job, "m-q4", want)
		if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
			t.Fatalf(
				"balance %d (err %v), want 0 — a self-dealt entry moves nothing",
				bal,
				err,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

func TestGateIsNotALock(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm

		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -3,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	// Two slots for two concurrent dispatches: the test is about the
	// billing floor running before either debit lands, and #380 keeps
	// a burst past a node's advertised headroom off its queue.
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")

	go func() {
		var jobs []string
		answered := false
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				// The read side ended: answer whatever arrived, so a
				// short count surfaces as a wrong balance, not a
				// hang.
				if !answered {
					for _, id := range jobs {
						n.send(
							&protocol.StreamDone{Job: id, FinishReason: "stop"},
						)
					}
				}
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			jobs = append(jobs, job.Job)
			n.send(&protocol.StreamDelta{Job: job.Job, Text: "hello guild"})
			if len(jobs) == 2 {
				answered = true
				for _, id := range jobs {
					n.send(&protocol.StreamDone{Job: id, FinishReason: "stop"})
				}
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	statuses := make(chan int, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(srv.URL+"/v1/chat/completions",
				"application/json", strings.NewReader(body))
			if err != nil {
				t.Errorf("POST chat: %v", err)
				return
			}
			defer resp.Body.Close()
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Errorf("drain SSE: %v", err)
			}
			statuses <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st != http.StatusOK {
			t.Fatalf(
				"a gated request was answered %d — both checks ran before either debit "+
					"landed",
				st,
			)
		}
	}

	waitEntries(t, led, 2)
	if bal, err := led.Balance(ctx, "dev"); err != nil || bal != -6 {
		t.Fatalf(
			"balance %d (err %v), want −6 — below the floor: the post never refuses",
			bal,
			err,
		)
	}

	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"status %d, want 402 — the request after the below-floor debit is the "+
				"one rejected",
			resp.StatusCode,
		)
	}
}

func TestFloorBoundaryEqualityPasses(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led

		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -3,
			MaxTokens:    3000,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d, want 200 — balance minus estimate at exactly the floor passes",
			resp.StatusCode,
		)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

func TestSelfDealtJobBypassesFloorGate(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm

		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    200000,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d, want 200 — a self-dealt job cannot move the balance",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		es := waitEntries(t, led, 1)
		want := groatsFor(row.Prompt+row.Output, 1)
		wantSpendEntry(t, es[0], "dev", "dev", job.Job, "m-q4", want)
		if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
			t.Fatalf(
				"balance %d (err %v), want 0 — the self-dealt entry moves nothing",
				bal, err,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

func TestFloorGateStillAppliesWhenAStrangerServes(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    200000,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"status %d, want 402 — a stranger's node could take the job",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "below_floor" || typ != "insufficient_quota" {
		t.Fatalf(
			"envelope = %q/%q, want code below_floor, type insufficient_quota",
			code, typ,
		)
	}
	if m := n.recvMaybe(200 * time.Millisecond); m != nil {
		t.Fatalf("node saw %T after a 402 — no dispatch below the floor", m)
	}
}

func TestFloorGateAppliesInMixedGuild(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	if err := idm.Bind(ctx, "n_b", "op"); err != nil {
		t.Fatalf("bind n_b: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    200000,
		}
	})
	self := dialFakeNode(t, srv, "n_a")
	self.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	stranger := dialFakeNode(t, srv, "n_b")
	stranger.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_b")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"status %d, want 402 — a stranger serves the model, so the gate prices",
			resp.StatusCode,
		)
	}
	_, typ, code := errorEnvelope(t, resp)
	if code != "below_floor" || typ != "insufficient_quota" {
		t.Fatalf(
			"envelope = %q/%q, want code below_floor, type insufficient_quota",
			code, typ,
		)
	}
	if m := self.recvMaybe(200 * time.Millisecond); m != nil {
		t.Fatalf("node saw %T after a 402 — no dispatch below the floor", m)
	}
}

func TestUnboundNodeBypassesFloorGate(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)

	idm := identity.NewMap(testTokens)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -100,
			MaxTokens:    200000,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d, want 200 — an unbound node self-deals",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		es := waitEntries(t, led, 1)
		want := groatsFor(row.Prompt+row.Output, 1)
		wantSpendEntry(t, es[0], "dev", "dev", job.Job, "m-q4", want)
		if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
			t.Fatalf("balance %d (err %v), want 0", bal, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}
