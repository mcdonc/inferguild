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

// The e2e shape from the issue's acceptance: a real hub, a real
// relay, a real dialer, a real engine supervisor, a real jobs
// runner, and the real mock engine — every layer in the path, none
// faked. One server carries the guildhall's two surfaces; a second
// carries the engine. It lives under daemon/ because it composes
// both components' internals (daemon/internal/*, internal/relay),
// which only a node-rooted package may import — the same
// composition the umbrella's e2e harness lane will need later.

const (
	e2eNodeID   = "n_e2e"
	e2eToken    = "ntok_e2e_secret"
	e2eModel    = "mock-8b-q4"
	e2eIdentity = "mock-e2e b0"
)

// e2eStack is the whole spike in-process.
type e2eStack struct {
	hub     *hub.Hub
	srv     *httptest.Server // guildhall: /node + /v1/chat/completions
	engine  *mockengine.Engine
	engineS *httptest.Server
	capture *engineCapture
	cl      *catalogLoop // the trust boundary's fixture (#43)
	stop    func()       // stops dialer and supervisor
}

// engineCapture records the last engine request body — the fidelity
// probe for the whole relay path.
type engineCapture struct {
	body chan string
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
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(
			bytes.NewReader(b),
		) // put it back first — a full channel must not strand a consumed body
		c.body <- string(b)
		next.ServeHTTP(w, r)
	})
}

// startE2E wires the full stack and waits for the node to register
// as active — the supervisor's first probe and benchmark gate the
// advertisement (a node may not say active before it generated).
func startE2E(t *testing.T) *e2eStack {
	t.Helper()

	// The trust boundary in the loop (#43): the signed catalog the
	// hub publishes, the guild key's public half pinned in the
	// store, and every gate (advertisement, job resolution) reading
	// it — attach mode with the real machinery.
	cl := newCatalogLoop(t, e2eModel)

	h := hub.New(
		hub.Config{
			Tokens:  map[string]string{e2eNodeID: e2eToken},
			Catalog: cl.Hub,
		},
	)
	// The relay runs the attestation gate over the same Book of
	// Rates the hub publishes (#44): the node's advertised digests
	// route only where the signed catalog confirms them.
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

	// main's wiring shape (#21): the supervisor composes the
	// advertisement — its own facts plus the GPU probe over the
	// engine-reported device; the session stamps queue.depth per
	// frame. The resolver order is main's, unclosed over.
	sup := engine.New(engine.Config{
		Identity:       e2eIdentity,
		URL:            engineS.URL,
		Models:         []engine.ModelSpec{{ID: e2eModel}},
		GPUProbe:       gpu.OS,
		Verifier:       cl.Store, // no verified manifest, no advertisement (#43)
		HealthInterval: 10 * time.Millisecond,
		// one startup benchmark; the cadence is #16's own test's job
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
		Jobs:     runner.Run,
		// every catalog.update is signature-checked, then hashed (#43)
		Catalog:    cl.Store.SetCatalog,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
		Jitter:     identity(),
		Heartbeat:  25 * time.Millisecond,
		Log:        discardLogger(),
	})
	// §1.3's "and on change": supervisor flips become out-of-band
	// advertisements — the real wiring's shape.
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

// discardLogger keeps the e2e output clean; the components' logs are
// their own tests' concern.
func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// chatBodyE2E builds a client request body; extra appends more
// members (the fidelity fixture's unknown field).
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

// ssePayloads drains an SSE response into its data: payloads
// ([DONE] included).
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

// decodeChoice reads one chunk's first choice: role, content,
// finish reason.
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

// mockReply is the reply the client sees for n streamed tokens: the
// mock emits "mock" per chunk, and the relay concatenates deltas
// verbatim — no separators are invented on the way through.
func mockReply(n int) string {
	return strings.Repeat("mock", n)
}

// TestE2EStreamingThroughDaemon is the spike's first end-to-end
// request: a client POST streams a live node's answer — role chunk,
// content, finish, usage, [DONE] — and the request the engine saw
// still carries the client's unknown fields plus the resolved model.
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

	// The capture holds every chat POST — the supervisor's startup
	// benchmark among them — so scan for the job's request (the one
	// carrying the client's fields), not the first arrival.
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

// TestE2ENonStreaming pins the buffered path through the full stack.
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

// TestE2EClientDisconnectCancelsEngine pins §5 end to end: the client
// walks away mid-stream, the gateway sends job.cancel, the daemon
// aborts the engine request — and the mock engine counts the abort,
// the engine-side proof that the whole chain cancelled.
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
	s.stop() // the daemon dies mid-stream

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
	if len(frame.Tiers) != 1 || frame.Tiers[0] != "open" {
		t.Errorf("tiers = %v, want [open]", frame.Tiers)
	}

	// The depth rises with an in-flight job: a long streaming
	// request holds the queue open long enough to observe.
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

// stubCreds is a fixed identity for tests that need a non-nil
// dial.Credentials but no state dir. The real thing is the state
// dir's node.json (#250).
type stubCreds struct{ id, tok string }

func (s stubCreds) Current() (string, string, bool) { return s.id, s.tok, true }
func (s stubCreds) Save(string, string) error       { return nil }
func (s stubCreds) Clear() error                    { return nil }
