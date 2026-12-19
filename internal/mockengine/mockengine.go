// Package mockengine is a stub llama-server for development and
// tests: the OpenAI-compatible surface the beadle's engine
// supervisor consumes, small enough to hold in your head. It serves
// the endpoints the supervisor probes (/health, /slots, /version,
// /v1/models) and the chat-completions call the self-benchmark
// makes, streaming included, so the job-serving subissue can build
// on it too. The e2e mock lane (umbrella #1, E2E section) reuses
// this package as its engine stand-in.
//
// Two toggles inject the failures the supervisor exists to catch:
// SetHealthy breaks the shallow probe; SetGenerating leaves /health
// green while generation fails — the failure the self-benchmark
// exists to catch, not the probe.
package mockengine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Model is one served model: the id chat-completions requests name,
// and the slot count a real llama-server would carry for it
// (--parallel).
type Model struct {
	ID       string
	Parallel int
}

// Config tunes an Engine. The zero-value Models list is useless on
// purpose — New rejects it: an engine serving nothing cannot answer
// the supervisor's benchmark.
type Config struct {
	Models []Model

	// Version is what GET /version reports — the engine's own
	// self-report the supervisor's advertisement carries (#83). Zero
	// serves no /version at all (404), so tests can exercise the
	// no-answer fallback too.
	Version string

	// TokenDelay paces generation: one delay per output token,
	// streamed and whole alike. Zero generates instantly, which is
	// fine for protocol tests; a small nonzero value makes the
	// supervisor's self-benchmark measure a real rate instead of
	// dividing by microseconds. Tests that re-pace a running engine
	// use SetTokenDelay — the contention probe's injectable
	// time-to-first-token.
	TokenDelay time.Duration

	// Literal, when non-empty, is the exact text every completion
	// answers with — one chunk when streaming. The RAM-only canary
	// test (#23) sets it: a unique marker the mock could never
	// produce by echoing the prompt, so the response path carries
	// its own string to hunt for. Zero keeps the token stream.
	Literal string
}

// defaultMaxTokens is what the mock answers when a request leaves
// max_tokens unset (the supervisor's benchmark always sets it).
const defaultMaxTokens = 16

// tokenText is the one "token" the mock generates. Consumers count
// tokens from the response's usage, not from this string.
const tokenText = "mock"

// Stats reports the generation counters the e2e lane asserts on:
// generations started, and streams abandoned mid-generation by a
// client walking away — the engine-side proof that a job.cancel
// propagated all the way through the beadle's HTTP request.
type Stats struct {
	Started  int64
	Canceled int64
}

// Engine is the stub server. Create with New; serve Handler; flip
// health and generation with SetHealthy and SetGenerating. The
// toggles are atomics the handlers read per request, so any
// goroutine may flip them.
type Engine struct {
	cfg        Config
	version    atomic.Pointer[string] // the /version self-report (see SetVersion)
	healthy    atomic.Bool
	generating atomic.Bool
	started    atomic.Int64
	canceled   atomic.Int64
	// Config.TokenDelay, mutable per request (see SetTokenDelay)
	tokenDelay atomic.Int64
	slotsBusy  atomic.Int64 // slots reported busy (see SetSlotsBusy)
}

// New builds an Engine serving cfg's models, healthy and generating.
func New(cfg Config) (*Engine, error) {
	if len(cfg.Models) == 0 {
		return nil, fmt.Errorf("mockengine: no models configured")
	}
	for _, m := range cfg.Models {
		if m.ID == "" {
			return nil, fmt.Errorf("mockengine: model with empty id")
		}
	}
	e := &Engine{cfg: cfg}
	if e.cfg.Version != "" {
		e.version.Store(&e.cfg.Version)
	}
	e.healthy.Store(true)
	e.generating.Store(true)
	e.tokenDelay.Store(int64(cfg.TokenDelay))
	return e, nil
}

// SetHealthy flips /health between ok and 503 — the shallow-probe
// failure injection.
func (e *Engine) SetHealthy(ok bool) { e.healthy.Store(ok) }

// SetTokenDelay re-paces generation after New — the
// time-to-first-token injection the contention probe's tests use
// (a baseline learned at one pace, a collapse at another, recovery
// back at the first). Any goroutine may call it; handlers read the
// current pace per request.
func (e *Engine) SetTokenDelay(d time.Duration) { e.tokenDelay.Store(int64(d)) }

// SetSlotsBusy marks the first n slots busy in /slots — the loaded
// engine's shape. Zero (the default) reports every slot free. The
// contention probe reads the count and stays off busy slots, so its
// own queue wait never reads as foreign load.
func (e *Engine) SetSlotsBusy(n int) { e.slotsBusy.Store(int64(n)) }

// SetVersion re-writes the /version self-report after New — the
// member restarted their engine at a new version (#83), and the next
// probe's advertisement moves with it. A test helper like the other
// Set toggles. Clearing the report is refused: the /version route
// dereferences the pointer per request. The route exists only when
// Config.Version was non-empty at Handler time: SetVersion cannot
// re-add one a "" config removed.
func (e *Engine) SetVersion(v string) {
	if v == "" {
		return
	}
	e.version.Store(&v)
}

// SetGenerating flips chat completions between working and failing
// while /health stays green — the deep-check failure injection: an
// engine that cannot generate is what the self-benchmark catches
// and the health probe cannot.
func (e *Engine) SetGenerating(ok bool) { e.generating.Store(ok) }

// Stats reports the generation counters (see Stats).
func (e *Engine) Stats() Stats {
	return Stats{Started: e.started.Load(), Canceled: e.canceled.Load()}
}

// Handler returns the engine's HTTP surface, llama-server's shapes:
//
//	GET  /health               the device object (or 503):
//	                           {"status":"ok","device":{"name":"cpu",
//	                            "backend":"cpu"}}
//	GET  /slots                [{"id":0,"is_processing":false},…]
//	GET  /version              {"version":"…"} — the self-report #83
//	                           probes; Config.Version "" removes the route
//	GET  /v1/models            the OpenAI model list
//	POST /v1/chat/completions  an OpenAI completion, stream and whole,
//	                           with logprobs when asked (#91)
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", e.handleHealth)
	mux.HandleFunc("GET /slots", e.handleSlots)
	if e.cfg.Version != "" {
		mux.HandleFunc("GET /version", e.handleVersion)
	}
	mux.HandleFunc("GET /v1/models", e.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", e.handleChat)
	return mux
}

// handleVersion is the self-report (#83): the engine's own version,
// vLLM's shape, read through the atomic so SetVersion is safe from
// any goroutine.
func (e *Engine) handleVersion(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"version": *e.version.Load()})
}

// handleHealth is the shallow probe's target: 200 while SetHealthy
// says so. llama-server answers 200 once the model is loaded; the
// mock has no load time to simulate, so the toggle is the whole
// behavior. The body also carries the engine's own device report
// — the beadle's advertisement prefers it for gpu.name/backend
// (§3: as the engine really runs them; real llama-server offers no
// report yet, which leaves the OS probe to label). The mock is a
// CPU engine and says so.
func (e *Engine) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if !e.healthy.Load() {
		writeError(w, http.StatusServiceUnavailable, "engine_error",
			"mockengine: health disabled (injected failure)")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Status string `json:"status"`
		Device device `json:"device"`
	}{Status: "ok", Device: cpuDevice})
}

// device is the engine's self-report: what it runs on. gpu.Device's
// wire shape, on the engine surface.
type device struct {
	Name    string `json:"name"`
	Backend string `json:"backend"`
}

// cpuDevice is the mock's truth: it generates on the CPU.
var cpuDevice = device{Name: "cpu", Backend: "cpu"}

// slot is one entry of GET /slots — llama-server's shape, trimmed to
// the field the supervisor counts. is_processing false means the
// slot's KV cache is free.
type slot struct {
	ID           int  `json:"id"`
	IsProcessing bool `json:"is_processing"`
}

// handleSlots reports the engine's slots. The mock does not run
// jobs, so every slot reads free by default — the count a healthy,
// idle engine honestly reports. SetSlotsBusy marks slots busy for
// the tests that need a loaded engine's shape (the contention
// probe's "off the serving slots" rule).
func (e *Engine) handleSlots(w http.ResponseWriter, _ *http.Request) {
	total := 0
	for _, m := range e.cfg.Models {
		total += m.Parallel
	}
	busy := int(e.slotsBusy.Load())
	if busy > total {
		busy = total
	}
	slots := make([]slot, total)
	for i := range slots {
		slots[i] = slot{ID: i, IsProcessing: i < busy}
	}
	writeJSON(w, http.StatusOK, slots)
}

// modelData is one entry of the OpenAI model list.
type modelData struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

func (e *Engine) handleModels(w http.ResponseWriter, _ *http.Request) {
	data := make([]modelData, 0, len(e.cfg.Models))
	for _, m := range e.cfg.Models {
		data = append(
			data,
			modelData{ID: m.ID, Object: "model", OwnedBy: "mockengine"},
		)
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// chatRequest is the request half the mock reads: which model, the
// prompt, the cap, the wire mode, and the logprobs ask the capture
// paths make (#91). Every other field of an OpenAI body
// (temperature, stop, tools, …) is ignored — the mock generates the
// same tokens regardless, which is the contract the benchmark
// needs.
type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Stream      bool          `json:"stream"`
	Logprobs    bool          `json:"logprobs"`
	TopLogprobs int           `json:"top_logprobs"`
}

// chatMessage is one entry of the request's message list. Content is
// a plain string here: the mock's requests are the small, text-only
// ones the benchmark sends.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// modelByID returns the served model with that id, or nil.
func (e *Engine) modelByID(id string) *Model {
	for i := range e.cfg.Models {
		if e.cfg.Models[i].ID == id {
			return &e.cfg.Models[i]
		}
	}
	return nil
}

func (e *Engine) handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error",
			"mockengine: body is not a chat request")
		return
	}
	if e.modelByID(req.Model) == nil {
		writeError(w, http.StatusNotFound, "invalid_request_error",
			"mockengine: unknown model "+req.Model)
		return
	}
	if !e.generating.Load() {
		writeError(w, http.StatusInternalServerError, "engine_error",
			"mockengine: generation disabled (injected failure)")
		return
	}
	tokens := req.MaxTokens
	if tokens <= 0 {
		tokens = defaultMaxTokens
	}
	// A literal reply (#23) is one chunk: the whole text, finish,
	// usage, [DONE]. Usage reports one completion token — the honest
	// count for text the config fixed.
	if e.cfg.Literal != "" {
		tokens = 1
	}
	e.started.Add(1)
	if req.Stream {
		e.streamCompletion(w, r, req, tokens)
		return
	}
	e.writeCompletion(w, req, tokens)
}

// completionBody is the OpenAI chat.completion shape — the fields
// the supervisor reads (usage) plus the ones a client would want.
type completionBody struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   usage              `json:"usage"`
}

type completionChoice struct {
	Index        int              `json:"index"`
	Message      assistantMessage `json:"message"`
	FinishReason string           `json:"finish_reason"`
	Logprobs     *choiceLogprobs  `json:"logprobs,omitempty"`
}

// choiceLogprobs is the OpenAI logprobs object of one choice —
// served whole-completion only, the shape the challenge runner
// reads (#91). A streaming request that also asks for logprobs gets
// plain deltas: the stream path does not build captures, and the
// challenge surface is whole-body by contract.
type choiceLogprobs struct {
	Content []contentToken `json:"content"`
}

// contentToken is one generated token's entry: the token text, its
// logprob, and the alternatives the request's top_logprobs asked
// for. The values are a fixed series (see tokenLogprob), so a test
// can assert exact captures and a changed engine answers a changed
// profile — the property the challenge rung verifies.
type contentToken struct {
	Token       string     `json:"token"`
	Logprob     float64    `json:"logprob"`
	TopLogprobs []altToken `json:"top_logprobs,omitempty"`
}

// altToken is one alternative in an entry's top_logprobs list.
type altToken struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

// tokenLogprob is the mock's deterministic capture series: token i
// scores -0.1*(1 + i mod 7), cycling through seven values. The
// alternatives trail their token by half a nat each — ordered, so
// a capture reads as a real engine's.
func tokenLogprob(i int) float64 { return -0.1 * float64(1+i%7) }

// buildLogprobs assembles the capture for a completion of n tokens
// with the request's top_logprobs count.
func buildLogprobs(n, topK int) *choiceLogprobs {
	if n <= 0 {
		n = 1
	}
	content := make([]contentToken, n)
	for i := range content {
		t := contentToken{
			Token:   fmt.Sprintf("tok%d", i),
			Logprob: tokenLogprob(i),
		}
		for j := 0; j < topK; j++ {
			t.TopLogprobs = append(t.TopLogprobs, altToken{
				Token:   fmt.Sprintf("alt%d", j),
				Logprob: tokenLogprob(i) - 0.5*float64(j+1),
			})
		}
		content[i] = t
	}
	return &choiceLogprobs{Content: content}
}

type assistantMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// usage is the OpenAI token count: prompt_tokens and
// completion_tokens — the engine-side names, not the guild
// protocol's (prompt_tokens/output_tokens); the beadle translates
// at the boundary.
type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// writeCompletion answers one whole (non-streaming) completion. The
// supervisor's benchmark uses this mode on purpose: the response
// arrives complete, usage.completion_tokens gives the exact count,
// and the caller's stopwatch gives the rate — no SSE parsing, no
// chunk-counting approximation. The challenge runner reads it too
// (#91): a request that asked for logprobs gets the capture on
// every choice.
func (e *Engine) writeCompletion(
	w http.ResponseWriter,
	req chatRequest,
	tokens int,
) {
	if delay := time.Duration(e.tokenDelay.Load()); delay > 0 {
		time.Sleep(delay * time.Duration(tokens))
	}
	choice := completionChoice{
		Message: assistantMessage{
			Role:    "assistant",
			Content: e.content(tokens),
		},
		FinishReason: "stop",
	}
	if req.Logprobs {
		choice.Logprobs = buildLogprobs(tokens, req.TopLogprobs)
	}
	writeJSON(w, http.StatusOK, completionBody{
		ID:      "chatcmpl-" + req.Model,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []completionChoice{choice},
		Usage: usage{
			PromptTokens:     promptTokens(req),
			CompletionTokens: tokens,
		},
	})
}

// streamChunk is one SSE data chunk of a streaming completion.
type streamChunk struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []streamChoice `json:"choices"`
	Usage   *usage         `json:"usage,omitempty"`
}

type streamChoice struct {
	Index        int              `json:"index"`
	Delta        assistantMessage `json:"delta"`
	FinishReason string           `json:"finish_reason,omitempty"`
}

// streamCompletion answers one streaming completion on OpenAI's SSE
// wire: a delta chunk per token (the last carries finish_reason), a
// usage-only chunk, then [DONE]. Job serving — a later subissue —
// relays this shape; the benchmark does not use it, but the mock
// speaks it so that subissue inherits a tested engine, not a stub.
// A client that disconnects mid-stream stops the stream: the write
// side notices through the request context (bounded tokens or not,
// nobody writes to a dead connection on purpose).
func (e *Engine) streamCompletion(
	w http.ResponseWriter,
	r *http.Request,
	req chatRequest,
	tokens int,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "engine_error",
			"mockengine: streaming unsupported by this connection")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for i := 0; i < tokens; i++ {
		if err := r.Context().Err(); err != nil {
			e.canceled.Add(1)
			return
		}
		chunk := streamChunk{
			ID: "chatcmpl-" + req.Model, Object: "chat.completion.chunk",
			Created: time.Now().Unix(), Model: req.Model,
			Choices: []streamChoice{
				{
					Delta: assistantMessage{
						Role:    "assistant",
						Content: e.chunkText(),
					},
				},
			},
		}
		if i == tokens-1 {
			chunk.Choices[0].FinishReason = "stop"
		}
		writeSSE(w, chunk)
		flusher.Flush()
		if delay := time.Duration(e.tokenDelay.Load()); delay > 0 {
			time.Sleep(delay)
		}
	}
	writeSSE(w, streamChunk{
		ID: "chatcmpl-" + req.Model, Object: "chat.completion.chunk",
		Created: time.Now().Unix(), Model: req.Model,
		Choices: []streamChoice{},
		Usage: &usage{
			PromptTokens:     promptTokens(req),
			CompletionTokens: tokens,
		},
	})
	flusher.Flush()
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// chunkText is one streamed delta's content: the configured
// literal in its single chunk (handleChat collapses a literal reply
// to one token), or the per-chunk token.
func (e *Engine) chunkText() string {
	if e.cfg.Literal != "" {
		return e.cfg.Literal
	}
	return tokenText
}

// content is the generated text of a whole completion: the
// configured literal or tokens count of tokenText.
func (e *Engine) content(tokens int) string {
	if e.cfg.Literal != "" {
		return e.cfg.Literal
	}
	return strings.TrimSpace(strings.Repeat(tokenText+" ", tokens))
}

// promptTokens counts the prompt roughly — chars over four, one
// minimum. The benchmark divides by output tokens; this field only
// needs to be plausible.
func promptTokens(req chatRequest) int {
	chars := 0
	for _, m := range req.Messages {
		chars += len(m.Role) + len(m.Content)
	}
	if chars < 4 {
		return 1
	}
	return chars / 4
}

// writeJSON emits one JSON body with its status.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// writeSSE emits one SSE data chunk.
func writeSSE(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
}

// errorBody is OpenAI's error shape.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

func writeError(w http.ResponseWriter, code int, typ, msg string) {
	writeJSON(w, code, errorBody{Error: errorDetail{Message: msg, Type: typ}})
}
