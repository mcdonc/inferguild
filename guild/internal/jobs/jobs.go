// Package jobs executes guildhall jobs against the local engine:
// one OpenAI chat-completions request per job.start, the engine's
// SSE output normalized into protocol stream events — the daemon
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
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/mdns"
	"github.com/mcdonc/inferguild/protocol"
)

// maxEvent bounds one SSE line: a content chunk carries at most a
// few hundred tokens, and 1 MiB is the hub's default read limit
// (protocol.MaxFrameBytes — an implementation default the three
// call sites share).
const maxEvent = protocol.MaxFrameBytes

// Config tunes a Runner. The zero value is completed in New.
type Config struct {
	// Resolve maps a job's model to the engine base URL serving it
	// — the engine supervisor's endpoints (engine.EngineURL). A
	// model with no endpoint fails its job: the guildhall routed on
	// an advertisement this daemon no longer backs.
	Resolve func(model string) (baseURL string, ok bool)

	// Key returns the credential the engine serving model demands
	// (#153), or "" for none. Optional: a nil Key — or an empty
	// answer — sends no Authorization header, so an engine that takes
	// no credential is unaffected. The key is transport detail,
	// stamped on the engine request and nothing else.
	Key func(model string) string

	// default: no timeout — generation is long; cancellation is ctx's job
	Client *http.Client
	Now    func() time.Time
	Log    *slog.Logger // default: discard (main installs one)
}

// Runner executes jobs. Use it as a dial.Config Jobs callback:
//
//	dial.Config{Jobs: jobs.New(cfg).Run}
type Runner struct {
	cfg Config
	log *slog.Logger
}

// noRedirect refuses a redirect on the job's engine call: an
// engine is a fixed process, named by the config's url, and a
// redirect means the url is wrong or a proxy fronts it. Following
// one would carry the member's credential to an endpoint nobody
// configured.
func noRedirect(
	req *http.Request, _ []*http.Request,
) error {
	return fmt.Errorf(
		"the engine answered a redirect to %s — a job is sent to "+
			"the engine the config names, and nowhere else", req.URL)
}

// New builds a Runner, completing cfg's zero fields.
func New(cfg Config) *Runner {
	if cfg.Client == nil {
		// #522: the engine's url may carry an mDNS host; the job's
		// dialer resolves it over the LAN before the system resolver
		// gets it.
		cfg.Client = &http.Client{
			CheckRedirect: noRedirect,
			Transport:     mdns.Transport(),
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Runner{cfg: cfg, log: cfg.Log}
}

// Run executes one job against the engine and emits its stream
// events: stream.delta per engine delta (text, reasoning, tool-call
// fragments), then exactly one terminal — stream.done after [DONE],
// or stream.error when the engine failed. The engine's 429 is the
// one exception: its own admission backpressure, not a failure,
// answered as §7's job.reject {"reason": "overloaded"} for the
// gateway to reroute (#379) — a terminal, but not a stream event.
// Emitted messages carry
// their job id but no envelope: the session stamps mid/ts on send
// (the Config.Capacity pattern — a caller's cached frame is never
// mutated, two jobs never share a mid).
//
// A ctx that ends before the stream does emits nothing further —
// job.cancel's §5 discipline (a cancelled job needs neither done nor
// error).
//
// The log carries one line before the job and one after it (#416):
// "job started" when the run begins, carrying the job id and the
// model, then the outcome — "job finished" with the finish reason,
// "job failed" with the error code and message, or "job cancelled"
// when §5's silence claimed the job. Each outcome line adds the
// elapsed time. The engine's 429 answers with its own Warn and the
// job's reject frame, not an outcome line of its own.
func (r *Runner) Run(
	ctx context.Context,
	job *protocol.JobStart,
	emit func(protocol.Message),
) {
	start := r.cfg.Now()
	r.log.Info("job started", "job", job.Job, "model", job.Model)
	// The terminal frame — stream.done, stream.error, or the 429
	// path's reject — carries the outcome. The flag tells the defer
	// below the job reached one, so a cancelled job (no terminal,
	// §5) gets its own line instead. emit runs only on Run's own
	// goroutine — the session calls the runner inline and nothing
	// retains the wrapper — so the flag needs no lock.
	var terminal bool
	say := emit
	emit = func(m protocol.Message) {
		switch t := m.(type) {
		case *protocol.StreamDone:
			terminal = true
			r.log.Info("job finished",
				"job", job.Job, "model", job.Model,
				"finish", t.FinishReason,
				"elapsed",
				r.cfg.Now().Sub(start).Round(time.Millisecond))
		case *protocol.StreamError:
			terminal = true
			r.log.Warn("job failed",
				"job", job.Job, "model", job.Model,
				"code", t.Code, "err", t.Message,
				"elapsed",
				r.cfg.Now().Sub(start).Round(time.Millisecond))
		case *protocol.JobReject:
			// The 429 path warns on its own; the frame is the
			// job's terminal either way.
			terminal = true
		}
		say(m)
	}
	defer func() {
		if !terminal && ctx.Err() != nil {
			// job.cancel and the session's death both end the
			// context; the cause travels as the attribute.
			r.log.Info("job cancelled",
				"job", job.Job, "model", job.Model,
				"err", ctx.Err(),
				"elapsed",
				r.cfg.Now().Sub(start).Round(time.Millisecond))
		}
	}()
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
	stampEngineKey(req, r.cfg.Key, job.Model)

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
		if resp.StatusCode == http.StatusTooManyRequests {
			// The engine's 429 is its own admission refusal — all slots
			// busy, often with the member's local traffic (the gate
			// counts guild work only). It is the same race §7 defines
			// for the daemon's own gate: the honest answer is the
			// overloaded reject, which the gateway reroutes and #276's
			// ratio counts as the node's confession — not a job
			// failure the client would see as a 502. Only the 429:
			// every other status is a failure (#379).
			r.log.Warn("engine answered a job 429 — rejected as overloaded",
				"job", job.Job, "model", job.Model)
			emit(&protocol.JobReject{
				Job:    job.Job,
				Reason: protocol.CodeOverloaded,
			})
			return
		}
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

// stampEngineKey sets the engine's Authorization header when the
// model's engine demands a credential (#153). A nil Key resolver or
// an empty answer leaves the request unauthenticated.
func stampEngineKey(
	req *http.Request, key func(model string) string, model string,
) {
	if key == nil {
		return
	}
	k := key(model)
	if k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
}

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

func (r *Runner) runSSE(
	ctx context.Context,
	job *protocol.JobStart,
	resp *http.Response,
	emit func(protocol.Message),
) {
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
			emit(
				&protocol.StreamDone{
					Job:          job.Job,
					FinishReason: finish,
					UsageReport:  usage,
				},
			)
			return
		}
		var c engineChunk
		if err := json.Unmarshal(payload, &c); err != nil {
			emit(errEvent(job, "bad engine chunk: "+err.Error()))
			return
		}
		if c.Error != nil {
			emit(errEvent(job, "engine error: "+errorText(*c.Error)))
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
			if c.Usage.PromptTokensDetails != nil {
				usage.CachedPromptTokens = c.Usage.PromptTokensDetails.CachedTokens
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

func (r *Runner) runJSON(
	job *protocol.JobStart,
	resp *http.Response,
	emit func(protocol.Message),
) {
	var body struct {
		// The in-band error shape: the SSE lane's engineChunk.Error,
		// with the JSON lane's twin. An OpenAI-compatible engine that
		// fails after a 200 answers with an error object in the body
		// (the compat shims' shape), and some shims answer with a bare
		// string. Both outrank the choices: a job the engine says
		// failed is stream.error, never a clean empty completion
		// billed as success. Raw keeps every shape readable; a null or
		// absent field decodes to nil and is not an error.
		Error   *json.RawMessage `json:"error"`
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(
		io.LimitReader(resp.Body, maxEvent),
	).Decode(&body); err != nil {
		emit(errEvent(job, "bad engine response: "+err.Error()))
		return
	}
	if raw := body.Error; raw != nil {
		emit(errEvent(job, "engine error: "+errorText(*raw)))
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
		if body.Usage.PromptTokensDetails != nil {
			usage.CachedPromptTokens = body.Usage.PromptTokensDetails.CachedTokens
		}
	}
	emit(
		&protocol.StreamDone{
			Job:          job.Job,
			FinishReason: finish,
			UsageReport:  usage,
		},
	)
}

func (r *Runner) emitDeltas(
	job *protocol.JobStart,
	d *engineDelta,
	emit func(protocol.Message),
) {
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

// errorText renders one in-band error body for stream.error's
// message: the object's message field when it has one, the string
// itself for a bare string, the raw JSON otherwise — an unknown
// shape stays legible instead of a decode error.
func errorText(raw json.RawMessage) string {
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// engineChunk is the part of an SSE payload the runner reads.
type engineChunk struct {
	// Error is the in-band error shape — runJSON's Error, with this
	// lane's twin: an object, a bare string, any legible JSON. Raw
	// keeps every shape decodable; null and absent decode to nil.
	Error   *json.RawMessage `json:"error"`
	Choices []struct {
		Delta        engineDelta `json:"delta"`
		FinishReason *string     `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
}

// engineDelta is one delta object. ToolCalls stays raw — fragments,
// not whole calls.
type engineDelta struct {
	Content   string            `json:"content"`
	Reasoning string            `json:"reasoning_content"`
	ToolCalls []json.RawMessage `json:"tool_calls"`
}

func errEvent(job *protocol.JobStart, message string) *protocol.StreamError {
	return &protocol.StreamError{
		Job:     job.Job,
		Code:    protocol.CodeEngineError,
		Message: message,
	}
}
