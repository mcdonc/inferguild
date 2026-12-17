package relay

import (
	"encoding/json"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// Counter is the gateway's token measure — issue #33, PROTOCOL.md
// §5's metering authority. The relay calls Prompt once per request,
// on the body it parsed itself, and Delta once per stream.delta it
// actually delivered to the client. The node's usage_report is
// never an input here: the authority counts, it does not ask.
type Counter interface {
	// Prompt counts the request's messages as the gateway
	// re-rendered them — §5's "the gateway re-renders" cuts both
	// ways: it can count what it re-rendered.
	Prompt(req protocol.ChatRequest) int64

	// Delta counts one delivered output event.
	Delta(d *protocol.StreamDelta) int64
}

// ApproxCounter is the phase-0 Counter: one token per four bytes of
// UTF-8, rounded up. An approximation, labeled as one — it is not a
// tokenizer, and nothing downstream may read its numbers as exact.
// Bytes, not words, on purpose: a node controls its own output
// text, and a word count would let whitespace-free output pass as
// one token; bytes do not negotiate with the text that carries
// them. Swappable for a real tokenizer without the relay knowing.
type ApproxCounter struct{}

// Prompt counts the re-rendered message JSON: role, content, and
// the preserved unknown fields — tool definitions and names ride
// messages and cost real prompt tokens, and the re-rendered bytes
// are the gateway's honest proxy for the prompt the engine
// consumes. Each message rounds up on its own bytes.
func (ApproxCounter) Prompt(req protocol.ChatRequest) int64 {
	var n int64
	for i := range req.Messages {
		b, err := json.Marshal(req.Messages[i])
		if err != nil {
			// A message that cannot re-render still has its raw
			// half: the role and the content bytes as they arrived.
			n += approxTokens(req.Messages[i].Role) +
				approxTokens(string(req.Messages[i].Content))
			continue
		}
		n += approxTokens(string(b))
	}
	return n
}

// Delta counts one delivered event: text, reasoning, and tool-call
// bytes all count — delivered output is delivered output, whatever
// field carried it.
func (ApproxCounter) Delta(d *protocol.StreamDelta) int64 {
	return approxTokens(d.Text) + approxTokens(d.Reasoning) +
		approxTokens(string(d.ToolCall))
}

// approxTokens is the arithmetic: one token per four bytes, rounded
// up — never a zero count for nonzero bytes.
func approxTokens(s string) int64 {
	return (int64(len(s)) + 3) / 4
}

// meter is one job's gateway-authoritative count (#33): the prompt
// half fixed at dispatch — the request the gateway parsed and
// relayed itself, whatever node took it — and the output half grown
// only from deltas actually delivered to the client (§5: the
// gateway finalizes metering from what it relayed; a stream the
// client abandons mid-way leaves a partial, final count). The
// render goroutine owns the meter; no other goroutine touches it.
type meter struct {
	counter Counter
	prompt  int64 // the request's count, fixed at dispatch
	output  int64 // delivered output tokens — final on every terminal path
	staged  int64 // the buffered path's counted-but-undelivered tokens
}

// newMeter fixes the prompt half from the dispatch-time count.
func newMeter(c Counter, prompt int64) *meter {
	return &meter{counter: c, prompt: prompt}
}

// deliver counts one delta the client received: the streaming
// path, after the chunk's write succeeded. Delivered, not
// generated — output nobody read never reaches this.
func (m *meter) deliver(d *protocol.StreamDelta) {
	m.output += m.counter.Delta(d)
}

// stage counts one delta the buffered path accumulated. Nothing is
// delivered until the single completion body is written, so the
// staged count commits at done — or is discarded on every failure
// path, where the client received nothing.
func (m *meter) stage(d *protocol.StreamDelta) {
	m.staged += m.counter.Delta(d)
}

// commit moves the staged count into the delivered count: the
// buffered body is being written, and its whole content is
// delivered at once.
func (m *meter) commit() {
	m.output += m.staged
	m.staged = 0
}

// usageOf maps the gateway's own count onto the client-facing
// OpenAI usage shape. It replaces usageFrom, #17's pass-through
// seam: the numbers are the metering authority's, and the node's
// usage_report travels to the log line and the metering row
// instead — never the response, never a balance.
func usageOf(prompt, output int64) Usage {
	return Usage{
		PromptTokens:     int(prompt),
		CompletionTokens: int(output),
		TotalTokens:      int(prompt + output),
	}
}

// meterTerminal records a terminal job's metering row — the audit
// pairing §6 names: the gateway's count beside the node's report,
// nil when none arrived (a job that died, timed out, or lost its
// client has no report to keep). Called after the client's answer,
// on the answer's goroutine, so the store never delays the answer.
// Every terminal path lands here except reject — a rejected job did
// no work, and the reroute's job carries its own row. A nil store
// keeps the client answered and the row unwritten: the ledger is
// optional until its writers grow (#34–#36 read this row).
func (r *Relay) meterTerminal(j *job, rep *protocol.UsageReport) {
	if r.led == nil {
		return
	}
	m := ledger.Metered{
		Job:    j.id,
		Member: j.member,
		Node:   j.nodeID,
		Model:  j.model,
		Prompt: j.meter.prompt,
		Output: j.meter.output,
	}
	if rep != nil {
		p, o := int64(rep.PromptTokens), int64(rep.OutputTokens)
		m.NodePrompt, m.NodeOutput = &p, &o
	}
	if err := r.led.InsertMetered(m); err != nil {
		// The row is the audit foundation — a missing row is loud,
		// never silent. The store refuses a second row for the same
		// job, so a double-post on the terminal paths is caught
		// here, not absorbed.
		r.log.Error("metering row not written", "job", j.id, "node", j.nodeID,
			"prompt", j.meter.prompt, "output", j.meter.output, "err", err)
	}
}
