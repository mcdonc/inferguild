package relay_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #34: spend-into-debt — the floor gate and the double entry ---

// groatsFor restates the posting rule where it is pinned: count ×
// groats-per-K, rounded up.
func groatsFor(tokens, rate int64) int64 {
	if tokens <= 0 || rate <= 0 {
		return 0
	}
	return (tokens*rate + 999) / 1000
}

// waitEntries polls the journal until it holds n entries — the row
// and its entry land in one terminal call, but the call is still
// running between the two writes.
func waitEntries(t *testing.T, s *ledger.Store, n int) []ledger.Entry {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		es, err := s.Entries()
		if err != nil {
			t.Fatalf("entries: %v", err)
		}
		if len(es) >= n {
			return es
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("journal never reached %d entries", n)
	return nil
}

// wantSpendEntry pins one spend entry's whole shape.
func wantSpendEntry(
	t *testing.T,
	e ledger.Entry,
	debit, credit, job, node, model string,
	groats int64,
) {
	t.Helper()
	if e.Debit != debit || e.Credit != credit || e.Kind != "spend" ||
		e.Job != job || e.Node != node || e.Model != model || e.Groats != groats {
		t.Fatalf(
			"entry = %+v, want spend %s → %s, %d groats, job %s on %s (%s)",
			e,
			debit,
			credit,
			groats,
			job,
			node,
			model,
		)
	}
}

// errorEnvelope decodes one OpenAI error body.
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

// TestFloorRejectsBeforeDispatch pins the gate: a member whose
// balance cannot pay the worst case above the floor is answered
// before dispatch — the OpenAI error envelope at 402 with code
// below_floor — and the node never sees a job.start.
func TestFloorRejectsBeforeDispatch(t *testing.T) {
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

	// No max_tokens: the estimate is the config budget — 500 tokens
	// at 1 grot per K prices at 1 grot, and a balance of 0 at floor
	// 0 cannot pay it.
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

	// Nothing was dispatched, metered, or posted.
	if m := n.recvMaybe(200 * time.Millisecond); m != nil {
		t.Fatalf("node saw %T after a 402 — no dispatch below the floor", m)
	}
	if es, err := led.Entries(); err != nil || len(es) != 0 {
		t.Fatalf("entries = %v (err %v), want none", es, err)
	}
	if bal, err := led.Balance("dev"); err != nil || bal != 0 {
		t.Fatalf("balance %d (err %v), want 0", bal, err)
	}
}

// TestAbsentMaxTokensPricedAtDefault pins the estimate's honesty: a
// request without max_tokens is priced at the config budget, never
// at zero — the uncapped request below is rejected where a
// zero-priced one would pass.
func TestAbsentMaxTokensPricedAtDefault(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		// 4,000-token budget at 1 grot per K: an absent cap prices
		// at 4 groats; a member at floor −3 passes only with a cap
		// small enough to price at 1.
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
		"stop",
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

// TestFloorRowOverridesConfigDefault pins the floor's source: a
// floors row in the members table beats the config default — the
// assembly's per-member number over the founder's blanket one.
func TestFloorRowOverridesConfigDefault(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		// Estimate 3 groats (3,000-token budget at 1 per K): above
		// a default floor of −10, below a floors row of −2.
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
		"stop",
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

	if err := led.SetFloor("dev", -2); err != nil {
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

// TestSpendPostsDoubleEntry pins the posting on the happy path: one
// metered job, one journal entry — debit the requesting member,
// credit the serving node's member, both legs at the metered
// amount, and the balances sum to zero.
func TestSpendPostsDoubleEntry(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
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
		"stop",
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
		wantSpendEntry(t, es[0], "dev", "op", job.Job, "n_a", "m-q4", want)
		if bal, err := led.Balance("dev"); err != nil || bal != -want {
			t.Fatalf(
				"dev balance %d (err %v), want −%d — spending goes negative",
				bal,
				err,
				want,
			)
		}
		if bal, err := led.Balance("op"); err != nil || bal != want {
			t.Fatalf(
				"op balance %d (err %v), want %d — the counterparty earns it back",
				bal,
				err,
				want,
			)
		}
		bals, err := led.ReplayBalances()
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

// TestUnboundNodeSelfDeals pins the unbound fallback: a node with
// no member binding posts both legs as the requesting member — the
// entry exists for audit, the balance is unchanged.
func TestUnboundNodeSelfDeals(t *testing.T) {
	led := openTestLedger(t)
	// No Identity on the config: n_a has no binding.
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
		"stop",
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
		wantSpendEntry(t, es[0], "dev", "dev", job.Job, "n_a", "m-q4", want)
		if bal, err := led.Balance("dev"); err != nil || bal != 0 {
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

// TestStreamErrorPostsSpend pins the error terminal path: a stream
// that fails mid-way still bills what the metering row says was
// delivered.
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
	wantSpendEntry(t, es[0], "dev", "dev", row.Job, "n_a", "m-q4",
		groatsFor(wantPrompt+wantOutput, 250))
}

// TestClientGonePostsSpend pins the client-gone terminal path: a
// client that walks away mid-stream still pays for exactly the
// deltas it received.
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
	wantSpendEntry(t, es[0], "dev", "dev", row.Job, "n_a", "m-q4",
		groatsFor(wantPrompt+wantOutput, 250))
}

// TestGateIsNotALock pins the concurrency honesty: two requests
// checked simultaneously at balance 0 both pass, both are served,
// and the second debit lands below the floor — the post never
// refuses; the *next* request is the one rejected.
func TestGateIsNotALock(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		// Estimate 3 groats (12-token budget at 250 per K), floor
		// −3: each request alone passes at balance 0; two served
		// jobs bill 3 each and land the balance at −6.
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -3,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	// The node holds both streams open until both job.starts have
	// arrived — both pre-flight checks ran at balance 0 — then
	// answers both, so both debits land.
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
	if bal, err := led.Balance("dev"); err != nil || bal != -6 {
		t.Fatalf(
			"balance %d (err %v), want −6 — below the floor: the post never refuses",
			bal,
			err,
		)
	}

	// The gate holds for whoever comes next: −6 − 3 < −3.
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf(
			"status %d, want 402 — the request after the below-floor debit is the "+
				"one rejected",
			resp.StatusCode,
		)
	}
}

// TestEstimateOverflowClampsToCeiling pins the overflow guard: a
// max_tokens whose priced product cannot be held in an integer is
// priced at the ceiling and rejected — never at a wrapped negative
// that waves an unpriceable worst case through the gate.
func TestEstimateOverflowClampsToCeiling(t *testing.T) {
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
	if bal, err := led.Balance("dev"); err != nil || bal != 0 {
		t.Fatalf("balance %d (err %v), want 0", bal, err)
	}
}

// TestFloorBoundaryEqualityPasses pins the boundary: balance −
// estimate exactly at the floor is admitted — the floor is the
// limit, not a margin.
func TestFloorBoundaryEqualityPasses(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		// Estimate 3 groats (3,000-token budget at 1 per K); the
		// floor is −3: 0 − 3 = −3 exactly, admitted.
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
		"stop",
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

// TestSpendPricesAtTheServedRung pins #92's per-rung pricing end to
// end: a slot routed through the challenge mint bills at the
// challenge override, the same request on an override-less rung
// bills at the base price, and both entries post as one double
// entry each.
func TestSpendPricesAtTheServedRung(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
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
		protocol.NodeStateActive,
		protocol.AssuranceDeclared,
		"",
	)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello guild"},
		protocol.UsageReport{},
		"stop",
	)

	// The mint routes the declared slot at the challenge rung; the
	// spend bills the override.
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

	// The override drops off the Book of Rates; the same request
	// bills the base price.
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

// --- #253: the floor gate stands aside for self-dealt jobs ---

// TestSelfDealtJobBypassesFloorGate pins the escape: when the only
// node serving the model is bound to the requester, the job posts
// both legs to one account and the balance never moves, so the floor
// gate stands aside even though the worst case exceeds the floor's
// slack. This is the solo-guild shape: a founder serving their own
// model at balance 0 would otherwise be locked out forever.
func TestSelfDealtJobBypassesFloorGate(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		// Worst case 200 groats (200,000-token budget at 1 grot per
		// K) against a −100 floor: the gate would reject a balance-0
		// member, but the only server is the requester.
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
		"stop",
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
		wantSpendEntry(t, es[0], "dev", "dev", job.Job, "n_a", "m-q4", want)
		if bal, err := led.Balance("dev"); err != nil || bal != 0 {
			t.Fatalf(
				"balance %d (err %v), want 0 — the self-dealt entry moves nothing",
				bal, err,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestFloorGateStillAppliesWhenAStrangerServes pins the escape's
// boundary: a node bound to a member other than the requester could
// take the job as real debt, so the floor gate applies as before.
func TestFloorGateStillAppliesWhenAStrangerServes(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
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

// TestFloorGateAppliesInMixedGuild pins the escape's conservative
// scope (#253): a stranger node serving the model disproves the
// escape even when the requester's own node serves it too. The gate
// reads bindings, not routability, so a stranger whose slots are
// full — or whose rung this requester's floor excludes — still keeps
// the gate on. This is the residual the solo-guild fix leaves: a
// guild with any stranger advertising the model still gates.
func TestFloorGateAppliesInMixedGuild(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	if err := idm.Bind("n_b", "op"); err != nil {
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

// TestUnboundNodeBypassesFloorGate pins the unbound half of the
// escape: a serving node with no member binding posts its entry to
// the requester anyway, so it cannot move the balance and the gate
// stands aside.
func TestUnboundNodeBypassesFloorGate(t *testing.T) {
	led := openTestLedger(t)
	// The identity store is configured, but n_a is left unbound.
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
		"stop",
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
		wantSpendEntry(t, es[0], "dev", "dev", job.Job, "n_a", "m-q4", want)
		if bal, err := led.Balance("dev"); err != nil || bal != 0 {
			t.Fatalf("balance %d (err %v), want 0", bal, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}
