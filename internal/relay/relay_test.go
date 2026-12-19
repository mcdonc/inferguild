package relay_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// Test node identities: two, because reroute needs a second node.
var testTokens = map[string]string{
	"n_a": "ntok_a_secret",
	"n_b": "ntok_b_secret",
}

// startRelay mounts a real hub and a real relay on one server — the
// guildhall shape: /node for the beadle, /v1/chat/completions for
// the client, /v1/models for the picker (#45).
func startRelay(t *testing.T, mutate func(*relay.Config)) (*hub.Hub, *httptest.Server) {
	t.Helper()
	h := hub.New(hub.Config{Tokens: testTokens})
	cfg := relay.Config{Hub: h}
	if mutate != nil {
		mutate(&cfg)
	}
	r := relay.New(cfg)
	mux := http.NewServeMux()
	mux.Handle("/node", h.Handler())
	mux.Handle("/v1/chat/completions", r.Handler())
	mux.Handle("/v1/models", r.ModelsHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return h, srv
}

// fakeNode is a scripted beadle: it dials, handshakes, advertises,
// and hands the test whatever the gateway sends (job.start,
// job.cancel) through a pump — coder/websocket closes a connection
// whose Read context was cancelled, so per-read timeouts cannot back
// the scripts.
type fakeNode struct {
	t      *testing.T
	nodeID string
	conn   *websocket.Conn
	frames chan protocol.Message
	gone   chan struct{}
	seq    atomic.Int64
}

// dialFakeNode connects and completes §1's handshake. engine is the
// daemon.engine identity hello reports (default "mock" — no build
// token, build 0); the build-floor tests pass "llama.cpp b1337"
// shapes.
func dialFakeNode(t *testing.T, srv *httptest.Server, nodeID string, engine ...string) *fakeNode {
	t.Helper()
	eng := "mock"
	if len(engine) > 0 {
		eng = engine[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err != nil {
		t.Fatalf("node dial: %v", err)
	}
	n := &fakeNode{t: t, nodeID: nodeID, conn: conn,
		frames: make(chan protocol.Message, 64), gone: make(chan struct{})}
	go n.pump()
	n.send(&protocol.Hello{
		Envelope: protocol.Envelope{V: protocol.Version, Type: protocol.TypeHello,
			MID: "n_1", TS: time.Now().UTC()},
		NodeID: nodeID, Token: testTokens[nodeID],
		Daemon: protocol.DaemonReport{Name: "beadle", Version: "test", Engine: eng, OS: "linux"},
	})
	welcome := n.recv(2 * time.Second)
	if _, ok := welcome.(*protocol.Welcome); !ok {
		t.Fatalf("want welcome, got %T", welcome)
	}
	t.Cleanup(n.close)
	return n
}

// pump drains the connection into frames.
func (n *fakeNode) pump() {
	defer close(n.gone)
	for {
		typ, b, err := n.conn.Read(context.Background())
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			return
		}
		msg, err := protocol.Decode(b)
		if err != nil {
			return
		}
		n.frames <- msg
	}
}

// advertise sends one capacity frame: state, one model, its slots.
func (n *fakeNode) advertise(state, model string, slots int) {
	n.advertiseSlots(state, []protocol.ModelSlot{{ID: model, SlotsFree: slots}})
}

// advertiseDigest sends one capacity frame whose slot carries a
// manifest digest — the shape a #43 beadle sends and the digest
// gate reads.
func (n *fakeNode) advertiseDigest(state, model string, slots int, digest string) {
	n.advertiseSlots(state, []protocol.ModelSlot{{ID: model, SlotsFree: slots, Digest: digest}})
}

// advertiseEngine sends one capacity frame carrying the engine
// identity (#83) — the mode the build-floor gate scopes by. The slot
// claims hash-verified explicitly: an attached frame must state its
// rung (the hub refuses absent on attached, #84's arrival check),
// and a stated hash rung with a digest is the shape either mode's
// honest beadle sends.
func (n *fakeNode) advertiseEngine(state, model string, slots int, digest string, engine protocol.EngineReport) {
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "n_c", TS: time.Now().UTC()},
		State:  state,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Engine: engine,
		Models: []protocol.ModelSlot{{ID: model, SlotsFree: slots, Digest: digest, Assurance: protocol.AssuranceHashVerified}},
		Queue:  protocol.QueueReport{},
		Tiers:  []string{"open"},
	})
}

// advertiseSlots sends one capacity frame with a full slot list —
// the multi-model shape the digest gate's tests need (one slot the
// catalog attests, one it refuses).
func (n *fakeNode) advertiseSlots(state string, slots []protocol.ModelSlot) {
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "n_c", TS: time.Now().UTC()},
		State:  state,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Models: slots,
		Queue:  protocol.QueueReport{},
		Tiers:  []string{"open"},
	})
}

// send writes one frame, stamping the envelope on stream.* and
// job.reject frames the script built bare (the real beadle's session
// does this — protocol.Marshal refuses an unstamped frame).
func (n *fakeNode) send(m protocol.Message) {
	m = n.stamp(m)
	b, err := protocol.Marshal(m)
	if err != nil {
		n.t.Fatalf("marshal %T: %v", m, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := n.conn.Write(ctx, websocket.MessageText, b); err != nil {
		n.t.Logf("node %s write: %v", n.nodeID, err)
	}
}

// stamp fills a bare job frame's envelope.
func (n *fakeNode) stamp(m protocol.Message) protocol.Message {
	env := protocol.Envelope{
		V:   protocol.Version,
		MID: fmt.Sprintf("fn_%s_%d", n.nodeID, n.seq.Add(1)),
		TS:  time.Now().UTC(),
	}
	switch v := m.(type) {
	case *protocol.StreamDelta:
		env.Type = protocol.TypeStreamDelta
		v.Envelope = env
	case *protocol.StreamDone:
		env.Type = protocol.TypeStreamDone
		v.Envelope = env
	case *protocol.StreamError:
		env.Type = protocol.TypeStreamError
		v.Envelope = env
	case *protocol.JobReject:
		env.Type = protocol.TypeJobReject
		v.Envelope = env
	}
	return m
}

// recv returns the next frame from the gateway.
func (n *fakeNode) recv(d time.Duration) protocol.Message {
	n.t.Helper()
	select {
	case m := <-n.frames:
		return m
	case <-time.After(d):
		n.t.Fatalf("node %s: no frame within %v", n.nodeID, d)
		return nil
	}
}

// recvMaybe returns the next frame or nil on timeout.
func (n *fakeNode) recvMaybe(d time.Duration) protocol.Message {
	select {
	case m := <-n.frames:
		return m
	case <-time.After(d):
		return nil
	}
}

// close tears the node down.
func (n *fakeNode) close() {
	n.conn.CloseNow()
}

// waitActive polls the registry until the node is registered and
// advertising — the relay routes from that snapshot.
func waitActive(t *testing.T, h *hub.Hub, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(nodeID); ok && n.Connected && n.State == protocol.NodeStateActive {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s never became active in the registry", nodeID)
}

// postChat sends one client request.
func postChat(t *testing.T, srv *httptest.Server, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// chatBody builds a client request body; extra appends more members
// (unknown fields, the fidelity fixtures).
func chatBody(model, content string, stream bool, extra ...string) string {
	s := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]`, model, content)
	if stream {
		s += `,"stream":true`
	}
	for _, e := range extra {
		s += "," + e
	}
	return s + "}"
}

// ssePayloads drains an SSE response into its data: payloads
// ([DONE] included, as the empty string is not a payload).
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

// decodeChoice reads one chunk's first choice.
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

// serveEvents runs the node's whole job loop: answer every job.start
// with the given deltas and a done carrying the given usage. Returns
// the received job.start frames (in order) through a channel.
func serveEvents(n *fakeNode, texts []string, usage protocol.UsageReport, finish string) chan *protocol.JobStart {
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
			for _, text := range texts {
				n.send(&protocol.StreamDelta{Job: job.Job, Text: text})
			}
			n.send(&protocol.StreamDone{Job: job.Job, FinishReason: finish, UsageReport: usage})
		}
	}()
	return seen
}

// TestStreamingHappyPath pins the whole streaming contract over a
// real hub and relay: the response is SSE — role chunk, content
// chunks that concatenate to the node's text, a finish chunk, a
// usage chunk, [DONE] — and the dispatch reached the node as a
// job.start whose request round-trips the client's unknown fields.
func TestStreamingHappyPath(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	jobs := serveEvents(n, []string{"hello ", "guild"}, protocol.UsageReport{PromptTokens: 4, OutputTokens: 2}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", true, `"x_guild":"keep-me"`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	payloads := ssePayloads(t, resp)
	if len(payloads) < 4 {
		t.Fatalf("want role+content+finish+usage+[DONE], got %d payloads", len(payloads))
	}
	last := payloads[len(payloads)-1]
	if last != "[DONE]" {
		t.Fatalf("last payload %q, want [DONE]", last)
	}

	var text strings.Builder
	var role, finish string
	var usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	}
	for _, p := range payloads[:len(payloads)-1] {
		r, c, f := decodeChoice(t, p)
		role, finish = pickNonEmpty(role, r), pickNonEmpty(finish, f)
		text.WriteString(c)
		var u struct {
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(p), &u); err == nil && u.Usage != nil {
			usage = u.Usage
		}
	}
	if role != "assistant" || text.String() != "hello guild" || finish != "stop" {
		t.Fatalf("role=%q text=%q finish=%q", role, text.String(), finish)
	}
	// #33: the numbers are the gateway's own count — the request it
	// parsed, the deltas it delivered. The node's 4/2 report is
	// ignored here; it rides the log line and the metering row.
	wantPrompt, wantOutput := wantCounts(t,
		chatBody("m-q4", "hi", true, `"x_guild":"keep-me"`), "hello ", "guild")
	if usage == nil || usage.PromptTokens != int(wantPrompt) || usage.CompletionTokens != int(wantOutput) {
		t.Fatalf("usage %+v, want the gateway's %d/%d", usage, wantPrompt, wantOutput)
	}

	select {
	case job := <-jobs:
		if job.Model != "m-q4" || job.Tier != "open" {
			t.Fatalf("job.start model=%q tier=%q", job.Model, job.Tier)
		}
		b, err := json.Marshal(job.Request)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		if !strings.Contains(string(b), `"x_guild":"keep-me"`) {
			t.Fatalf("unknown client field lost on dispatch: %s", b)
		}
		if job.Request.Stream == nil || !*job.Request.Stream {
			t.Fatalf("stream flag lost in dispatch")
		}
	default:
		t.Fatal("node never saw the job.start")
	}
}

// pickNonEmpty returns the first non-empty of a, b.
func pickNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// TestNonStreamingHappyPath pins the buffered path: stream:false
// returns one chat.completion JSON body with message and usage.
func TestNonStreamingHappyPath(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	serveEvents(n, []string{"one ", "body"}, protocol.UsageReport{PromptTokens: 1, OutputTokens: 2}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	if body.Object != "chat.completion" || len(body.Choices) != 1 {
		t.Fatalf("shape: %+v", body)
	}
	if body.Choices[0].Message.Content != "one body" || body.Choices[0].FinishReason != "stop" {
		t.Fatalf("choice: %+v", body.Choices[0])
	}
	// #33: the gateway's own count, not the node's 1/2 report.
	wantPrompt, wantOutput := wantCounts(t, chatBody("m-q4", "hi", false), "one ", "body")
	if body.Usage.PromptTokens != int(wantPrompt) || body.Usage.TotalTokens != int(wantPrompt+wantOutput) {
		t.Fatalf("usage: %+v, want the gateway's %d/%d", body.Usage, wantPrompt, wantOutput)
	}
}

// TestRejectReroutesOnce pins §5's reroute: a rejecting node hands
// the job to the next node — a fresh job id, the same request — and
// the client never knows.
func TestRejectReroutesOnce(t *testing.T) {
	h, srv := startRelay(t, nil)
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_b")

	go func() {
		for {
			m := nA.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				nA.send(&protocol.JobReject{Job: job.Job, Reason: "overloaded"})
			}
		}
	}()
	serveEvents(nB, []string{"served ", "by b"}, protocol.UsageReport{PromptTokens: 2, OutputTokens: 2}, "stop")

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want the reroute to serve", resp.StatusCode)
	}
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if len(body.Choices) != 1 || body.Choices[0].Message.Content != "served by b" {
		t.Fatalf("body %+v", body)
	}
}

// TestAllRejectsOverloaded pins the exhausted budget: every attempt
// rejected → 503 with the overloaded code, OpenAI error shape.
func TestAllRejectsOverloaded(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.JobReject{Job: job.Job, Reason: "overloaded"})
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.Error.Code != "overloaded" || body.Error.Type != "server_error" {
		t.Fatalf("error %+v", body.Error)
	}
}

// TestModelResolution pins the pick rule: only an active node with
// the model and a free slot is routable — the filter the router
// subissue will keep when it grows policy.
func TestModelResolution(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		slots int
	}{
		{"paused node", protocol.NodeStatePaused, 2},
		{"draining node", protocol.NodeStateDraining, 2},
		{"unhealthy node", protocol.NodeStateUnhealthy, 2},
		{"no free slots", protocol.NodeStateActive, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := startRelay(t, nil)
			n := dialFakeNode(t, srv, "n_a")
			n.advertise(tc.state, "m-q4", tc.slots)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if nn, ok := h.Get("n_a"); ok && nn.Capacity != nil {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}

			resp := postChat(t, srv, chatBody("m-q4", "hi", false))
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("status %d, want 404 — nothing routable", resp.StatusCode)
			}
		})
	}
}

// TestUnknownModel pins the 404: a model no node serves is not the
// guild's to answer.
func TestUnknownModel(t *testing.T) {
	_, srv := startRelay(t, nil)
	resp := postChat(t, srv, chatBody("nope", "hi", false))
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "model_not_found" {
		t.Fatalf("error code %q", body.Error.Code)
	}
}

// TestBadChatRequests pins the 400s: malformed JSON, missing model,
// missing messages.
func TestBadChatRequests(t *testing.T) {
	_, srv := startRelay(t, nil)
	for _, body := range []string{
		`{"model":"m","messages":[`,
		`{"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m"}`,
	} {
		resp := postChat(t, srv, body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("body %q: status %d, want 400", body, resp.StatusCode)
		}
	}
}

// TestNodeDeathMidStream pins §1.4 on the client side: the node's
// connection dies after output began → the SSE response ends with an
// error event, no [DONE], and the read returns (no hang).
func TestNodeDeathMidStream(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	ready := make(chan struct{}, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.StreamDelta{Job: job.Job, Text: "partial"})
				ready <- struct{}{}
				select {} // hold the stream open until the test kills us
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	<-ready
	n.close()

	payloads := ssePayloads(t, resp)
	if len(payloads) == 0 {
		t.Fatalf("no payloads — the client stream never began")
	}
	joined := strings.Join(payloads, "\n")
	if !strings.Contains(joined, `"error"`) {
		t.Fatalf("no error event after node death: %v", payloads)
	}
	if strings.Contains(joined, "[DONE]") {
		t.Fatalf("[DONE] after an abandoned job: %v", payloads)
	}
}

// TestClientDisconnectSendsCancel pins §5 from the gateway side: the
// client walking away mid-stream reaches the node as job.cancel.
func TestClientDisconnectSendsCancel(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	gotCancel := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				n.send(&protocol.StreamDelta{Job: ev.Job, Text: "first"})
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		srv.URL+"/v1/chat/completions",
		strings.NewReader(chatBody("m-q4", "hi", true)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()

	// Read one line of the stream, then walk away.
	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() {
		t.Fatalf("no first SSE line")
	}
	cancel()

	select {
	case job := <-gotCancel:
		if job == "" {
			t.Fatalf("job.cancel without a job id")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never received job.cancel")
	}
}

// TestToolCallMergeNonStream pins the buffered rendering of
// tool-call fragments: one call per index, arguments concatenated.
func TestToolCallMergeNonStream(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.StreamDelta{Job: job.Job, ToolCall: json.RawMessage(
					`{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}`)})
				n.send(&protocol.StreamDelta{Job: job.Job, ToolCall: json.RawMessage(
					`{"index":0,"function":{"arguments":"\"guild\"}"}}`)})
				n.send(&protocol.StreamDone{Job: job.Job, FinishReason: "tool_calls",
					UsageReport: protocol.UsageReport{PromptTokens: 3, OutputTokens: 5}})
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var body struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Choices) != 1 || len(body.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("choices/tool_calls shape: %+v", body)
	}
	call := body.Choices[0].Message.ToolCalls[0]
	if call.ID != "call_1" || call.Function.Name != "lookup" ||
		call.Function.Arguments != `{"q":"guild"}` {
		t.Fatalf("merged call %+v", call)
	}
	if body.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish %q", body.Choices[0].FinishReason)
	}
}

// TestJobTimeoutFailsClient pins the wall-clock bound: a node that
// accepts job.start and never answers must not pin the handler —
// the job times out, the client gets an error, and job.cancel is
// sent so the node stops generating for nobody.
func TestJobTimeoutFailsClient(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.JobTimeout = 100 * time.Millisecond
		cfg.Ledger = led
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	gotCancel := make(chan string, 1)
	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				// Accept and never answer — the wedged node.
				jobIDs <- ev.Job
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	reqBody := chatBody("m-q4", "hi", false)
	start := time.Now()
	resp := postChat(t, srv, reqBody)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 (internal — a timed-out job)", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handler ran %v — the deadline did not bound it", elapsed)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if !strings.Contains(body.Error.Message, "timed out") {
		t.Fatalf("timeout reported as %q — the client must tell a timeout from a disconnect", body.Error.Message)
	}
	select {
	case job := <-gotCancel:
		if job == "" {
			t.Fatal("job.cancel without a job id")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out job was never cancelled at the node")
	}

	// #33: the timeout path leaves a row — the prompt it relayed,
	// no output (nothing was delivered), no report (none arrived).
	wantPrompt, _ := wantCounts(t, reqBody)
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt != wantPrompt || row.Output != 0 || row.NodePrompt != nil || row.NodeOutput != nil {
		t.Fatalf("timeout row %+v, want prompt %d, output 0, no report", row, wantPrompt)
	}
}

// TestBufferedResponseBound pins the buffered path's byte budget: a
// node that emits past maxBufferedResponse on a stream:false request
// fails the job instead of growing guildhall memory without limit.
func TestBufferedResponseBound(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.JobTimeout = 5 * time.Second
		cfg.Ledger = led
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	gotCancel := make(chan string, 1)
	jobIDs := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				// 100 KiB per delta (under the hub's 1 MiB frame
				// limit), 100 deltas: 10 MiB total, past the 8 MiB
				// buffered-response budget, well under the 128-event
				// relay queue.
				jobIDs <- ev.Job
				chunk := strings.Repeat("x", 100<<10)
				for i := 0; i < 100; i++ {
					n.send(&protocol.StreamDelta{Job: ev.Job, Text: chunk})
				}
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 (response_too_large)", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "response_too_large" {
		t.Fatalf("error code %q", body.Error.Code)
	}
	select {
	case <-gotCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("oversized job was never cancelled at the node")
	}

	// #33: the overflow path leaves a row — bytes were generated, but
	// the client received nothing: output zero, no report.
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt <= 0 || row.Output != 0 || row.NodePrompt != nil {
		t.Fatalf("overflow row %+v, want prompt counted, output 0, no report", row)
	}
}

// TestBufferedResponseBoundTools pins the byte budget against the
// bypass the delta review found: tool-call fragments accumulate
// alongside text, so a tools-only flood must trip the same budget.
func TestBufferedResponseBoundTools(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.JobTimeout = 5 * time.Second
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	gotCancel := make(chan string, 1)
	go func() {
		for {
			m := n.recvMaybe(5 * time.Second)
			if m == nil {
				return
			}
			switch ev := m.(type) {
			case *protocol.JobStart:
				// 100 KiB tool fragments (under the hub's frame
				// limit), no text at all: 100 fragments = ~10 MiB.
				// Valid JSON — a string literal the size of the rest.
				frag := json.RawMessage(`"` + strings.Repeat("x", 100<<10) + `"`)
				for i := 0; i < 100; i++ {
					n.send(&protocol.StreamDelta{Job: ev.Job, ToolCall: frag})
				}
			case *protocol.JobCancel:
				gotCancel <- ev.Job
				return
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", false))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 (response_too_large)", resp.StatusCode)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != "response_too_large" {
		t.Fatalf("error code %q — the tools bypass tripped no budget", body.Error.Code)
	}
	select {
	case <-gotCancel:
	case <-time.After(2 * time.Second):
		t.Fatal("oversized job was never cancelled at the node")
	}
}

// TestPreStreamErrorGetsRealStatus pins the other half of the error
// split: a stream.error that arrives before any output is answered
// with a real HTTP status, not an error event inside a 200 — the
// path a client's error handling actually distinguishes.
func TestPreStreamErrorGetsRealStatus(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	go func() {
		for {
			m := n.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				n.send(&protocol.StreamError{
					Job: job.Job, Code: protocol.CodeEngineError, Message: "engine exploded",
				})
			}
		}
	}()

	resp := postChat(t, srv, chatBody("m-q4", "hi", true))
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 before any stream bytes", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct == "text/event-stream" {
		t.Fatal("SSE began — the pre-stream error must be a plain HTTP error")
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if body.Error.Code != protocol.CodeEngineError {
		t.Fatalf("error code %q", body.Error.Code)
	}
}
