package main_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/guild/internal/engine"
	"github.com/mcdonc/inferguild/guild/internal/gpu"
	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

const (
	e2eNodeID   = "n_e2e"
	e2eToken    = "ntok_e2e_secret"
	e2eModel    = "mock-8b-q4"
	e2eIdentity = "mock-e2e b0"
)

type e2eStack struct {
	hub     *hub.Hub
	srv     *httptest.Server
	engine  *mockengine.Engine
	engineS *httptest.Server
	capture *engineCapture
	cl      *catalogLoop
	stop    func()
}

type engineCapture struct {
	body chan string
	// refuseChat answers every chat completion with the engine's
	// own 429 (#379's e2e pin): the engine is full of the member's
	// local traffic, which the admission gate does not count, so a
	// guild job lands on a full engine. Probes (/health, /slots)
	// pass through — the engine is healthy, just busy.
	refuseChat atomic.Bool
	// refused counts the chat requests the engine answered 429 —
	// the e2e pin's proof the engine-429 path ran, distinguishing
	// it from the gate's or the router's own overloaded answers.
	refused atomic.Int64
	// The burst test's gauge (#381): chat requests in flight at the
	// engine, and the busiest instant ever seen. The capacity gate
	// is the thing under test — the engine must never hold more
	// concurrent jobs than its /slots answer (one endpoint here; a
	// multi-endpoint node pools per endpoint, #403).
	inflight atomic.Int64
	maxSeen  atomic.Int64
}

func (c *engineCapture) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only chat requests are recorded: the supervisor probes
		// /health and /slots every few milliseconds, and a bounded
		// channel fed by those would wedge the engine.
		if r.URL.Path != "/v1/chat/completions" {
			next.ServeHTTP(w, r)
			return
		}
		if c.refuseChat.Load() {
			c.refused.Add(1)
			http.Error(w, "all slots busy", http.StatusTooManyRequests)
			return
		}
		n := c.inflight.Add(1)
		for {
			m := c.maxSeen.Load()
			if n <= m || c.maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		defer c.inflight.Add(-1)
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(
			bytes.NewReader(b),
		)
		c.body <- string(b)
		next.ServeHTTP(w, r)
	})
}

// maxConcurrent reports the busiest instant the engine saw.
func (c *engineCapture) maxConcurrent() int64 { return c.maxSeen.Load() }

func startE2E(t *testing.T) *e2eStack {
	t.Helper()

	cl := newCatalogLoop(t, e2eModel)

	h := hub.New(
		hub.Config{
			Tokens:  map[string]string{e2eNodeID: e2eToken},
			Catalog: cl.Hub,
		},
	)

	r := relay.New(
		relay.Config{Hub: h, Billing: &relay.Billing{Catalog: cl.Rates}},
	)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	srv := httptest.NewServer(mux)

	eng, err := mockengine.New(mockengine.Config{
		Models:     []mockengine.Model{{ID: e2eModel, Parallel: 2}},
		TokenDelay: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("mockengine: %v", err)
	}
	capture := &engineCapture{body: make(chan string, 8)}
	engineS := httptest.NewServer(capture.wrap(eng.Handler()))

	sup := engine.New(engine.Config{
		Identity:       e2eIdentity,
		URL:            engineS.URL,
		Models:         []engine.ModelSpec{{ID: e2eModel}},
		GPUProbe:       gpu.OS,
		Verifier:       cl.Store,
		HealthInterval: 10 * time.Millisecond,

		BenchInterval: time.Hour,
		Log:           discardLogger(),
	})
	runner := jobs.New(
		jobs.Config{Resolve: sup.EngineURL, Log: discardLogger()},
	)
	d := dial.New(dial.Config{
		URL:         srv.URL + "/node",
		Credentials: stubCreds{id: e2eNodeID, tok: e2eToken},
		Daemon: protocol.DaemonReport{
			Name:    "daemon",
			Version: "e2e",
			Engine:  e2eIdentity,
			OS:      "linux",
		},
		Capacity: sup.Capacity,
		// #381: the admission gate. The mock's /slots answers two —
		// the e2e engine's real capacity — so a burst beyond two
		// meets the gate, not the engine.
		Slots: sup.Slots,
		Jobs:  runner.Run,

		Catalog:    cl.Store.SetCatalog,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
		Jitter:     identity(),
		Heartbeat:  25 * time.Millisecond,
		Log:        discardLogger(),
	})

	go func() {
		for range sup.Changes() {
			d.Notify()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	engDone := make(chan error, 1)
	go func() { dialDone <- d.Run(ctx) }()
	go func() { engDone <- sup.Run(ctx) }()

	// stop is idempotent: the test body may stop the stack (node
	// death) and t.Cleanup stops it again — only the first call
	// waits on the single returns.
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			for _, ch := range []<-chan error{dialDone, engDone} {
				select {
				case <-ch:
				case <-time.After(2 * time.Second):
					t.Errorf("component did not stop")
				}
			}
		})
	}
	s := &e2eStack{
		hub: h, srv: srv, engine: eng, engineS: engineS, capture: capture,
		cl:   cl,
		stop: stop,
	}
	t.Cleanup(s.stop)
	t.Cleanup(srv.Close)
	t.Cleanup(engineS.Close)

	waitActive(t, h, e2eNodeID)
	return s
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func chatBodyE2E(model, content string, stream bool, extra ...string) string {
	s := fmt.Sprintf(
		`{"model":%q,"messages":[{"role":"user","content":%q}]`,
		model,
		content,
	)
	if stream {
		s += `,"stream":true`
	}
	for _, e := range extra {
		s += "," + e
	}
	return s + "}"
}

func ssePayloads(t *testing.T, resp *http.Response) []string {
	t.Helper()
	var out []string
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		out = append(out, strings.TrimPrefix(line, "data: "))
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	return out
}

func decodeChoice(t *testing.T, payload string) (string, string, string) {
	t.Helper()
	var c struct {
		Choices []struct {
			Delta struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(payload), &c); err != nil {
		t.Fatalf("bad chunk %q: %v", payload, err)
	}
	if len(c.Choices) == 0 {
		return "", "", ""
	}
	finish := ""
	if c.Choices[0].FinishReason != nil {
		finish = *c.Choices[0].FinishReason
	}
	return c.Choices[0].Delta.Role, c.Choices[0].Delta.Content, finish
}

// waitActive polls the registry until the node is registered and
// advertising — the relay routes from that snapshot.
func waitActive(t *testing.T, h *hub.Hub, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(nodeID); ok && n.Connected &&
			n.State == protocol.NodeStateActive {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s never became active in the registry", nodeID)
}

// identity is the deterministic jitter for the e2e dialer.
func identity() func(time.Duration) time.Duration {
	return func(d time.Duration) time.Duration { return d }
}

func mockReply(n int) string {
	return strings.Repeat("mock", n)
}

func TestE2EStreamingThroughDaemon(t *testing.T) {
	s := startE2E(t)

	resp, err := http.Post(
		s.srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			chatBodyE2E(e2eModel, "hello guild", true, `"x_guild":"fidelity"`),
		),
	)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}

	payloads := ssePayloads(t, resp)
	if len(payloads) < 4 {
		t.Fatalf(
			"want role+content+finish+usage+[DONE], got %d payloads",
			len(payloads),
		)
	}
	if payloads[len(payloads)-1] != "[DONE]" {
		t.Fatalf("last payload %q", payloads[len(payloads)-1])
	}
	var text strings.Builder
	var finish string
	for _, p := range payloads {
		if p == "[DONE]" {
			continue
		}
		_, c, f := decodeChoice(t, p)
		text.WriteString(c)
		if f != "" {
			finish = f
		}
	}
	if got, want := text.String(), mockReply(16); got != want {
		t.Fatalf("reply %q, want %q", got, want)
	}
	if finish != "stop" {
		t.Fatalf("finish %q", finish)
	}

	deadline := time.After(2 * time.Second)
	for {
		found := false
		scan := len(s.capture.body)
		for i := 0; i < scan; i++ {
			body := <-s.capture.body
			hasAll := true
			for _, want := range []string{
				`"x_guild":"fidelity"`,
				`"model":"mock-8b-q4"`,
				`"stream":true`,
			} {
				if !strings.Contains(body, want) {
					hasAll = false
					break
				}
			}
			if hasAll {
				found = true
			}
		}
		if found {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the job's request never reached the engine")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestE2ENonStreaming(t *testing.T) {
	s := startE2E(t)

	resp, err := http.Post(s.srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(chatBodyE2E(e2eModel, "hi", false)))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Choices) != 1 {
		t.Fatalf("choices: %d", len(body.Choices))
	}
	if body.Choices[0].Message.Content != mockReply(16) ||
		body.Choices[0].FinishReason != "stop" {
		t.Fatalf("choice %+v", body.Choices[0])
	}
	if body.Usage.CompletionTokens != 16 {
		t.Fatalf("usage %+v", body.Usage)
	}
}

func TestE2EClientDisconnectCancelsEngine(t *testing.T) {
	s := startE2E(t)

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		s.srv.URL+"/v1/chat/completions",
		strings.NewReader(
			chatBodyE2E(e2eModel, "one two three four five six seven", true),
		),
	)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatalf("no first SSE line")
	}
	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.engine.Stats().Canceled == 1 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("engine cancellation not observed: %+v", s.engine.Stats())
}

// TestE2ENodeDeathFailsClient pins §1.4 end to end: the node's
// connection dies mid-stream → the client's stream terminates with
// an error event, not a hang, and never a [DONE].
func TestE2ENodeDeathFailsClient(t *testing.T) {
	s := startE2E(t)

	resp, err := http.Post(
		s.srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			chatBodyE2E(e2eModel, "one two three four five six seven", true),
		),
	)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatalf("no first SSE line")
	}
	s.stop()

	payloads := ssePayloads(t, resp)
	joined := strings.Join(payloads, "\n")
	if !strings.Contains(joined, `"error"`) {
		t.Fatalf("no error event after node death: %v", payloads)
	}
	if strings.Contains(joined, "[DONE]") {
		t.Fatalf("[DONE] after node death: %v", payloads)
	}
}

// TestE2ECapacityIsTheRealAdvertisement pins #21's acceptance: the
// registry's stored frame is assembled from real state — the mock's
// reported device as the GPU label, the loaded model with its
// slots, a measured bench entry, the queue depth at zero — and the
// depth rises to one with an in-flight job and back to zero when it
// finishes. The whole wiring is main's: supervisor, gpu.OS probe,
// runner counter, dialer, real hub.
func TestE2ECapacityIsTheRealAdvertisement(t *testing.T) {
	s := startE2E(t)

	// The stored frame at rest. The first frame can take seconds on a
	// dev box — gpu.OS's one-time label measurement (system_profiler
	// on a mac) — so the bound is generous; CI's Linux probes are
	// instant.
	var frame *protocol.Capacity
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := s.hub.Get(e2eNodeID); ok && n.Capacity != nil {
			frame = n.Capacity
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if frame == nil {
		t.Fatal("the registry never stored a capacity frame")
	}
	// The mock engine reports a cpu device in /health; the probe
	// prefers it — and, the engine having claimed its hardware, the
	// OS's VRAM is not sent: the numbers describe silicon the engine
	// did not claim. Deterministic on every host, GPU-bearing or not.
	if frame.GPU.Name != "cpu" || frame.GPU.Backend != "cpu" {
		t.Errorf("gpu = %+v, want the mock's reported cpu device", frame.GPU)
	}
	if frame.GPU.VRAMTotalMB != 0 || frame.GPU.VRAMFreeMB != 0 {
		t.Errorf(
			"gpu vram = %d/%d, want 0/0 — the engine claimed its hardware",
			frame.GPU.VRAMTotalMB,
			frame.GPU.VRAMFreeMB,
		)
	}
	mm := frame.GPU.EffectiveMemoryModel()
	if mm != protocol.MemoryModelDiscrete && mm != protocol.MemoryModelUnified {
		t.Errorf("memory model = %q, not one of §3's", mm)
	}
	if rate := frame.Bench[e2eModel+"_tok_s"]; rate <= 0 {
		t.Errorf(
			"bench[%s_tok_s] = %v, want the measured startup rate",
			e2eModel,
			rate,
		)
	}
	if len(frame.Models) != 1 || frame.Models[0].ID != e2eModel ||
		frame.Models[0].SlotsFree != 2 {
		t.Errorf(
			"models = %+v, want %s with 2 free slots",
			frame.Models,
			e2eModel,
		)
	}
	if frame.Models[0].Digest != s.cl.Digest {
		t.Errorf(
			"digest = %q, want the manifest's %q — the ad carries the verified "+
				"artifact's identity (#43)",
			frame.Models[0].Digest,
			s.cl.Digest,
		)
	}
	if frame.Queue.Depth != 0 {
		t.Errorf("queue depth = %d, want 0 at rest", frame.Queue.Depth)
	}

	streamed := make(chan error, 1)
	go func() {
		resp, err := http.Post(
			s.srv.URL+"/v1/chat/completions",
			"application/json",
			strings.NewReader(
				chatBodyE2E(e2eModel, "hello queue", true, `"max_tokens":200`),
			),
		)
		if err != nil {
			streamed <- err
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		streamed <- nil
	}()
	waitQueueDepth(t, s.hub, 1)
	if err := <-streamed; err != nil {
		t.Fatalf("streaming request: %v", err)
	}
	waitQueueDepth(t, s.hub, 0)
}

// waitQueueDepth polls the registry until the node's advertisement
// reports the wanted queue depth — the poke and the 25ms heartbeat
// both land it within the bound.
func waitQueueDepth(t *testing.T, h *hub.Hub, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(e2eNodeID); ok && n.Capacity != nil &&
			n.Capacity.Queue.Depth == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	n, _ := h.Get(e2eNodeID)
	t.Fatalf("queue depth never reached %d (last frame: %+v)", want, n.Capacity)
}

type stubCreds struct{ id, tok string }

func (s stubCreds) Current() (string, string, bool) { return s.id, s.tok, true }
func (s stubCreds) Save(string, string) error       { return nil }
func (s stubCreds) Clear() error                    { return nil }

// TestE2ECapacityGateCapsEngineConcurrency pins #381 end to end: a
// burst beyond the node's advertised slots is refused at the daemon
// (§7's overloaded reject) instead of fired at the engine, so the
// engine never holds more concurrent jobs than the /slots answer it
// gives — the mock says two, five arrive, the engine runs at most
// two. What the refused requests' clients see is the hall's answer
// with no other node to reroute to (#380 owns that half); this test
// pins the engine-side invariant the gate exists for.
func TestE2ECapacityGateCapsEngineConcurrency(t *testing.T) {
	s := startE2E(t)

	const burst = 5 // the gate is 2: the mock's /slots answer
	results := make(chan int, burst)
	for i := 0; i < burst; i++ {
		go func() {
			resp, err := http.Post(
				s.srv.URL+"/v1/chat/completions",
				"application/json",
				strings.NewReader(
					chatBodyE2E(e2eModel, "hello guild", false),
				),
			)
			if err != nil {
				results <- 0
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			results <- resp.StatusCode
		}()
	}

	served := 0
	for i := 0; i < burst; i++ {
		if code := <-results; code == http.StatusOK {
			served++
		}
	}
	if served < 2 {
		t.Fatalf(
			"only %d of %d requests served — the gate under-admits",
			served,
			burst,
		)
	}
	if max := s.capture.maxConcurrent(); max > 2 {
		t.Fatalf(
			"the engine held %d concurrent jobs, want at most 2 — the burst "+
				"must meet the gate, not the engine",
			max,
		)
	}
}

// TestE2EEngine429AnswersOverloaded pins #379 end to end. The
// engine answers 429 — its own admission refusal, the member's
// local traffic filling the slots the daemon's gate does not
// count — and the client must see the retryable 503 "overloaded",
// never the 502 engine_error the runner's old stream.error mapping
// produced. One node serves the model, so the single reroute has
// nowhere to go and the hall's answer is terminal.
func TestE2EEngine429AnswersOverloaded(t *testing.T) {
	s := startE2E(t)
	s.capture.refuseChat.Store(true)

	resp, err := http.Post(
		s.srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(chatBodyE2E(e2eModel, "hello guild", false)),
	)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	// The engine's 429 must have been the reject's producer — the
	// only other source of a 503 "overloaded" here is the router,
	// and this count separates them.
	if n := s.capture.refused.Load(); n == 0 {
		t.Fatal(
			"the engine never answered 429 — the 503 came from the guild, " +
				"not the path under test",
		)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf(
			"status %d, want 503 — the engine's 429 became a client "+
				"error: %s",
			resp.StatusCode,
			body,
		)
	}
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if e.Error.Code != protocol.CodeOverloaded {
		t.Fatalf("code %q, want overloaded", e.Error.Code)
	}
}
