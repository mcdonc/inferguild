package relay_test

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// The relay's ledger and identity fault arms (#438): every path
// here crosses an injected fault — a refusing trigger, a dropped
// table, a corrupt row, a failing identity — and the contract under
// test is which way the fault lands: fail open for reads, loud logs
// for writes, and the client's answer never carries the fault.

// faultedLedger opens a store the test owns, plus a second
// connection for installing triggers and corrupt rows.
func faultedLedger(t *testing.T) (*ledger.Store, *sql.DB) {
	t.Helper()
	path := t.TempDir() + "/ledger.db"
	ctx := context.Background()
	s, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	db, err := sql.Open("sqlite", fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path))
	if err != nil {
		t.Fatalf("fault db open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return s, db
}

func exec(t *testing.T, db *sql.DB, ddl string) {
	t.Helper()
	if _, err := db.Exec(ddl); err != nil {
		t.Fatalf("install %q: %v", ddl, err)
	}
}

// failingIdentity answers every Lookup with a store fault.
type failingIdentity struct{ *identity.Map }

func (failingIdentity) Lookup(
	context.Context, string,
) (string, string, bool, error) {
	return "", "", false, errors.New("identity: store would not answer")
}

// serveOne wires one active node and returns its jobs channel.
func serveOne(
	t *testing.T,
	srv *httptest.Server, h *hub.Hub,
) chan *protocol.JobStart {
	t.Helper()
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	return serveEvents(n, []string{"hello"}, protocol.UsageReport{})
}

// serveFast wires a node whose stream spans a measurable window —
// the plausibility verdict needs at least two deltas apart in time.
func serveFast(
	t *testing.T,
	srv *httptest.Server, h *hub.Hub,
) chan *protocol.JobStart {
	t.Helper()
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	seen := make(chan *protocol.JobStart, 8)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			job, ok := m.(*protocol.JobStart)
			if !ok {
				continue
			}
			seen <- job
			for _, text := range []string{"a", "b", "c"} {
				n.send(&protocol.StreamDelta{Job: job.Job, Text: text})
				// The sleep paces the deltas: the stream arrives over
				// time, not in one burst.
				time.Sleep(10 * time.Millisecond)
			}
			n.send(&protocol.StreamDone{
				Job: job.Job, FinishReason: "stop",
			})
		}
	}()
	return seen
}

func TestFloorGateDrawCoalescesWithinTheCycle(t *testing.T) {
	ctx := context.Background()
	led, _ := faultedLedger(t)
	if err := led.SetDrawCap(ctx, "dev", 50,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: 0, MaxTokens: 500,
			DrawCycle: 24 * time.Hour, DrawCapDefault: 50,
		}
	})
	serveOne(t, srv, h)

	// First refusal records; the second within the cycle coalesces.
	for i := 0; i < 2; i++ {
		resp := postChat(t, srv, chatBody("m-q4", "hi", false))
		if resp.StatusCode != http.StatusPaymentRequired {
			t.Fatalf("request %d: status %d, want the below-floor refusal",
				i, resp.StatusCode)
		}
	}
}

func TestFloorGateDrawFaultRefusesTheGate(t *testing.T) {
	ctx := context.Background()
	led, db := faultedLedger(t)
	if err := led.SetDrawCap(ctx, "dev", 5000,
		"the assembly granted a draw cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	// The box has depth, but the draw's write refuses.
	if err := led.EnsureMember(ctx, "sponsor"); err != nil {
		t.Fatalf("ensure sponsor: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "sponsor", Credit: ledger.BoxMember, Groats: 10000,
		Kind: "gift",
	}); err != nil {
		t.Fatalf("fund the box: %v", err)
	}
	exec(t, db, `CREATE TRIGGER no_draw BEFORE INSERT ON journal
		WHEN NEW.kind = 'draw'
		BEGIN SELECT RAISE(ABORT, 'fault: no draw'); END`)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: 0, MaxTokens: 500,
			DrawCycle: 24 * time.Hour, DrawCapDefault: 5000,
		}
	})
	serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("status %d, want the refusal on a failed draw", resp.StatusCode)
	}
}

func TestBalanceReadFaultFailsOpen(t *testing.T) {
	led, db := faultedLedger(t)
	// Two rows whose sum overflows int64: the balance scan fails.
	for i := 0; i < 2; i++ {
		exec(t, db, fmt.Sprintf(`INSERT INTO journal
			(ts, debit, credit, groats, kind)
			VALUES ('2025-01-01T00:00:0%dZ', 'dev', 'op', 9.0e18, 'gift')`, i))
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: 0, MaxTokens: 500,
		}
	})
	jobs := serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — an unreadable balance fails open",
			resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestFloorReadFaultFallsBackToTheDefault(t *testing.T) {
	led, db := faultedLedger(t)
	exec(t, db, `INSERT INTO floors (member, groats)
		VALUES ('dev', -1.5)`)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: -100, MaxTokens: 500,
		}
	})
	jobs := serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — an unreadable floor uses the default",
			resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestIdentityLookupFaultsAreLoudNotFatal(t *testing.T) {
	led, _ := faultedLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = failingIdentity{identity.NewMap(testTokens)}
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: -100, MaxTokens: 500,
		}
	})
	jobs := serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the lookup fault is loud, not fatal",
			resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestSpendEntryFaultIsLoggedNotAbsorbed(t *testing.T) {
	led, db := faultedLedger(t)
	exec(t, db, `CREATE TRIGGER no_spend BEFORE INSERT ON journal
		WHEN NEW.kind = 'spend'
		BEGIN SELECT RAISE(ABORT, 'fault: no spend'); END`)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: -100, MaxTokens: 500,
		}
	})
	jobs := serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the spend fault never reaches the client",
			resp.StatusCode)
	}
	select {
	case job := <-jobs:
		waitMetered(t, led, job.Job)
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestSpendEnsureFaultIsLoggedNotAbsorbed(t *testing.T) {
	led, db := faultedLedger(t)
	exec(t, db, `CREATE TRIGGER no_member BEFORE INSERT ON members
		BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(context.Background(), "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: -100, MaxTokens: 12,
			BandDefault: 1e-6,
		}
	})
	jobs := serveFast(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the ensure fault never reaches the client",
			resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestPlausibilityEventFaultIsLoggedNotAbsorbed(t *testing.T) {
	led, db := faultedLedger(t)
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(context.Background(), "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	exec(t, db, `CREATE TRIGGER no_event BEFORE INSERT ON member_events
		BEGIN SELECT RAISE(ABORT, 'fault: no event'); END`)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: -100, MaxTokens: 12,
			BandDefault: 1e-6,
		}
	})
	jobs := serveFast(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the event fault never reaches the client",
			resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case job := <-jobs:
		waitMetered(t, led, job.Job)
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestFreeModelSkipsTheSpendEntry(t *testing.T) {
	led, _ := faultedLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
		cfg.Billing = &relay.Billing{
			RateDefault:  1,
			Rates:        map[string]int64{"m-q4": 0},
			FloorDefault: -100, MaxTokens: 500,
		}
	})
	jobs := serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	select {
	case job := <-jobs:
		waitMetered(t, led, job.Job)
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
	if es, _ := led.Entries(context.Background()); len(es) != 0 {
		t.Fatalf("a free model wrote %d entries, want none", len(es))
	}
}

func TestPlausibilityWithoutLedgerStaysSilent(t *testing.T) {
	idm := identity.NewMap(testTokens)
	if err := idm.Bind(context.Background(), "n_a", "op"); err != nil {
		t.Fatalf("bind n_a: %v", err)
	}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Identity = idm
		cfg.Billing = &relay.Billing{
			RateDefault: 1, FloorDefault: -100, MaxTokens: 12,
			BandDefault: 1e-6,
		}
	})
	jobs := serveFast(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — no ledger, no billing side effects",
			resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain SSE: %v", err)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestMeteredWriteFaultIsLoggedNotAbsorbed(t *testing.T) {
	led, db := faultedLedger(t)
	exec(t, db, `CREATE TRIGGER no_metered BEFORE INSERT ON metered_jobs
		BEGIN SELECT RAISE(ABORT, 'fault: no metered'); END`)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Ledger = led
	})
	jobs := serveOne(t, srv, h)

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 — the metering fault never reaches "+
			"the client", resp.StatusCode)
	}
	select {
	case <-jobs:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the job")
	}
}

func TestNewSurvivesAnUnreadableJobMax(t *testing.T) {
	ctx := context.Background()
	led, db := faultedLedger(t)
	if err := led.InsertMetered(ctx, ledger.Metered{
		Job: "j_7", Member: "dev", Node: "n_x", Model: "m-q4",
		Prompt: 10, Output: 2,
	}); err != nil {
		t.Fatalf("insert metered: %v", err)
	}
	exec(t, db, "PRAGMA foreign_keys=OFF; DROP TABLE metered_jobs")

	h := hub.New(hub.Config{Tokens: testTokens})
	r := relay.New(relay.Config{Hub: h, Ledger: led})
	if r == nil {
		t.Fatal("New returned nil on a seed fault")
	}
}

func TestChatRefusesNonPost(t *testing.T) {
	_, srv := startRelay(t, nil)
	resp, err := http.Get(srv.URL + "/v1/chat/completions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status %d, want 405", resp.StatusCode)
	}
}

func TestChatRefusesANonJsonBody(t *testing.T) {
	_, srv := startRelay(t, nil)
	resp := postChat(t, srv, "not json")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", resp.StatusCode)
	}
	// A body the model pre-parse accepts but the full request does
	// not: messages must be the request's own shape.
	resp = postChat(t, srv,
		`{"model":"m-q4","messages":"not-an-array"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("shaped body status %d, want 400", resp.StatusCode)
	}
}

func TestChatRefusesAnUnreadableBody(t *testing.T) {
	_, srv := startRelay(t, nil)
	conn, err := net.Dial("tcp",
		strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A declared length the body never reaches: the read fails
	// server-side.
	head := "POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: relay\r\nContent-Type: application/json\r\n" +
		"Content-Length: 100\r\n\r\n"
	if _, err := conn.Write([]byte(head + "short")); err != nil {
		t.Fatal(err)
	}
	// A half-close hands the server its EOF mid-body.
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err != nil {
			t.Fatal(err)
		}
	} else {
		conn.Close()
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", resp.StatusCode)
	}
}

func TestChatRefusesAnOversizedBody(t *testing.T) {
	_, srv := startRelay(t, nil)
	resp := postChat(t, srv, strings.Repeat("x", 600<<10))
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", resp.StatusCode)
	}
}

func TestAssuranceFloorCapsAtTheRelaysOwn(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.AssuranceFloor = protocol.AssuranceChallengeVerified
	})
	serveOne(t, srv, h)

	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/v1/chat/completions",
		strings.NewReader(chatBody("m-q4", "hi", false)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(relay.HeaderAssuranceMin, "declared")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// The ask cannot lower the moot's floor (#84), and the served
	// slot is declared: the gate's honest answer is the 404.
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf(
			"status %d, want 404 — the declared ask cannot lower the floor",
			resp.StatusCode,
		)
	}
}

func TestAStrayNodeFrameIsIgnored(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	// A frame the relay's node handler does not expect is a no-op.
	stray := &protocol.Welcome{Envelope: protocol.Envelope{
		V: protocol.Version, Type: protocol.TypeWelcome,
		MID: "fn_stray", TS: time.Now().UTC(),
	}}
	b, err := protocol.Marshal(stray)
	if err != nil {
		t.Fatalf("marshal stray: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := n.conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("write stray: %v", err)
	}
	n.send(&protocol.StreamDelta{Job: "j_none", Text: "x"})
	// Let the relay process the stray frame and the delta before the
	// close lands.
	time.Sleep(50 * time.Millisecond)
	n.close()
}

func TestAFloodedBufferKillsTheJob(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		// The timeout must outlast the cancel deadline at the end
		// of this test. Otherwise the timeout path can issue the
		// JobCancel this test waits for, and the test passes with
		// the overflow kill broken.
		cfg.JobTimeout = 60 * time.Second
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	cancelled := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			if ev, ok := m.(*protocol.JobStart); ok {
				// Far more bytes than any socket buffer holds,
				// with nobody draining the client side.
				chunk := strings.Repeat("x", 100<<10)
				for i := 0; i < 400; i++ {
					n.send(&protocol.StreamDelta{
						Job: ev.Job, Text: chunk})
				}
			}
			if ev, ok := m.(*protocol.JobCancel); ok {
				cancelled <- ev.Job
			}
		}
	}()

	// A raw client that sends the request and never reads: the
	// relay's writes block, the event buffer fills, and the job is
	// killed rather than the node's session stalled.
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body := chatBody("m-q4", "hi", true)
	head := "POST /v1/chat/completions HTTP/1.1\r\nHost: relay\r\n" +
		"Content-Type: application/json\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	if _, err := conn.Write([]byte(head + body)); err != nil {
		t.Fatal(err)
	}
	// The kill itself is deterministic: the event buffer fills on
	// bytes, not on the clock. The deadline is wide because the
	// race detector slows the flood about twentyfold — under a
	// second without -race, eight to ten with it — and a slow
	// runner still has to see the cancel inside the bound.
	select {
	case <-cancelled:
	case <-time.After(30 * time.Second):
		t.Fatal("the flooded job was never cancelled at the node")
	}
}

func TestThePinnedHomeThatRefusesLosesThePin(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	// One successful job pins the node as the member's home —
	// driven by hand, so no helper goroutine outlives it.
	first := make(chan *protocol.JobStart, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if ev, ok := m.(*protocol.JobStart); ok {
				first <- ev
				n.send(&protocol.StreamDelta{Job: ev.Job, Text: "hello"})
				n.send(&protocol.StreamDone{Job: ev.Job,
					FinishReason: "stop"})
				return
			}
		}
	}()
	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first status %d, want 200", resp.StatusCode)
	}
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		t.Fatal("the pinning job never ran")
	}

	// The home now refuses: the pin is forfeit and the scan answers.
	n2 := dialFakeNode(t, srv, "n_b")
	n2.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_b")
	served := make(chan *protocol.JobStart, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			if ev, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.JobReject{Job: ev.Job, Reason: "full"})
			}
		}
	}()
	go func() {
		for {
			m := n2.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			if ev, ok := m.(*protocol.JobStart); ok {
				served <- ev
				n2.send(&protocol.StreamDelta{Job: ev.Job, Text: "hi"})
				n2.send(&protocol.StreamDone{Job: ev.Job,
					FinishReason: "stop"})
			}
		}
	}()

	resp = postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second status %d, want 200 — the reroute after the "+
			"refusal lands on the other node", resp.StatusCode)
	}
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("the second node never took the rerouted job")
	}
}
