package relay_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// --- #33: gateway-authoritative metering ---

// openTestLedger opens a store in a temp dir with the dev member
// seeded — the relay's metering rows land in it (#33).
func openTestLedger(t *testing.T) *ledger.Store {
	t.Helper()
	s, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("ensure dev: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// waitMetered polls the store for a job's metering row — terminal
// paths write it after the client's answer, so the test waits for
// the row, not the response.
func waitMetered(t *testing.T, s *ledger.Store, job string) *ledger.Metered {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m, err := s.Metered(job)
		if err != nil {
			t.Fatalf("metered %s: %v", job, err)
		}
		if m != nil {
			return m
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("job %s never got a metering row", job)
	return nil
}

// wantCounts computes the gateway's expected count for one request
// body and its delta texts — the same ApproxCounter the relay
// defaults to (#33). The arithmetic itself is pinned in
// TestApproxCounterArithmetic.
func wantCounts(
	t *testing.T,
	body string,
	deltas ...string,
) (prompt, output int64) {
	t.Helper()
	var creq protocol.ChatRequest
	if err := json.Unmarshal([]byte(body), &creq); err != nil {
		t.Fatalf("parse body: %v", err)
	}
	prompt = relay.ApproxCounter{}.Prompt(creq)
	var text int64
	for _, d := range deltas {
		text += int64(len(d))
	}
	output = relay.ApproxCounter{}.Output(text, 0, 0)
	return prompt, output
}

// TestApproxCounterArithmetic pins the phase-0 approximation itself:
// one token per four bytes of the re-rendered message JSON and of
// each delta's delivered fields, rounded up.
func TestApproxCounterArithmetic(t *testing.T) {
	// The gateway re-renders one user message as
	// {"role":"user","content":"hi"} — 30 bytes, 8 tokens.
	counter := relay.ApproxCounter{}
	req := protocol.ChatRequest{Messages: []protocol.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}}
	want := (int64(len(`{"role":"user","content":"hi"}`)) + 3) / 4
	if got := counter.Prompt(req); got != want {
		t.Fatalf(
			"Prompt = %d, want %d — the re-rendered bytes at one token per four",
			got,
			want,
		)
	}
	// Two messages count both.
	req.Messages = append(req.Messages, protocol.ChatMessage{
		Role: "assistant", Content: json.RawMessage(`"hello"`)},
	)
	second := (int64(len(`{"role":"assistant","content":"hello"}`)) + 3) / 4
	if got := counter.Prompt(req); got != want+second {
		t.Fatalf("Prompt = %d, want %d", got, want+second)
	}

	outputs := []struct {
		name                   string
		text, reasoning, tools int64
		want                   int64
	}{
		{"empty", 0, 0, 0, 0},
		// 11 bytes of text → 3.
		{"text", int64(len("hello guild")), 0, 0, 3},
		// 2 + 2 bytes summed, one rounding → 1.
		{"text and reasoning", 2, 2, 0, 1},
		// 7 tool-call bytes → 2; tool output counts too.
		{"tool call", 0, 0, int64(len(`{"x":1}`)), 2},
	}
	for _, c := range outputs {
		if got := counter.Output(c.text, c.reasoning, c.tools); got != c.want {
			t.Fatalf("%s: Output = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestLyingNodeEarnsGatewayCount pins the anti-fraud core (#33,
// §5/§6): a node that over-reports its usage earns the gateway's
// count. The client-facing usage carries the gateway's numbers; the
// node's report survives only in the metering row, audit-only.
func TestLyingNodeEarnsGatewayCount(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) { cfg.Ledger = led })
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", true)
	// The node's report is absurd — 9999/9999 against a two-word
	// exchange.
	jobs := serveEvents(n, []string{"hello guild"},
		protocol.UsageReport{PromptTokens: 9999, OutputTokens: 9999}, "stop")

	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	wantPrompt, wantOutput := wantCounts(t, body, "hello guild")
	var usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	}
	for _, p := range ssePayloads(t, resp) {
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
	if usage == nil || usage.PromptTokens != int(wantPrompt) ||
		usage.CompletionTokens != int(wantOutput) {
		t.Fatalf(
			"usage %+v, want the gateway's %d/%d — not the node's 9999/9999",
			usage,
			wantPrompt,
			wantOutput,
		)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if row.Prompt != wantPrompt || row.Output != wantOutput {
			t.Fatalf("row counts %d/%d, want the gateway's %d/%d",
				row.Prompt, row.Output, wantPrompt, wantOutput)
		}
		// The node's report is kept — beside the count, never used
		// for credit.
		if row.NodePrompt == nil || *row.NodePrompt != 9999 ||
			row.NodeOutput == nil || *row.NodeOutput != 9999 {
			t.Fatalf(
				"row report %v/%v, want the node's 9999/9999 kept for audit",
				row.NodePrompt,
				row.NodeOutput,
			)
		}
		if row.Member != "dev" || row.Node != "n_a" || row.Model != "m-q4" {
			t.Fatalf("row provenance %+v", row)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestLyingNodeBufferedEarnsGatewayCount pins the buffered half of
// the anti-fraud core: stream:false bills on the gateway's count
// too, with the node's report beside it in the row.
func TestLyingNodeBufferedEarnsGatewayCount(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) { cfg.Ledger = led })
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")

	body := chatBody("m-q4", "hi", false)
	jobs := serveEvents(n, []string{"one body"},
		protocol.UsageReport{PromptTokens: 9999, OutputTokens: 9999}, "stop")

	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	wantPrompt, wantOutput := wantCounts(t, body, "one body")
	var comp struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&comp); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	if comp.Usage.PromptTokens != int(wantPrompt) ||
		comp.Usage.TotalTokens != int(wantPrompt+wantOutput) {
		t.Fatalf(
			"usage %+v, want the gateway's %d/%d",
			comp.Usage,
			wantPrompt,
			wantOutput,
		)
	}

	select {
	case job := <-jobs:
		row := waitMetered(t, led, job.Job)
		if row.Prompt != wantPrompt || row.Output != wantOutput {
			t.Fatalf("row counts %d/%d, want the gateway's %d/%d",
				row.Prompt, row.Output, wantPrompt, wantOutput)
		}
		if row.NodePrompt == nil || *row.NodePrompt != 9999 ||
			row.NodeOutput == nil {
			t.Fatalf("row report %v/%v, want the node's 9999 kept for audit",
				row.NodePrompt, row.NodeOutput)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
	}
}

// TestClientGoneMetersPartialDelivery pins §5's finalization rule:
// a client that walks away mid-stream leaves a partial, final count
// — exactly the deltas delivered before it went, and no report.
func TestClientGoneMetersPartialDelivery(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) { cfg.Ledger = led })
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
				// One delta, then nothing until the cancel lands —
				// the delivered count must stay at one delta.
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

	// Read until the content chunk reached the client: the relay
	// wrote it — and counted it — before the bytes were readable,
	// and no further delta exists to race the walk-away.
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
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt != wantPrompt || row.Output != wantOutput {
		t.Fatalf(
			"row counts %d/%d, want the gateway's %d/%d — one delta delivered",
			row.Prompt,
			row.Output,
			wantPrompt,
			wantOutput,
		)
	}
	if row.NodePrompt != nil || row.NodeOutput != nil {
		t.Fatalf(
			"client-gone row keeps a report: %+v — the node never sent one",
			row,
		)
	}
}

// TestStreamErrorMetersPartialOutput pins the error terminal path:
// a stream that fails mid-way finalizes from what reached the
// client — the deltas before the error, and no report.
func TestStreamErrorMetersPartialOutput(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) { cfg.Ledger = led })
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
	joined := strings.Join(ssePayloads(t, resp), "\n")
	if !strings.Contains(joined, "engine exploded") {
		t.Fatalf("no error event: %s", joined)
	}
	if strings.Contains(joined, "[DONE]") {
		t.Fatalf("[DONE] after a failed stream: %s", joined)
	}

	wantPrompt, wantOutput := wantCounts(t, body, "partial ", "words")
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt != wantPrompt || row.Output != wantOutput {
		t.Fatalf(
			"row counts %d/%d, want the gateway's %d/%d — the deltas before the error",
			row.Prompt,
			row.Output,
			wantPrompt,
			wantOutput,
		)
	}
	if row.NodePrompt != nil || row.NodeOutput != nil {
		t.Fatalf("error row keeps a report: %+v", row)
	}
}

// TestNodeDeathMetersDelivered pins §1.4's abandonment count: a
// node whose connection dies mid-stream is metered for what it had
// delivered at that moment.
func TestNodeDeathMetersDelivered(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) { cfg.Ledger = led })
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
				n.send(&protocol.StreamDelta{Job: job.Job, Text: "partial"})
				select {} // hold the stream open until the test kills us
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	// Read until the delivered delta reached the client, then kill
	// the node: the count must hold at that delta.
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

	wantPrompt, wantOutput := wantCounts(t, body, "partial")
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt != wantPrompt || row.Output != wantOutput {
		t.Fatalf(
			"row counts %d/%d, want the gateway's %d/%d — what was delivered at the "+
				"death",
			row.Prompt,
			row.Output,
			wantPrompt,
			wantOutput,
		)
	}
	if row.NodePrompt != nil || row.NodeOutput != nil {
		t.Fatalf("dead-node row keeps a report: %+v", row)
	}
}

// TestMidStreamRejectMetersDelivered pins the lying-reject terminal
// path (#33 review, F1): a node that streamed output and then
// "rejected" fails the client outright — and the delivered output
// is metered, because the client received it.
func TestMidStreamRejectMetersDelivered(t *testing.T) {
	led := openTestLedger(t)
	h, srv := startRelay(t, func(cfg *relay.Config) { cfg.Ledger = led })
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
				n.send(
					&protocol.StreamDelta{
						Job:  job.Job,
						Text: "delivered output",
					},
				)
				n.send(
					&protocol.JobReject{
						Job:    job.Job,
						Reason: protocol.CodeOverloaded,
					},
				)
			}
		}
	}()

	body := chatBody("m-q4", "hi", true)
	resp := postChat(t, srv, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf(
			"status %d — the stream opened before the reject, so SSE carries the error",
			resp.StatusCode,
		)
	}
	joined := strings.Join(ssePayloads(t, resp), "\n")
	if !strings.Contains(joined, "rejected a job it had begun serving") {
		t.Fatalf("no lying-reject error event: %s", joined)
	}
	if strings.Contains(joined, "[DONE]") {
		t.Fatalf("[DONE] after a lying reject: %s", joined)
	}

	wantPrompt, wantOutput := wantCounts(t, body, "delivered output")
	row := waitMetered(t, led, <-jobIDs)
	if row.Prompt != wantPrompt || row.Output != wantOutput {
		t.Fatalf(
			"row counts %d/%d, want the gateway's %d/%d — the output was delivered",
			row.Prompt,
			row.Output,
			wantPrompt,
			wantOutput,
		)
	}
	if row.NodePrompt != nil || row.NodeOutput != nil {
		t.Fatalf("reject row keeps a report: %+v — a reject carries none", row)
	}
}
