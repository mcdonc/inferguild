// Package jobs executes guildhall jobs against the local engine:
// one OpenAI chat-completions request per job.start, the engine's
// SSE output normalized into protocol stream events — the beadle
// never relays SSE bytes (PROTOCOL.md §5: SSE is a client-facing wire
// detail, not the guild's contract).
//
// The engine is resolved per model: the supervisor's endpoints —
// the external URL in dev, one 127.0.0.1 port per spawned child in
// production (DESIGN: node anatomy). Cancellation is the caller's:
// Run's ctx ends with job.cancel or the session's death, and the
// HTTP request aborts with it; a cancelled job emits nothing
// further (§5).
package jobs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// maxEvent bounds one SSE line: a content chunk carries at most a
// few hundred tokens, and 1 MiB matches the guild's own frame limit.
const maxEvent = 1 << 20

// Config tunes a Runner. The zero value is completed in New.
type Config struct {
	// Resolve maps a job's model to the engine base URL serving it
	// — the engine supervisor's endpoints (engine.EngineURL). A
	// model with no endpoint fails its job: the guildhall routed on
	// an advertisement this beadle no longer backs.
	Resolve func(model string) (baseURL string, ok bool)

	Client *http.Client // default: no timeout — generation is long; cancellation is ctx's job
	Now    func() time.Time
	Log    *slog.Logger // default: discard (main installs one)
}

// Runner executes jobs. Use it as a dial.Config Jobs callback:
//
//	dial.Config{Jobs: jobs.New(cfg).Run}
type Runner struct {
	cfg Config
	log *slog.Logger
	// inflight counts jobs executing now — the advertisement's
	// queue.depth (§3). The dialer calls Run on its own goroutine,
	// so the counter is atomic and read from the dialer's capacity
	// goroutine.
	inflight atomic.Int64
}

// New builds a Runner, completing cfg's zero fields.
func New(cfg Config) *Runner {
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Runner{cfg: cfg, log: cfg.Log}
}

// Inflight reports how many jobs are executing now — §3's
// queue.depth, the number the beadle's advertisement carries. Main
// installs it as the supervisor's QueueDepth seam; the dialer's
// capacity goroutine is the reader.
func (r *Runner) Inflight() int {
	return int(r.inflight.Load())
}

// Run executes one job against the engine and emits its stream
// events: stream.delta per engine delta (text, reasoning, tool-call
// fragments), then exactly one terminal — stream.done after [DONE],
// or stream.error when the engine failed. Emitted messages carry
// their job id but no envelope: the session stamps mid/ts on send
// (the Config.Capacity pattern — a caller's cached frame is never
// mutated, two jobs never share a mid).
//
// A ctx that ends before the stream does emits nothing further —
// job.cancel's §5 discipline (a cancelled job needs neither done nor
// error).
func (r *Runner) Run(ctx context.Context, job *protocol.JobStart, emit func(protocol.Message)) {
	// In-flight for the whole attempt, reject paths included: the
	// queue's depth is honest about work that arrives and fails,
	// not only work that streams.
	r.inflight.Add(1)
	defer r.inflight.Add(-1)
	r.log.Debug("job started", "job", job.Job, "model", job.Model)
	baseURL, ok := r.cfg.Resolve(job.Model)
	if !ok {
		emit(errEvent(job, "no engine endpoint for model "+job.Model))
		return
	}
	body, err := engineBody(job)
	if err != nil {
		emit(errEvent(job, "build engine request: "+err.Error()))
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		emit(errEvent(job, "build engine request: "+err.Error()))
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	resp, err := r.cfg.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return // cancelled — nothing further (§5)
		}
		emit(errEvent(job, "engine unreachable: "+err.Error()))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		r.log.Warn("engine answered a job with a failure status",
			"job", job.Job, "model", job.Model, "status", resp.Status)
		emit(errEvent(job, "engine returned "+resp.Status))
		return
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		r.runJSON(job, resp, emit)
		return
	}
	r.runSSE(ctx, job, resp, emit)
}

// engineBody builds the engine request from the job: the client's
// body (ChatRequest re-emits every unknown field verbatim) plus the
// two fields the gateway owns — model (resolved before dispatch) and
// stream, forced true because the beadle needs deltas to emit, even
// for a client that asked for one JSON body (the gateway buffers).
func engineBody(job *protocol.JobStart) ([]byte, error) {
	b, err := json.Marshal(job.Request)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, err
	}
	model, err := json.Marshal(job.Model)
	if err != nil {
		return nil, err
	}
	fields["model"] = model
	fields["stream"] = json.RawMessage("true")
	return json.Marshal(fields)
}

// runSSE parses the engine's SSE stream into events. OpenAI's shape:
// data: {chunk} lines ending in data: [DONE]. The stream's own error
// payloads (data: {"error": …}) fail the job; EOF without [DONE] is
// an engine death mid-stream, not a completion.
func (r *Runner) runSSE(ctx context.Context, job *protocol.JobStart, resp *http.Response, emit func(protocol.Message)) {
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxEvent)

	finish := ""
	var usage protocol.UsageReport
	for sc.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue // event names, comments, blank lines
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 {
			continue
		}
		if string(payload) == "[DONE]" {
			if finish == "" {
				finish = "stop"
			}
			emit(&protocol.StreamDone{Job: job.Job, FinishReason: finish, UsageReport: usage})
			return
		}
		var c engineChunk
		if err := json.Unmarshal(payload, &c); err != nil {
			emit(errEvent(job, "bad engine chunk: "+err.Error()))
			return
		}
		if c.Error != nil {
			emit(errEvent(job, "engine error: "+c.Error.Message))
			return
		}
		for i := range c.Choices {
			if c.Choices[i].FinishReason != nil {
				finish = *c.Choices[i].FinishReason
			}
			r.emitDeltas(job, &c.Choices[i].Delta, emit)
		}
		if c.Usage != nil {
			usage = protocol.UsageReport{
				PromptTokens: c.Usage.PromptTokens,
				OutputTokens: c.Usage.CompletionTokens,
			}
		}
	}
	if err := sc.Err(); err != nil {
		if ctx.Err() != nil {
			return
		}
		emit(errEvent(job, "engine stream failed: "+err.Error()))
		return
	}
	// EOF without [DONE]: the engine died mid-stream.
	emit(errEvent(job, "engine closed the stream without [DONE]"))
}

// runJSON handles an engine that answered one JSON body instead of
// SSE (a nonconforming engine, or one that ignored stream:true):
// one delta with the whole text, then done.
func (r *Runner) runJSON(job *protocol.JobStart, resp *http.Response, emit func(protocol.Message)) {
	var body struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxEvent)).Decode(&body); err != nil {
		emit(errEvent(job, "bad engine response: "+err.Error()))
		return
	}
	finish := "stop"
	var usage protocol.UsageReport
	if len(body.Choices) > 0 {
		d := protocol.StreamDelta{
			Job:       job.Job,
			Text:      body.Choices[0].Message.Content,
			Reasoning: body.Choices[0].Message.Reasoning,
		}
		if d.Text != "" || d.Reasoning != "" {
			emit(&d)
		}
		if body.Choices[0].FinishReason != "" {
			finish = body.Choices[0].FinishReason
		}
	}
	if body.Usage != nil {
		usage = protocol.UsageReport{
			PromptTokens: body.Usage.PromptTokens,
			OutputTokens: body.Usage.CompletionTokens,
		}
	}
	emit(&protocol.StreamDone{Job: job.Job, FinishReason: finish, UsageReport: usage})
}

// emitDeltas turns one engine delta into events: text and reasoning
// each carry their own field; a tool_calls array becomes one event
// per fragment, raw (the doc leaves the shape unspecified; the relay
// passes fragments through, and phase 0 engines do not emit them).
func (r *Runner) emitDeltas(job *protocol.JobStart, d *engineDelta, emit func(protocol.Message)) {
	if d.Content != "" {
		emit(&protocol.StreamDelta{Job: job.Job, Text: d.Content})
	}
	if d.Reasoning != "" {
		emit(&protocol.StreamDelta{Job: job.Job, Reasoning: d.Reasoning})
	}
	for _, frag := range d.ToolCalls {
		emit(&protocol.StreamDelta{Job: job.Job, ToolCall: frag})
	}
}

// engineChunk is the part of an SSE payload the runner reads.
type engineChunk struct {
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Choices []struct {
		Delta        engineDelta `json:"delta"`
		FinishReason *string     `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// engineDelta is one delta object. ToolCalls stays raw — fragments,
// not whole calls.
type engineDelta struct {
	Content   string            `json:"content"`
	Reasoning string            `json:"reasoning_content"`
	ToolCalls []json.RawMessage `json:"tool_calls"`
}

// errEvent is stream.error's shape: job-level, engine_error — the
// session stays open, the job fails (§7).
func errEvent(job *protocol.JobStart, message string) *protocol.StreamError {
	return &protocol.StreamError{
		Job:     job.Job,
		Code:    protocol.CodeEngineError,
		Message: message,
	}
}
