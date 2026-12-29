package relay_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func groatsFor(tokens, rate int64) int64 {
	if tokens <= 0 || rate <= 0 {
		return 0
	}
	return (tokens*rate + 999) / 1000
}

// waitEntries polls the journal until it holds n entries — the row
// and its entry land in one terminal call, but the call is still
// running between the two writes. The timeout is fatal: the
// entries are the return value, and a nil slice would panic the
// callers that index it straight after.
func waitEntries(t *testing.T, s *ledger.Store, n int) []ledger.Entry {
	ctx := context.Background()
	t.Helper()
	var es []ledger.Entry
	if !testutil.WaitUntil(2*time.Second, func() bool {
		got, err := s.Entries(ctx)
		if err != nil {
			t.Fatalf("entries: %v", err)
		}
		es = got
		return len(es) >= n
	}) {
		t.Fatalf("journal never reached %d entries", n)
	}
	return es
}

func wantSpendEntry(
	t *testing.T,
	e ledger.Entry,
	debit, credit, job, model string,
	groats int64,
) {
	t.Helper()
	if e.Debit != debit || e.Credit != credit || e.Kind != "spend" ||
		e.Job != job || e.Node != "n_a" || e.Model != model || e.Groats != groats {
		t.Fatalf(
			"entry = %+v, want spend %s → %s, %d groats, job %s on %s (%s)",
			e,
			debit,
			credit,
			groats,
			job,
			"n_a",
			model,
		)
	}
}

func TestAbsentMaxTokensPricedAtDefault(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led

		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			FloorDefault: -3,
			MaxTokens:    4000,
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

	resp := postChat(t, srv, chatBody("m-q4", "hi", false, `"max_tokens":1000`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("capped request: status %d, want 200", resp.StatusCode)
	}
	select {
	case <-jobs:
		waitEntries(t, led, 1)
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}

	resp = postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"uncapped request: status %d, want 402 — an absent cap prices at the "+
				"default, not zero",
			resp.StatusCode,
		)
	}
}

func TestSpendPostsDoubleEntry(t *testing.T) {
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
		if len(es) != 1 {
			t.Fatalf(
				"journal holds %d entries, want exactly one — the entry is never updated",
				len(es),
			)
		}
		want := groatsFor(row.Prompt+row.Output, 1)
		wantSpendEntry(t, es[0], "dev", "op", job.Job, "m-q4", want)
		if bal, err := led.Balance(ctx, "dev"); err != nil || bal != -want {
			t.Fatalf(
				"dev balance %d (err %v), want −%d — spending goes negative",
				bal,
				err,
				want,
			)
		}
		if bal, err := led.Balance(ctx, "op"); err != nil || bal != want {
			t.Fatalf(
				"op balance %d (err %v), want %d — the counterparty earns it back",
				bal,
				err,
				want,
			)
		}
		bals, err := led.ReplayBalances(ctx)
		if err != nil {
			t.Fatalf("replay: %v", err)
		}
		var sum int64
		for _, v := range bals {
			sum += v
		}
		if sum != 0 {
			t.Fatalf(
				"balances sum to %d after one entry, want 0 — the schema's invariant",
				sum,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

func TestStreamErrorPostsSpend(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				n.send(&protocol.StreamDelta{Job: job.Job, Text: "partial "})
				n.send(&protocol.StreamDelta{Job: job.Job, Text: "words"})
				n.send(&protocol.StreamError{Job: job.Job,
					Code: protocol.CodeEngineError, Message: "engine exploded"})
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d — the stream opened before the error, so SSE carries it",
			resp.StatusCode,
		)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	wantPrompt, wantOutput := wantCounts(t, body, "partial ", "words")
	row := waitMetered(t, led, <-jobIDs)
	es := waitEntries(t, led, 1)
	wantSpendEntry(t, es[0], "dev", "dev", row.Job, "m-q4",
		groatsFor(wantPrompt+wantOutput, 250))
}

func TestClientGonePostsSpend(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	gotCancel := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				jobIDs <- ev.Job
				n.send(&protocol.StreamDelta{Job: ev.Job, Text: "first"})
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		srv.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	found := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"first"`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("the content chunk never arrived")
	}
	cancel()

	select {
	case <-gotCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("node never received job.cancel")
	}
	wantPrompt, wantOutput := wantCounts(t, body, "first")
	job := <-jobIDs
	row := waitMetered(t, led, job)
	es := waitEntries(t, led, 1)
	wantSpendEntry(t, es[0], "dev", "dev", row.Job, "m-q4",
		groatsFor(wantPrompt+wantOutput, 250))
}

func TestEstimateOverflowClampsToCeiling(t *testing.T) {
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

	resp := postChat(t, srv, chatBody("m-q4", "hi", false,
		`"max_tokens":9223372036854775807`))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"status %d, want 402 — an unpriceable worst case rejects, it does not "+
				"wrap through",
			resp.StatusCode,
		)
	}
	if m := n.recvMaybe(200 * time.Millisecond); m != nil {
		t.Fatalf("node saw %T after a 402 — no dispatch below the floor", m)
	}
	if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
		t.Fatalf("balance %d (err %v), want 0", bal, err)
	}
}

func TestSpendPricesAtTheServedRung(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-q4": {
			price: protocol.Price{InPer1k: 1, OutPer1k: 2},
			rates: &protocol.EntryRates{
				Challenge: &protocol.Price{InPer1k: 3, OutPer1k: 6},
			},
		},
	}}
	verdicts := &fakeVerdicts{pass: true}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
		cfg.Challenges = verdicts
		cfg.Billing = &relay.Billing{
			Catalog:      cat,
			FloorDefault: -100,
			MaxTokens:    2048,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	advertiseRung(
		t,
		h,
		n,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("minted dispatch: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain: %v", err)
	}
	job := <-jobs
	row := waitMetered(t, led, job.Job)
	es := waitEntries(t, led, 1)
	wantChallenge := (row.Prompt*3 + row.Output*6 + 999) / 1000
	if es[0].Groats != wantChallenge {
		t.Fatalf(
			"minted spend = %d groats, want %d at the challenge override",
			es[0].Groats,
			wantChallenge,
		)
	}

	cat.set("m-q4", fakeEntry{price: protocol.Price{InPer1k: 1, OutPer1k: 2}})
	resp = postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("base dispatch: status %d, want 200", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain: %v", err)
	}
	job = <-jobs
	row = waitMetered(t, led, job.Job)
	es = waitEntries(t, led, 2)
	wantBase := (row.Prompt*1 + row.Output*2 + 999) / 1000
	if es[1].Groats != wantBase {
		t.Fatalf("base spend = %d groats, want %d", es[1].Groats, wantBase)
	}
}
