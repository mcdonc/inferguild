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
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func TestClientGoneCreditsDeliveredOnly(t *testing.T) {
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
	reqCtx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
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
	g := groatsFor(wantPrompt+wantOutput, 250)
	wantSpendEntry(t, es[0], "dev", "op", row.Job, "m-q4", g)
	if bal, err := led.Balance(ctx, "op"); err != nil || bal != g {
		t.Fatalf(
			"op earned %d (err %v), want %d — credit for the delivered tokens only",
			bal,
			err,
			g,
		)
	}
	if bal, err := led.Balance(ctx, "dev"); err != nil || bal != -g {
		t.Fatalf(
			"dev balance %d (err %v), want −%d — debited the same partial count",
			bal,
			err,
			g,
		)
	}
}

func TestSelfDealtBoundNodeNetsZero(t *testing.T) {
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
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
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
		g := groatsFor(row.Prompt+row.Output, 250)
		wantSpendEntry(t, es[0], "dev", "dev", row.Job, "m-q4", g)
		if bal, err := led.Balance(ctx, "dev"); err != nil || bal != 0 {
			t.Fatalf(
				"dev balance %d (err %v), want 0 — self-served answers earn nothing",
				bal,
				err,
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
				"balances sum to %d, want 0 — the zero-sum invariant holds",
				sum,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

func TestLyingNodeEarnsNothingExtra(t *testing.T) {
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
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", false)

	jobs := serveEvents(n, []string{"hello guild"},
		protocol.UsageReport{PromptTokens: 9999, OutputTokens: 9999})

	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	wantPrompt, wantOutput := wantCounts(t, body, "hello guild")
	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)

		if row.NodePrompt == nil || *row.NodePrompt != 9999 ||
			row.NodeOutput == nil || *row.NodeOutput != 9999 {
			t.Fatalf(
				"row report %v/%v, want the node's 9999/9999 kept for audit",
				row.NodePrompt,
				row.NodeOutput,
			)
		}
		es := waitEntries(t, led, 1)
		g := groatsFor(wantPrompt+wantOutput, 250)
		wantSpendEntry(t, es[0], "dev", "op", row.Job, "m-q4", g)
		if bal, err := led.Balance(ctx, "op"); err != nil || bal != g {
			t.Fatalf(
				"op earned %d (err %v), want %d — the report inflated nothing",
				bal,
				err,
				g,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

func TestNodeDeathCreditsDelivered(t *testing.T) {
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
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	hold := make(
		chan struct{},
	) // closed at teardown so the pump exits, not leaks
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				n.send(&protocol.StreamDelta{Job: job.Job, Text: "partial"})
				<-hold
				return
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	found := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if strings.Contains(sc.Text(), `"partial"`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("the content chunk never arrived")
	}
	n.close()
	close(hold)

	wantPrompt, wantOutput := wantCounts(t, body, "partial")
	row := waitMetered(t, led, <-jobIDs)
	es := waitEntries(t, led, 1)
	g := groatsFor(wantPrompt+wantOutput, 250)
	wantSpendEntry(t, es[0], "dev", "op", row.Job, "m-q4", g)
	if bal, err := led.Balance(ctx, "op"); err != nil || bal != g {
		t.Fatalf(
			"op earned %d (err %v), want %d — what was delivered at the death, no more",
			bal,
			err,
			g,
		)
	}
}

func TestEarnedTotalIsCreditLegs(t *testing.T) {
	ctx := context.Background()
	led := openTestLedger(t)

	idm := identity.NewMap(testTokens)
	if err := idm.Bind(ctx, "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	if err := idm.Bind(ctx, "n_b", "dev"); err != nil {
		t.Fatalf("bind n_b: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
		}
	})
	na := dialFakeNode(t, srv, "n_a")
	na.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	nb := dialFakeNode(t, srv, "n_b")
	nb.advertise(protocol.NodeStateActive, "m-5", 1)
	waitActive(t, h, "n_b")

	bodyA, bodyB := chatBody("m-q4", "hi", false), chatBody("m-5", "hi", false)
	jobsA := serveEvents(
		na,
		[]string{"hello guild"},
		protocol.UsageReport{},
	)
	jobsB := serveEvents(
		nb,
		[]string{"one body"},
		protocol.UsageReport{},
	)

	for _, body := range []string{bodyA, bodyB} {
		resp := postChat(t, srv, body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	<-jobsA
	<-jobsB

	waitEntries(t, led, 2)
	es, err := led.Entries(ctx)
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	if len(es) != 2 {
		t.Fatalf("journal holds %d entries, want one per job", len(es))
	}

	spent := map[string]int64{}
	earned := map[string]int64{}
	for _, e := range es {
		spent[e.Debit] += e.Groats
		if !e.Voided {
			earned[e.Credit] += e.Groats
		}
	}
	pA, oA := wantCounts(t, bodyA, "hello guild")
	pB, oB := wantCounts(t, bodyB, "one body")
	gA, gB := groatsFor(pA+oA, 250), groatsFor(pB+oB, 250)
	if earned["op"] != gA {
		t.Fatalf(
			"op earned %d, want %d — the credit legs sum",
			earned["op"],
			gA,
		)
	}
	if earned["dev"] != gB {
		t.Fatalf(
			"dev earned %d, want %d — the self-served leg, nothing else",
			earned["dev"],
			gB,
		)
	}
	if spent["dev"] != gA+gB {
		t.Fatalf("dev spent %d, want %d — both debit legs", spent["dev"], gA+gB)
	}
	if bal, err := led.Balance(ctx, "dev"); err != nil || bal != gB-(gA+gB) {
		t.Fatalf(
			"dev balance %d (err %v), want %d — earned minus spent",
			bal,
			err,
			gB-(gA+gB),
		)
	}
	if bal, err := led.Balance(ctx, "op"); err != nil || bal != gA {
		t.Fatalf("op balance %d (err %v), want %d", bal, err, gA)
	}
}
