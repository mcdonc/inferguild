package main

// The misbehaving-engine angles of issue #369, pinned over the full
// wire: client → relay → hub → dialer → job runner → engine. The
// mock engine misbehaves in the shapes a member's engine can take —
// serves slow, hangs mid-stream, inflates its usage report, serves
// a model id the config does not name, emits garbage — and the
// meter's answer is read back from the ledger's metering rows and
// the journal's spend entry: the gateway bills what it delivered,
// the node's numbers stay audit data, and a job that never
// delivered bills nothing. Pause rides the same wire: a wedged
// engine must not hold the node in pause.
//
// The engine handler distinguishes the supervisor's self-benchmark
// (stream:false) from the job requests the runner sends (always
// stream:true), so the benchmark passes while the client-facing
// stream misbehaves — the shape a shallow health check waves
// through and the self-benchmark exists to catch.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/ctl"
	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/guild/internal/pause"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

type misbehavStack struct {
	h    *hub.Hub
	srv  *httptest.Server
	led  *ledger.Store
	auth *pause.Authority
	ctlP string
	log  *syncBuffer
}

// startMisbehavStack wires the full daemon-side stack against
// engineHandler. wantActive false skips the active wait (for the
// wrong-model shape, where the benchmark correctly keeps the node
// unhealthy).
func startMisbehavStack(
	t *testing.T,
	engineHandler http.Handler,
	wantActive bool,
) *misbehavStack {
	ctx := context.Background()
	t.Helper()

	cl := newCatalogLoop(t)
	logBuf := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logBuf, nil))

	h := hub.New(hub.Config{
		Tokens:  map[string]string{"n_mb": "ntok_mb"},
		Catalog: cl.Hub,
		Log:     log,
	})
	led, err := ledger.Open(ctx, t.TempDir()+"/ledger.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	// Fund the member so the preflight floor gate does not refuse
	// before dispatch — the harness is about the engine, not credits.
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	if err := led.EnsureMember(ctx, "sponsor"); err != nil {
		t.Fatal(err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "sponsor", Credit: "dev", Groats: 1_000_000, Kind: "gift",
	}); err != nil {
		t.Fatal(err)
	}
	r := relay.New(relay.Config{
		Hub:        h,
		Ledger:     led,
		Billing:    &relay.Billing{Catalog: cl.Rates},
		JobTimeout: 700 * time.Millisecond,
	})
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})

	engineSrv := httptest.NewServer(engineHandler)
	t.Cleanup(engineSrv.Close)

	auth := pause.New(log)
	sup := engine.New(engine.Config{
		Identity:       "mock-engine b0",
		URL:            engineSrv.URL,
		Models:         []engine.ModelSpec{{ID: "mock-8b-q4"}},
		GPUProbe:       gpu.OS,
		HealthInterval: 20 * time.Millisecond,
		BenchInterval:  20 * time.Millisecond,
		RequestTimeout: 2 * time.Second,
		BenchTimeout:   2 * time.Second,
		Verifier:       cl.Store,
		Log:            log,
	})
	runner := jobs.New(jobs.Config{Resolve: sup.EngineURL, Log: log})
	d := dial.New(dial.Config{
		URL:         srv.URL + "/node",
		Credentials: stubCreds{id: "n_mb", tok: "ntok_mb"},
		Daemon:      daemonReport("mock-engine b0"),
		Capacity:    sup.Capacity,
		Slots:       sup.Slots,
		Jobs:        runner.Run,
		Catalog:     cl.Store.SetCatalog,
		Paused:      auth.Paused,
		MinBackoff:  5 * time.Millisecond,
		MaxBackoff:  20 * time.Millisecond,
		Jitter:      func(d time.Duration) time.Duration { return d },
		Heartbeat:   25 * time.Millisecond,
		Log:         log,
	})
	wirePause(auth, d, sup, 100*time.Millisecond)

	dir := t.TempDir()
	ctlSrv := startControl(dir, auth, d, log)
	if ctlSrv == nil {
		t.Fatal("control socket did not start")
	}
	t.Cleanup(func() { _ = ctlSrv.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = d.Run(ctx) }()
	go func() { _ = sup.Run(ctx) }()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sup.Changes():
				d.Notify()
			case <-auth.Changes():
				d.Notify()
			}
		}
	}()

	if wantActive {
		testutil.Poll(t, "node active in the registry", 5*time.Second, func() bool {
			n, ok := h.Get("n_mb")
			return ok && n.Connected && n.State == protocol.NodeStateActive
		})
	}
	return &misbehavStack{
		h: h, srv: srv, led: led, auth: auth, ctlP: ctlSrv.Path(), log: logBuf,
	}
}

func chatPost(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(mbBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const mbBody = `{"model":"mock-8b-q4","stream":true,` +
	`"messages":[{"role":"user","content":"hello"}]}`

// findRow scans the relay's job-id space for the first metering row.
func findRow(t *testing.T, led *ledger.Store) (string, *ledger.Metered) {
	ctx := context.Background()
	t.Helper()
	for i := 1; i < 50; i++ {
		id := fmt.Sprintf("j_%d", i)
		row, err := led.Metered(ctx, id)
		if err == nil && row != nil {
			return id, row
		}
	}
	return "", nil
}

func waitForRow(t *testing.T, led *ledger.Store) (string, *ledger.Metered) {
	t.Helper()
	var id string
	var row *ledger.Metered
	testutil.Poll(t, "a journal row to appear", 3*time.Second,
		func() bool {
			id, row = findRow(t, led)
			return row != nil
		})
	return id, row
}

// waitForSpend polls the journal for the job's spend entry. The
// metering row is the audit foundation, but the bill is the journal:
// postSpend writes the spend entry after the row, and on an append
// failure it logs and continues, so a row can stand while the bill
// is wrong. The row alone would let these tests pass on a broken
// bill; the journal entry is the verdict.
func waitForSpend(t *testing.T, led *ledger.Store, job string) (int64, bool) {
	t.Helper()
	var kind string
	var groats int64
	found := false
	testutil.Poll(t, "the job's spend entry", 2*time.Second,
		func() bool {
			err := led.DB().QueryRow(
				`SELECT kind, groats FROM journal WHERE job = ?`, job,
			).Scan(&kind, &groats)
			found = err == nil
			return found
		})
	if !found {
		return 0, false
	}
	return groats, kind == "spend"
}

// healthyMock lazily builds a healthy mock engine for the
// benchmark's requests.
func healthyMock() *mockengine.Engine {
	e, _ := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
	})
	return e
}

// isStreamReq reports whether the request body carries stream:true —
// the runner's job requests always do; the benchmark never does.
func isStreamReq(r *http.Request) bool {
	b, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	r.Body = io.NopCloser(strings.NewReader(string(b)))
	var req struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(b, &req)
	return req.Stream
}

// TestMisbehavingHangMidStream pins the wedged engine's end to end:
// the client's stream dies on the relay's job timeout, the metering
// row bills the deltas that reached the client and nothing else, the
// hung stream carries no node report (there was none to carry), and
// the node survives the wedge — the next job runs.
func TestMisbehavingHangMidStream(t *testing.T) {
	var mu sync.Mutex
	n := 0
	mock := healthyMock()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isStreamReq(r) || r.URL.Path != "/v1/chat/completions" {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if !first {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// The sleep paces the chunks: a real engine streams in
		// pieces, not all at once.
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":" there"}}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Hang: never [DONE]. A real engine at least aborts when
		// its client goes away; this one does not, so bound it by
		// the request context to keep the test's cleanup unblocked.
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	})
	s := startMisbehavStack(t, handler, true)

	code, body := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code != http.StatusOK {
		t.Fatalf("status %d — the stream opened before the wedge", code)
	}
	if !strings.Contains(body, "timed out") {
		t.Errorf("the hang never surfaced as a timeout: %q", body)
	}

	id, row := waitForRow(t, s.led)
	if row == nil {
		t.Fatal("no metering row after the hang")
	}
	if row.Output <= 0 {
		t.Errorf("row %s billed no output for the delivered deltas", id)
	}
	if row.NodeOutput != nil {
		t.Errorf("a hung stream has no node report, got %v", *row.NodeOutput)
	}

	// The bill is the journal, not the row: the delivered deltas
	// must have a spend entry behind them.
	if groats, ok := waitForSpend(t, s.led, id); !ok || groats <= 0 {
		t.Errorf("job %s has no spend entry (groats %d, ok %v)", id, groats, ok)
	}

	// The node survived: a second job works.
	code2, body2 := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code2 != http.StatusOK || !strings.Contains(body2, "[DONE]") {
		t.Errorf("second job after the hang: %d %q", code2, body2)
	}
}

// TestMisbehavingLyingUsage pins the metering authority against an
// engine that inflates its own usage report: the row bills the
// gateway's count of what it delivered, and the node's numbers stay
// audit data beside them — never the balance.
func TestMisbehavingLyingUsage(t *testing.T) {
	var mu sync.Mutex
	served := 0
	mock := healthyMock()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isStreamReq(r) || r.URL.Path != "/v1/chat/completions" {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		mu.Lock()
		served++
		first := served == 1
		mu.Unlock()
		if !first {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":99999,"completion_tokens":888888}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	s := startMisbehavStack(t, handler, true)

	code, _ := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	id, row := waitForRow(t, s.led)
	if row == nil {
		t.Fatal("no metering row")
	}
	if row.Output > 10 {
		t.Errorf("the node's usage inflated the billed output: %d", row.Output)
	}
	if row.NodeOutput == nil || *row.NodeOutput != 888888 {
		t.Errorf("the node's report is not kept for audit: %v", row.NodeOutput)
	}
	if row.NodePrompt == nil || *row.NodePrompt != 99999 {
		t.Errorf("the node's prompt report is not kept for audit: %v", row.NodePrompt)
	}
	// The bill is the journal, not the row: the spend entry must
	// price the gateway's count, not the node's lie. The lie would
	// cost ~1878 groats at the harness's catalog price (1 in, 2 out
	// per 1k); the gateway's count costs single digits.
	groats, ok := waitForSpend(t, s.led, id)
	if !ok || groats <= 0 || groats > 10 {
		t.Errorf(
			"the spend entry does not price the gateway's count: "+
				"groats %d, ok %v", groats, ok)
	}
}

// TestMisbehavingWrongModelName pins the benchmark's catch on the
// engine that serves a model the config does not name: the node
// never goes active (the self-benchmark's 404 fails it), so the
// gateway has no route and the client is never answered with a
// clean completion — and no job is ever billed.
func TestMisbehavingWrongModelName(t *testing.T) {
	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "some-other-model", Parallel: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := startMisbehavStack(t, e.Handler(), false)

	// The cause must be pinned, not just the outcome: a node that
	// never went active would pass a bare "never active" check even
	// with the benchmark skipped entirely. Poll for the alarm's own
	// words — the self-benchmark's 404 on the config's model.
	testutil.Poll(t, "the self-benchmark's 404 alarm logged", 3*time.Second,
		func() bool {
			return strings.Contains(s.log.String(), "self-benchmark failed")
		})

	gotState := ""
	testutil.Poll(t, "the node to go unhealthy", 3*time.Second,
		func() bool {
			n, ok := s.h.Get("n_mb")
			if ok {
				gotState = n.State
				return n.State == protocol.NodeStateUnhealthy
			}
			return false
		})
	if gotState == protocol.NodeStateActive {
		t.Fatal("node went active against an engine that does not serve the model")
	}

	code, body := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code == http.StatusOK {
		t.Errorf(
			"the gateway routed a job to a node whose engine 404s "+
				"the model: %q", body)
	}
	if id, row := findRow(t, s.led); row != nil {
		t.Errorf("row %s billed for a job that never ran: %+v", id, row)
	}
}

// TestMisbehavingGarbageChunks pins the malformed SSE chunk's end:
// the job fails as stream.error with the delivered half billed, and
// the garbage after the failure never reaches the client as content.
func TestMisbehavingGarbageChunks(t *testing.T) {
	var mu sync.Mutex
	served := 0
	mock := healthyMock()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isStreamReq(r) || r.URL.Path != "/v1/chat/completions" {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		mu.Lock()
		served++
		first := served == 1
		mu.Unlock()
		if !first {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"good"}}]}`+"\n\n")
		fmt.Fprint(w, "data: {{{not json\n\n")
	})
	s := startMisbehavStack(t, handler, true)

	code, body := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code != http.StatusOK {
		t.Fatalf("status %d — the stream opened before the garbage", code)
	}
	if !strings.Contains(body, `"content":"good"`) {
		t.Errorf("the delivered half never reached the client: %q", body)
	}
	if !strings.Contains(body, "bad engine chunk") {
		t.Errorf("the garbage chunk never surfaced as an error: %q", body)
	}
	id, row := waitForRow(t, s.led)
	if row == nil {
		t.Fatal("no metering row")
	}
	if row.Output <= 0 || row.Output > 10 {
		t.Errorf("row %s billed %d output tokens for one small delta", id, row.Output)
	}
}

// TestMisbehavingSlowEngine pins the full-wire counterpart of the
// engine package's timeout split: an engine whose generations are
// slow — a cold engine — still goes active and serves, because the
// self-benchmark's timeout is the line and 300ms sits well inside
// it. Every benchmark generation is slow here, so there is no fast
// retry to rescue a too-tight timeout: drop BenchTimeout below the
// generation and the node never reaches active. The first client
// job, fast, is what the wire past the line serves.
func TestMisbehavingSlowEngine(t *testing.T) {
	mock := healthyMock()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		if !isStreamReq(r) {
			// A benchmark generation: slow, a cold engine,
			// inside the benchmark's timeout.
			time.Sleep(300 * time.Millisecond)
		}
		mock.Handler().ServeHTTP(w, r)
	})
	s := startMisbehavStack(t, handler, true)

	code, body := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code != http.StatusOK || !strings.Contains(body, "[DONE]") {
		t.Errorf("first job behind a slow engine: %d %q", code, body)
	}
}

// TestMisbehavingPauseDuringHang pins pause over a wedged engine:
// the registry flips paused while the job hangs, new work is refused
// with 503 rather than queued behind the wedge, the hung stream ends
// on the relay's timeout, and resume re-proves the node — the pause
// does not hold the node in pause when the engine will not finish.
func TestMisbehavingPauseDuringHang(t *testing.T) {
	var mu sync.Mutex
	n := 0
	mock := healthyMock()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isStreamReq(r) || r.URL.Path != "/v1/chat/completions" {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if !first {
			mock.Handler().ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	})
	s := startMisbehavStack(t, handler, true)

	resp, err := http.Post(s.srv.URL+"/v1/chat/completions",
		"application/json", strings.NewReader(mbBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	// Read one delta so the job is live on the hung engine.
	buf := make([]byte, 512)
	_, _ = resp.Body.Read(buf)

	if respR, err := ctl.Call(s.ctlP, "pause"); err != nil || !respR.OK {
		t.Fatalf("pause reply %+v, err %v", respR, err)
	}
	testutil.Poll(t, "node paused in the registry", 3*time.Second, func() bool {
		node, _ := s.h.Get("n_mb")
		return node.State == protocol.NodeStatePaused
	})
	// New work while paused: refused, not hung.
	refused, err := http.Post(s.srv.URL+"/v1/chat/completions",
		"application/json", strings.NewReader(mbBody))
	if err != nil {
		t.Fatalf("POST while paused: %v", err)
	}
	body, _ := io.ReadAll(io.LimitReader(refused.Body, 4096))
	refused.Body.Close()
	if refused.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status while paused = %d, want 503 (%s)",
			refused.StatusCode, strings.TrimSpace(string(body)))
	}
	// The hung job ends on the relay's timeout; the stream shows it.
	rest, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rest), "timed out") &&
		!strings.Contains(string(rest), "error") {
		t.Errorf("the hung stream never surfaced an error: %q", rest)
	}
	// Resume: the node re-proves and serves again.
	if respR, err := ctl.Call(s.ctlP, "resume"); err != nil || !respR.OK {
		t.Fatalf("resume reply %+v, err %v", respR, err)
	}
	testutil.Poll(t, "node active again after resume", 5*time.Second, func() bool {
		node, _ := s.h.Get("n_mb")
		return node.State == protocol.NodeStateActive
	})
	code, body2 := chatPost(t, s.srv.URL+"/v1/chat/completions")
	if code != http.StatusOK || !strings.Contains(body2, "[DONE]") {
		t.Errorf("job after pause-during-hang + resume: %d %q", code, body2)
	}
}
