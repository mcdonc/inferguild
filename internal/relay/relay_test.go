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

var testTokens = map[string]string{
	"n_a": "ntok_a_secret",
	"n_b": "ntok_b_secret",
}

func startRelay(
	t *testing.T,
	mutate func(*relay.Config),
) (*hub.Hub, *httptest.Server) {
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

type fakeNode struct {
	t      *testing.T
	nodeID string
	conn   *websocket.Conn
	frames chan protocol.Message
	gone   chan struct{}
	seq    atomic.Int64
}

func dialFakeNode(
	t *testing.T,
	srv *httptest.Server,
	nodeID string,
	engine ...string,
) *fakeNode {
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
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeHello,
			MID:  "n_1",
			TS:   time.Now().UTC(),
		},
		NodeID: nodeID, Token: testTokens[nodeID],
		Daemon: protocol.DaemonReport{
			Name:    "daemon",
			Version: "test",
			Engine:  eng,
			OS:      "linux",
		},
	})
	welcome := n.recv(2 * time.Second)
	if _, ok := welcome.(*protocol.Welcome); !ok {
		t.Fatalf("want welcome, got %T", welcome)
	}
	t.Cleanup(n.close)
	return n
}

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

func (n *fakeNode) advertise(state, model string, slots int) {
	n.advertiseSlots(state, []protocol.ModelSlot{{
		ID: model, SlotsFree: slots, Assurance: protocol.AssuranceHashVerified,
	}})
}

func (n *fakeNode) advertiseDigest(
	state, model string,
	slots int,
	digest string,
) {
	n.advertiseSlots(state, []protocol.ModelSlot{{
		ID: model, SlotsFree: slots, Digest: digest,
		Assurance: protocol.AssuranceHashVerified,
	}})
}

func (n *fakeNode) advertiseBench(
	state, model string,
	slots int,
	digest string,
	tokS float64,
) {
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State: state,
		GPU:   protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Bench: map[string]float64{model + "_tok_s": tokS},
		Models: []protocol.ModelSlot{{
			ID: model, SlotsFree: slots, Digest: digest,
			Assurance: protocol.AssuranceHashVerified,
		}},
		Queue: protocol.QueueReport{},
	})
}

func (n *fakeNode) advertiseEngine(
	state, model string,
	slots int,
	digest string,
	engine protocol.EngineReport,
) {
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State:  state,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Engine: engine,
		Models: []protocol.ModelSlot{
			{
				ID:        model,
				SlotsFree: slots,
				Digest:    digest,
				Assurance: protocol.AssuranceHashVerified,
			},
		},
		Queue: protocol.QueueReport{},
	})
}

func (n *fakeNode) advertiseSlots(state string, slots []protocol.ModelSlot) {
	n.send(&protocol.Capacity{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeCapacity,
			MID:  "n_c",
			TS:   time.Now().UTC(),
		},
		State:  state,
		GPU:    protocol.GPUReport{Name: "test gpu", Backend: "cpu"},
		Models: slots,
		Queue:  protocol.QueueReport{},
	})
}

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

func (n *fakeNode) close() {
	n.conn.CloseNow()
}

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

func chatBody(model, content string, stream bool, extra ...string) string {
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

func serveEvents(
	n *fakeNode,
	texts []string,
	usage protocol.UsageReport,
	finish string,
) chan *protocol.JobStart {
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
			n.send(
				&protocol.StreamDone{
					Job:          job.Job,
					FinishReason: finish,
					UsageReport:  usage,
				},
			)
		}
	}()
	return seen
}

func TestStreamingHappyPath(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 2)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"hello ", "guild"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 2},
		"stop",
	)

	resp := postChat(
		t,
		srv,
		chatBody("m-q4", "hi", true, `"x_guild":"keep-me"`),
	)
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
	if role != "assistant" || text.String() != "hello guild" ||
		finish != "stop" {
		t.Fatalf("role=%q text=%q finish=%q", role, text.String(), finish)
	}

	wantPrompt, wantOutput := wantCounts(t,
		chatBody("m-q4", "hi", true, `"x_guild":"keep-me"`), "hello ", "guild")
	if usage == nil || usage.PromptTokens != int(wantPrompt) ||
		usage.CompletionTokens != int(wantOutput) {
		t.Fatalf(
			"usage %+v, want the gateway's %d/%d",
			usage,
			wantPrompt,
			wantOutput,
		)
	}

	select {
	case job := <-jobs:
		if job.Model != "m-q4" {
			t.Fatalf("job.start model=%q", job.Model)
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

func pickNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func TestNonStreamingHappyPath(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	serveEvents(
		n,
		[]string{"one ", "body"},
		protocol.UsageReport{PromptTokens: 1, OutputTokens: 2},
		"stop",
	)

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
	if body.Choices[0].Message.Content != "one body" ||
		body.Choices[0].FinishReason != "stop" {
		t.Fatalf("choice: %+v", body.Choices[0])
	}

	wantPrompt, wantOutput := wantCounts(
		t,
		chatBody("m-q4", "hi", false),
		"one ",
		"body",
	)
	if body.Usage.PromptTokens != int(wantPrompt) ||
		body.Usage.TotalTokens != int(wantPrompt+wantOutput) {
		t.Fatalf(
			"usage: %+v, want the gateway's %d/%d",
			body.Usage,
			wantPrompt,
			wantOutput,
		)
	}
}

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
	serveEvents(
		nB,
		[]string{"served ", "by b"},
		protocol.UsageReport{PromptTokens: 2, OutputTokens: 2},
		"stop",
	)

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
	if len(body.Choices) != 1 ||
		body.Choices[0].Message.Content != "served by b" {
		t.Fatalf("body %+v", body)
	}
}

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
				select {}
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
				n.send(
					&protocol.StreamDelta{
						Job: job.Job,
						ToolCall: json.RawMessage(
							`{"index":0,"id":"call_1","type":"function",` +
								`"function":{"name":"lookup","arguments":"{\"q\":"}}`,
						),
					},
				)
				n.send(
					&protocol.StreamDelta{
						Job: job.Job,
						ToolCall: json.RawMessage(
							`{"index":0,"function":{"arguments":"\"guild\"}"}}`,
						),
					},
				)
				n.send(
					&protocol.StreamDone{
						Job:          job.Job,
						FinishReason: "tool_calls",
						UsageReport: protocol.UsageReport{
							PromptTokens: 3,
							OutputTokens: 5,
						},
					},
				)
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
		t.Fatalf(
			"status %d, want 502 (internal — a timed-out job)",
			resp.StatusCode,
		)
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
		t.Fatalf(
			"timeout reported as %q — the client must tell a timeout from a disconnect",
			body.Error.Message,
		)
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
	if row.Prompt != wantPrompt || row.Output != 0 || row.NodePrompt != nil ||
		row.NodeOutput != nil {
		t.Fatalf(
			"timeout row %+v, want prompt %d, output 0, no report",
			row,
			wantPrompt,
		)
	}
}
