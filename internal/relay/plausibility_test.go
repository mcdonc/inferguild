package relay_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #36: throughput plausibility — answers faster than the class
// --- allows are flagged for review (#336), not denied

// The bands in these tests are deliberately absurd — 1e-6 tok/s
// flags any multi-delta stream the test can produce, 1e9 admits
// any — so the verdicts are deterministic whatever the machine's
// real timing; the arithmetic at realistic rates is pinned in the
// internal tests.

// TestTooFastIsFlaggedAndPaid pins #336's core: a job whose
// measured delivery rate exceeds the band still posts its credit —
// the member's debit stands, the node is paid, and the replayed
// balances sum to zero — and the verdict rides the metering row as
// a plausibility member event on the node operator. A conversation,
// not a verdict.
func TestTooFastIsFlaggedAndPaid(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e-6,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello", " guild"},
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
		if !row.Sharpened {
			t.Fatal("the row does not carry the sharpened verdict")
		}
		es := waitEntries(t, led, 1)
		g := groatsFor(row.Prompt+row.Output, 250)
		wantSpendEntry(t, es[0], "dev", "op", row.Job, "n_a", "m-q4", g)
		if es[0].Voided {
			t.Fatal("the entry voided the credit — #336 posts it as earned")
		}
		if bal, err := led.Balance("dev"); err != nil || bal != -g {
			t.Fatalf(
				"dev balance %d (err %v), want −%d — the debit stands",
				bal,
				err,
				g,
			)
		}
		if bal, err := led.Balance("op"); err != nil || bal != g {
			t.Fatalf(
				"op earned %d (err %v), want %d — the credit posts as earned",
				bal,
				err,
				g,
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
				"balances sum to %d, want 0 — the credit posts and #35's net-zero "+
					"stands",
				sum,
			)
		}
		ev := waitMemberEvent(t, led, "op", ledger.EventPlausibility)
		if !strings.Contains(ev.Detail, "m-q4") {
			t.Fatalf("plausibility event detail %q does not name the model", ev.Detail)
		}
		if !strings.Contains(ev.Detail, "n_a") {
			t.Fatalf("plausibility event detail %q does not name the node", ev.Detail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestPlausibleSpeedEarnsNormally is the regression guard: a stream
// inside the band posts the ordinary credit-rules entry — the check
// must not flag honest nodes.
func TestPlausibleSpeedEarnsNormally(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e9,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello", " guild"},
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
		if row.Sharpened {
			t.Fatal("an inside-band stream was marked sharpened")
		}
		es := waitEntries(t, led, 1)
		g := groatsFor(row.Prompt+row.Output, 250)
		if es[0].Voided {
			t.Fatal("an inside-band stream had its credit voided")
		}
		if bal, err := led.Balance("op"); err != nil || bal != g {
			t.Fatalf(
				"op earned %d (err %v), want %d — plausible speed earns normally",
				bal,
				err,
				g,
			)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestOneDeltaNotJudged pins the short-stream rule: a one-delta
// answer posts normally even under an absurdly tight band — a rate
// needs a window.
func TestOneDeltaNotJudged(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e-6,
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
				// One delta, then done: no window, no verdict.
				n.send(&protocol.StreamDelta{Job: job.Job, Text: "hello guild"})
				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	row := waitMetered(t, led, <-jobIDs)
	if row.Sharpened {
		t.Fatal("a one-delta answer was judged — a rate needs a window")
	}
	es := waitEntries(t, led, 1)
	g := groatsFor(row.Prompt+row.Output, 250)
	if es[0].Voided {
		t.Fatal("a one-delta answer had its credit voided")
	}
	if bal, err := led.Balance("op"); err != nil || bal != g {
		t.Fatalf(
			"op earned %d (err %v), want %d — short streams post normally",
			bal,
			err,
			g,
		)
	}
}

// TestLyingReportChangesNoVerdict pins the measurement's
// gateway-side rule: a node that reports an absurd usage_report
// changes nothing — the verdict reads the gateway's count, and the
// discrepancy stays in the row for the audit.
func TestLyingReportChangesNoVerdict(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e9,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	// The report is absurd — a billion tokens against a two-word
	// exchange. If the report were the measurement, the rate would
	// flag the node; the gateway's count says the stream is slow.
	jobs := serveEvents(
		n,
		[]string{"hello", " guild"},
		protocol.UsageReport{
			PromptTokens: 999999999,
			OutputTokens: 999999999,
		},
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
		if row.NodeOutput == nil || *row.NodeOutput != 999999999 {
			t.Fatalf(
				"row report %v, want the node's billion kept for audit",
				row.NodeOutput,
			)
		}
		if row.Sharpened {
			t.Fatal(
				"the report framed an honest stream — the measurement is the gateway's " +
					"count",
			)
		}
		es := waitEntries(t, led, 1)
		g := groatsFor(row.Prompt+row.Output, 250)
		if es[0].Voided {
			t.Fatal("the report voided an honest stream")
		}
		if bal, err := led.Balance("op"); err != nil || bal != g {
			t.Fatalf("op earned %d (err %v), want %d", bal, err, g)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestBufferedStreamIsJudged pins the buffered half: stream:false
// accumulates deltas before the single body write, and the window
// stamps the arrivals — substitution via the buffered path earns
// nothing either.
func TestBufferedStreamIsJudged(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e-6,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", false)
	jobs := serveEvents(
		n,
		[]string{"hello", " guild", " streamed"},
		protocol.UsageReport{},
		"stop",
	)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if !row.Sharpened {
			t.Fatal(
				"the buffered stream was not judged — the window stamps staged arrivals",
			)
		}
		es := waitEntries(t, led, 1)
		if es[0].Voided {
			t.Fatal("the buffered stream's credit was voided — #336 posts it as earned")
		}
		if bal, err := led.Balance("op"); err != nil || bal <= 0 {
			t.Fatalf(
				"op earned %d (err %v), want the credit — judged, not denied",
				bal, err,
			)
		}
		ev := waitMemberEvent(t, led, "op", ledger.EventPlausibility)
		if ev.Detail == "" {
			t.Fatal("the buffered stream's flag wrote no detail")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestVerdictRecordedPerNodeAndCounted pins the verdict's
// bookkeeping under #336: it no longer voids, so it is not counted
// off the journal. It rides the member events — two too-fast jobs
// on the tight-band model flag op twice, one honest job on the
// loose-band model flags no one — and both operators are paid.
func TestVerdictRecordedPerNodeAndCounted(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	if err := idm.Bind("n_b", "op2"); err != nil {
		t.Fatalf("bind n_b: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			Bands:        map[string]float64{"m-q4": 1e-6, "m-5": 1e9},
		}
	})
	na := dialFakeNode(t, srv, "n_a")
	na.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	nb := dialFakeNode(t, srv, "n_b")
	nb.advertise(protocol.NodeStateActive, "m-5", 1)
	waitActive(t, h, "n_b")

	jobsA := serveEvents(
		na,
		[]string{"hello", " guild"},
		protocol.UsageReport{},
		"stop",
	)
	jobsB := serveEvents(
		nb,
		[]string{"one", " body"},
		protocol.UsageReport{},
		"stop",
	)
	for i := 0; i < 2; i++ {
		resp := postChat(t, srv, chatBody("m-q4", "hi", false))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d", i, resp.StatusCode)
		}
	}
	resp := postChat(t, srv, chatBody("m-5", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("honest request: status %d", resp.StatusCode)
	}
	<-jobsA
	<-jobsA
	<-jobsB

	// #336: the verdict no longer voids, so it is not counted off the
	// journal. It rides the member events: n_a's two too-fast jobs
	// flag op twice, n_b's honest job flags no one.
	waitEntries(t, led, 3)
	waitMemberEventCount(t, led, "op", ledger.EventPlausibility, 2)
	evsOp2, errOp2 := led.Events("op2")
	if errOp2 != nil {
		t.Fatalf("events for op2: %v", errOp2)
	}
	for _, e := range evsOp2 {
		if e.Kind == ledger.EventPlausibility {
			t.Fatal("op2's honest job wrote a plausibility event")
		}
	}
	if bal, err := led.Balance("op"); err != nil || bal <= 0 {
		t.Fatalf(
			"op earned %d (err %v), want the credit — flagged, not denied",
			bal,
			err,
		)
	}
	if bal, err := led.Balance("op2"); err != nil || bal <= 0 {
		t.Fatalf(
			"op2 earned %d (err %v), want the honest job's groats",
			bal,
			err,
		)
	}
}

// TestPacedStreamJudgedAtRealisticBand pins the integration the
// absurd bands cannot: a realistically paced stream, judged at a
// realistic band, through the real render path. Deltas arrive
// ~50ms apart — 16 bytes over three intervals is 4 tokens in
// ~150ms ≈ 27 tok/s — and the band sits ~2× above it: loose
// enough for scheduling jitter, tight enough that the absurd-band
// flag tests bracket the other side.
func TestPacedStreamJudgedAtRealisticBand(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	// ~27 tok/s paced; the band sits ~2× above it. The impossible
	// side is pinned by the absurd-band tests.
	band := 60.0
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  band,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				for _, text := range []string{"abcd", "efgh", "ijkl", "mnop"} {
					n.send(&protocol.StreamDelta{Job: job.Job, Text: text})
					time.Sleep(50 * time.Millisecond)
				}
				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	job := <-jobIDs
	row := waitMetered(t, led, job)
	if row.Sharpened {
		t.Fatalf(
			"a ~20 tok/s stream was flagged at a 60 tok/s band — the paced rate is " +
				"inside",
		)
	}
	es := waitEntries(t, led, 1)
	if es[0].Voided {
		t.Fatal("the paced stream's credit was voided")
	}
	if bal, err := led.Balance("op"); err != nil ||
		bal != groatsFor(row.Prompt+row.Output, 250) {
		t.Fatalf("op earned %d (err %v), want the paced job's groats", bal, err)
	}
}

// TestSelfDealtVerdictKeepsNetZero pins the self-dealt + sharpened
// case: the verdict lands on the row (sharpened, recorded per
// node), the entry posts as earned, #35's net-zero stands, and no
// plausibility event is written — a self-dealt job has no distinct
// node operator to notify (#336).
func TestSelfDealtVerdictKeepsNetZero(t *testing.T) {
	led := openTestLedger(t)
	// n_a belongs to dev, the requester: whatever it earns, it
	// earns from itself.
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "dev"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			BandDefault:  1e-6,
		}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	jobs := serveEvents(
		n,
		[]string{"hello", " guild"},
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
		if !row.Sharpened {
			t.Fatal(
				"the row does not carry the verdict — it is recorded per node whatever " +
					"the entry does",
			)
		}
		es := waitEntries(t, led, 1)
		if es[0].Voided {
			t.Fatal(
				"a self-dealt entry was voided — #336 posts the credit as earned",
			)
		}
		if bal, err := led.Balance("dev"); err != nil || bal != 0 {
			t.Fatalf(
				"dev balance %d (err %v), want 0 — #35's net-zero stands under the verdict",
				bal,
				err,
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
				"balances sum to %d, want 0 — no burn without an earner",
				sum,
			)
		}
		// #336: the self-deal is exempt from the flag — dev is both
		// requester and server, so there is no node operator to
		// notify. Poll briefly to confirm no event ever appears.
		deadline := time.Now().Add(250 * time.Millisecond)
		for time.Now().Before(deadline) {
			events, err := led.Events("dev")
			if err != nil {
				t.Fatalf("events for dev: %v", err)
			}
			for _, e := range events {
				if e.Kind == ledger.EventPlausibility {
					t.Fatal(
						"a self-dealt job wrote a plausibility event — " +
							"the exemption is broken",
					)
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestSlowClientDoesNotStretchTheWindow pins the round-1 fix's
// behavioral property: a client that reads slower than the node
// produces must not dilute the measurement. The node streams
// 200 KiB back-to-back; the client reads nothing for 2.5s. The
// sockets carry small buffers — the accepted connections get a
// small send buffer, the client dials with a small receive buffer —
// so the render goroutine's writes back-pressure deterministically,
// whatever the host's kernel autotuning would otherwise absorb:
// under the old client-paced stamping the write-completion window
// would stretch to the client's pause plus its slow drain
// (~4.5s, ~11k tok/s, well under the band) and a substituted node
// would pass; stamped at arrival, the window is the node's send
// span and the verdict fires.
func TestSlowClientDoesNotStretchTheWindow(t *testing.T) {
	led := openTestLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind("n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h := hub.New(hub.Config{Tokens: testTokens})
	r := relay.New(relay.Config{Hub: h, Ledger: led, Identity: idm,
		Billing: &relay.Billing{
			RateDefault:  250,
			FloorDefault: -100,
			MaxTokens:    12,
			// 50k tok/s: far above the ~20k a client-paced window
			// would read, far below the hundreds of thousands the
			// node's send span gives.
			BandDefault: 5e4,
		}})
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = tinySendListener{ln}
	srv.Start()
	t.Cleanup(srv.Close)

	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	text := strings.Repeat("a", 2048)
	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				jobIDs <- job.Job
				for i := 0; i < 100; i++ {
					n.send(&protocol.StreamDelta{Job: job.Job, Text: text})
				}
				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "stop"})
			}
		}
	}()

	// The client dials with a small receive buffer: the server's
	// writes wait on this client's reads.
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(
			ctx context.Context, network, addr string,
		) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if tc, ok := c.(*net.TCPConn); ok {
				tc.SetReadBuffer(tinyBuf)
			}
			return c, nil
		},
	}}
	body := chatBody("m-q4", "hi", true)
	resp, err := client.Post(srv.URL+"/v1/chat/completions",
		"application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// Read nothing for a while: the node has long finished sending;
	// the relay's writes wait on this client.
	time.Sleep(2500 * time.Millisecond)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}

	job := <-jobIDs
	row := waitMetered(t, led, job)
	if !row.Sharpened {
		t.Fatal(
			"a slow-reading client diluted the measurement — the window is the " +
				"node's, not the client's",
		)
	}
	es := waitEntries(t, led, 1)
	if es[0].Voided {
		t.Fatal("the slow client's job voided the credit — #336 posts it as earned")
	}
	if bal, err := led.Balance("op"); err != nil || bal <= 0 {
		t.Fatalf(
			"op earned %d (err %v), want the credit — the node produced faster than "+
				"the band allows, but #336 flags rather than denies",
			bal,
			err,
		)
	}
	ev := waitMemberEvent(t, led, "op", ledger.EventPlausibility)
	if ev.Detail == "" {
		t.Fatal("the too-fast node's flag wrote no detail")
	}
}

// tinyBuf is the deliberately small socket buffer that makes
// client-paced writes back-pressure deterministically.
const tinyBuf = 8 << 10

// tinySendListener hands every accepted connection a small send
// buffer — a slow client then stalls the server's writes on any
// kernel, instead of the kernel absorbing megabytes before the
// client's pace matters.
type tinySendListener struct{ net.Listener }

func (l tinySendListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetWriteBuffer(tinyBuf)
	}
	return c, nil
}
