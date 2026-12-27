package relay

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// Counter is the gateway's token measure — issue #33, PROTOCOL.md
// §5's metering authority. The relay calls Prompt once per request,
// on the body it parsed itself, and Output at finalization, on the
// delivered output's byte totals (it may call Output more than once
// with the same totals — the usage chunk, the row, the log;
// implementations must stay pure). The node's usage_report is never
// an input here: the authority counts, it does not ask. The seam
// swaps counting arithmetic, not tokenizers: Output receives byte
// totals, not text, and a real tokenizer would need the delivered
// text itself — an interface change, deliberately out of phase 0
// (the gateway would have to retain content it now discards).
type Counter interface {
	// Prompt counts the request's messages as the gateway relayed
	// them — role, content, and the preserved unknown fields. §5:
	// the gateway counts tokens itself, from the request it
	// parsed — never the node's word.
	Prompt(req protocol.ChatRequest) int64

	// Output counts one job's delivered output from its byte
	// totals: text, reasoning, and tool-call fragments. Rounding,
	// when the implementation approximates, happens here — once
	// for the whole job, never per delta: a node controls its own
	// delta fragmentation, and per-delta rounding would let
	// one-byte deltas inflate the count (each rounds up alone).
	Output(text, reasoning, toolBytes int64) int64
}

// ApproxCounter is the phase-0 Counter: one token per four bytes of
// UTF-8, rounded up — the prompt per message, the output once for
// the whole delivered total. An approximation, labeled as one — it
// is not a tokenizer, and nothing downstream may read its numbers
// as exact. Bytes, not words, on purpose: a node controls its own
// output text, and a word count would let whitespace-free output
// pass as one token; bytes do not negotiate with the text that
// carries them.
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

// Output counts one token per four bytes of the job's delivered
// output — all fields summed, rounded up once, so a node cannot
// inflate the count by fragmenting its deltas or by splitting text
// across fields.
func (ApproxCounter) Output(text, reasoning, toolBytes int64) int64 {
	return approxTokensN(text + reasoning + toolBytes)
}

func approxTokens(s string) int64 {
	return approxTokensN(int64(len(s)))
}

func approxTokensN(n int64) int64 {
	return (n + 3) / 4
}

// outBytes is one half of the output count: per-field byte totals.
// The bytes accumulate as deltas are delivered; the counter turns
// them into tokens once, at finalization. Counting tokens per delta
// instead would hand a node that fragments its output a roughly
// four-times-inflated count — every one-byte delta rounds up on its
// own — and the gateway's count is what the client is billed and
// the node paid on.
type outBytes struct {
	text      int64
	reasoning int64
	tools     int64
}

func (o *outBytes) add(d *protocol.StreamDelta) {
	o.text += int64(len(d.Text))
	o.reasoning += int64(len(d.Reasoning))
	o.tools += int64(len(d.ToolCall))
}

// meter is one job's gateway-authoritative count (#33): the prompt
// half fixed at dispatch — the request the gateway parsed and
// relayed itself, whatever node took it — and the output half grown
// only from deltas actually delivered to the client (§5: the
// gateway finalizes metering from what it relayed; a stream the
// client abandons mid-way leaves a partial, final count). The
// render goroutine owns the counts; the window's stamps arrive
// from the hub's read goroutine, under windowMu.
type meter struct {
	counter Counter
	prompt  int64 // the request's count, fixed at dispatch
	// the gateway's clock — #36's window is measured on it, never the node's
	now func() time.Time

	// out is the delivered output's byte totals; staged is the
	// buffered path's counted-but-undelivered half — committed at
	// the single body write, discarded on every failure path.
	out    outBytes
	staged outBytes

	// The plausibility window (#36): the relay's own receive times
	// of the node's deltas, first to last — the node's production
	// timeline as the gateway saw it, stamped at arrival in
	// onFrame, on the gateway's clock, before any client write can
	// stretch it: a slow-reading client slows the client, not the
	// measurement. The node's envelope timestamps are never read:
	// its clock is audit data like its count. Stamps come from the
	// hub's read goroutine while the counts are owned by the render
	// goroutine, so the window carries its own lock; both read it
	// only at the terminal, after arrivals have stopped mattering.
	windowMu   sync.Mutex
	firstDelta time.Time
	lastDelta  time.Time
	deltas     int64

	// arrived is every stamped delta's byte totals, and first is
	// the first stamp's — both under windowMu with the stamps, both
	// owned by the read goroutine alone. The decode measurement
	// (#62) reads arrived-minus-first: the node's production
	// timeline as the gateway saw it, independent of what the
	// client stayed to receive (a delivery freeze or a failed body
	// write is the client's story, not the node's speed).
	arrived outBytes
	first   outBytes
}

func newMeter(c Counter, prompt int64, now func() time.Time) *meter {
	return &meter{counter: c, prompt: prompt, now: now}
}

func (m *meter) saw(d *protocol.StreamDelta) {
	t := m.now()
	m.windowMu.Lock()
	defer m.windowMu.Unlock()
	if m.deltas == 0 {
		m.firstDelta = t
		m.first.add(d)
	}
	m.arrived.add(d)
	m.lastDelta = t
	m.deltas++
}

func (m *meter) window() (time.Duration, bool) {
	m.windowMu.Lock()
	defer m.windowMu.Unlock()
	return m.windowLocked()
}

// windowLocked is window's rule for callers already under windowMu
// — one copy of the too-short-to-judge invariant.
func (m *meter) windowLocked() (time.Duration, bool) {
	if m.deltas < 2 {
		return 0, false
	}
	w := m.lastDelta.Sub(m.firstDelta)
	if w <= 0 {
		return 0, false
	}
	return w, true
}

func (m *meter) decode() (int64, time.Duration, bool) {
	m.windowMu.Lock()
	defer m.windowMu.Unlock()
	w, ok := m.windowLocked()
	if !ok {
		return 0, 0, false
	}
	// Arrived-minus-first, floored at zero per field: the floor is
	// defense, never arithmetic — saw only ever adds.
	after := outBytes{
		text:      maxZero(m.arrived.text - m.first.text),
		reasoning: maxZero(m.arrived.reasoning - m.first.reasoning),
		tools:     maxZero(m.arrived.tools - m.first.tools),
	}
	toks := m.counter.Output(after.text, after.reasoning, after.tools)
	if toks <= 0 {
		return 0, 0, false
	}
	return toks, w, true
}

func maxZero(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

func (m *meter) deliver(d *protocol.StreamDelta) {
	m.out.add(d)
}

func (m *meter) stage(d *protocol.StreamDelta) {
	m.staged.add(d)
}

func (m *meter) commit() {
	m.out.text += m.staged.text
	m.out.reasoning += m.staged.reasoning
	m.out.tools += m.staged.tools
	m.staged = outBytes{}
}

func (m *meter) outputTokens() int64 {
	return m.counter.Output(m.out.text, m.out.reasoning, m.out.tools)
}

func (m *meter) pendingTokens() int64 {
	return m.counter.Output(
		m.out.text+m.staged.text,
		m.out.reasoning+m.staged.reasoning,
		m.out.tools+m.staged.tools)
}

// usageOf maps the gateway's own count onto the client-facing
// OpenAI usage shape. It replaces usageFrom, #17's pass-through
// seam: the numbers are the metering authority's, and the node's
// usage_report travels to the log line and the metering row
// instead — never the response, never a balance. int is 64-bit on
// guildhall's platforms; a 32-bit build could wrap a stream's
// usage past 8 GiB of output (the row's counts are int64 and safe)
// — not a phase-0 target.
func usageOf(prompt, output int64) Usage {
	return Usage{
		PromptTokens:     int(prompt),
		CompletionTokens: int(output),
		TotalTokens:      int(prompt + output),
	}
}

func (r *Relay) meterTerminal(j *job, rep *protocol.UsageReport) {
	// #214's exactly-once guarantee: a job's ledger writes post
	// once, whatever terminal paths fire for it. Two paths can
	// reach this funnel for one job — a terminal event and a kill
	// landing together, say — and without the flag the second
	// write would fail the row's job key and the journal's per-job
	// index with a UNIQUE constraint, loud in the log for a double
	// that changed nothing. The flag makes the second write never
	// happen; the store's keys stay the backstop for a job id the
	// database already carries from elsewhere.
	if j.metered.Swap(true) {
		r.log.Debug("terminal metering already recorded", "job", j.id)
		return
	}
	// #62's decode sample files before the ledger's early return:
	// the admission gate's measurement is the gateway's own, kept
	// whether or not a store is configured.
	r.recordDecode(j)
	if r.led == nil {
		return
	}
	// The terminal write outlives the request: clientGone fires
	// when the request's context is already done, and the metering
	// row and its journal entry are the audit foundation — a client
	// that walks away mid-stream must not cost the guild its record.
	// So these writes ride a context that is not the request's; the
	// process's lifetime is their bound.
	ctx := context.Background()
	// #36's verdict runs before the writes it marks: the gateway's
	// own count and clock are the measurement. The verdict rides the
	// metering row, and the rate and ceiling feed the member event —
	// the node's report and timestamps are never inputs. Read once
	// (plausibility) so the row and the event cannot disagree.
	var sharpened bool
	var rate, ceiling float64
	if r.cfg.Billing != nil {
		sharpened, rate, ceiling = r.cfg.Billing.plausibility(j.model, j.meter)
	}
	m := ledger.Metered{
		Job: j.id, Member: j.member, Node: j.nodeID, Model: j.model,
		Prompt: j.meter.prompt, Output: j.meter.outputTokens(),
		Sharpened: sharpened, Token: j.token,
	}
	if rep != nil {
		p := int64(rep.PromptTokens)
		o := int64(rep.OutputTokens)
		c := int64(rep.CachedPromptTokens)
		m.NodePrompt, m.NodeOutput, m.NodeCached = &p, &o, &c
	}
	if err := r.led.InsertMetered(ctx, m); err != nil {
		// The row is the audit foundation — a missing row is loud,
		// never silent. The once-flag above keeps this funnel's own
		// writes single, so a constraint failure here names a job id
		// the store already carries from elsewhere — another
		// process's row, a restored database — and stays loud.
		r.log.Error("metering row not written", "job", j.id, "node", j.nodeID,
			"prompt", j.meter.prompt, "output", m.Output, "err", err)
	}
	// #214's billing decision, made explicit: a job that never
	// completed and delivered no output bills zero. rep is non-nil
	// exactly when the job completed: a stream.done arrived and
	// carried the node's report, even when the client's answer could
	// not be written; every path that ends without a done — refusal,
	// death, timeout, client-gone — passes nil. A completed job
	// processed the prompt, even an empty answer, and bills it.
	// A job that failed after delivering output bills what it
	// delivered, prompt included — the engine prefilled to produce
	// it. A job refused at validation, or dead before the first
	// delta, delivered nothing: the engine never tokenized the
	// prompt, so the row's prompt figure is the gateway's estimate
	// of work that never ran, and a request that never ran costs
	// nothing — per attempt, however the client retries it. The row
	// above still records the job for audit.
	if rep != nil || m.Output > 0 {
		// #257: the prompt bills at the cache-discounted figure —
		// the tokens the engine served from its prefix cache drop
		// out of the billed prompt.
		r.postSpend(ctx, j, discountedPrompt(m.Prompt, rep), m.Output)
	}
	// #336: the plausibility verdict no longer denies the credit.
	// It becomes a member event on the node operator's tab, a
	// conversation the founder can close by hand.
	if sharpened {
		r.flagPlausibility(ctx, j, rate, ceiling)
	}
}
