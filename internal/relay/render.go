package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// The client-facing OpenAI shapes. They live here, not in protocol/:
// the guild's own contract is the normalized stream events, and this
// is the edge codec (DESIGN: "a guild is a provider" — the mapping
// is one-to-one, the code is not shared).
type sseDelta struct {
	Role             string            `json:"role,omitempty"`
	Content          string            `json:"content,omitempty"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ToolCalls        []json.RawMessage `json:"tool_calls,omitempty"`
}

type sseChoice struct {
	Index        int      `json:"index"`
	Delta        sseDelta `json:"delta"`
	FinishReason *string  `json:"finish_reason"`
}

type sseChunk struct {
	ID      string      `json:"id"`
	Object  string      `json:"object"`
	Created int64       `json:"created"`
	Model   string      `json:"model"`
	Choices []sseChoice `json:"choices"`
	Usage   *Usage      `json:"usage,omitempty"`
}

// Usage is the client-facing token count. #33: the numbers are
// the gateway's own (usageOf); the node's report never maps here.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// message is the non-streaming choice payload.
type message struct {
	Role             string            `json:"role"`
	Content          string            `json:"content"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ToolCalls        []json.RawMessage `json:"tool_calls,omitempty"`
}

type completionChoice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

type completionResponse struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []completionChoice `json:"choices"`
	Usage   Usage              `json:"usage"`
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

// writeHTTPError answers one OpenAI-shaped error before any stream
// bytes were sent. Status mapping (client contract, not §7's codes):
// 400 invalid_request_error (bad body), 404 model_not_found, 405
// method, 413 too large, 502 engine_error (a node failed the job),
// 503 overloaded (dispatch could not place the job), 503
// model_unavailable (the serving node is restarting — #317).
func writeHTTPError(w http.ResponseWriter, status int, typ, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).
		Encode(errorBody{Error: errorDetail{Message: msg, Type: typ, Code: code}})
}

// statusFor maps a §7 code from a stream.error to the client-facing
// HTTP status for the pre-stream failure path. model_unavailable is
// the retryable 503 it is at pick time (#317): the model is served,
// its server is temporarily unavailable — not the 404 that means
// "never."
func statusFor(code string) int {
	switch code {
	case protocol.CodeOverloaded:
		return http.StatusServiceUnavailable
	case protocol.CodeModelUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusBadGateway
	}
}

// renderStream renders one job's events to the client as SSE
// (chat.completion.chunk frames on text/event-stream). Headers wait
// for the first event: a failure before any output deserves a real
// HTTP status, not an error event inside a 200.
func (r *Relay) renderStream(
	ctx context.Context,
	w http.ResponseWriter,
	j *job,
	respID string,
	created int64,
	model string,
) outcome {
	st := &sseState{}
	// A job has a wall-clock bound: a node that never answers must not
	// pin this handler until the client gives up (Config.JobTimeout).
	deadline := time.NewTimer(r.cfg.JobTimeout)
	defer deadline.Stop()
	for {
		select {
		case m := <-j.ch:
			out, done := r.streamEvent(w, st, j, m, respID, created, model)
			if done {
				return out
			}
		case <-j.dead:
			return r.jobDead(w, st, j)
		case <-deadline.C:
			r.log.Warn("chat job timed out", "job", j.id, "node", j.nodeID,
				"timeout", r.cfg.JobTimeout)
			j.kill("job timed out after " + r.cfg.JobTimeout.String())
			r.answerThenCancel(w, st, j)
			return outcomeError
		case <-ctx.Done():
			return r.clientGone(j, nil)
		}
	}
}

// answerThenCancel writes the client's failure answer first, then
// cancels the job at its node from a goroutine: the cancel's write
// has no deadline of its own, and a node that stopped reading after
// accepting the job (the hostile-daemon shape) must not delay the
// answer the client already earned.
func (r *Relay) answerThenCancel(w http.ResponseWriter, st *sseState, j *job) {
	r.unregister(j)
	reason := ""
	if p := j.reason.Load(); p != nil {
		reason = *p
	}
	if streamOpen(st) {
		_ = writeRaw(w, sseErrorLine(protocol.CodeInternal, reason))
	} else {
		writeHTTPError(w, statusFor(protocol.CodeInternal), "server_error",
			protocol.CodeInternal, reason)
	}
	go r.cancelAtNode(j)
	r.meterTerminal(j, nil)
}

// jobDead renders one job's no-event failure (node death, overflow,
// timeout): its reason to the client — an SSE error event once the
// stream began, a real HTTP status before — and outcomeError.
func (r *Relay) jobDead(w http.ResponseWriter, st *sseState, j *job) outcome {
	r.unregister(j)
	reason := "serving node disconnected"
	if p := j.reason.Load(); p != nil && *p != "" {
		reason = *p
	}
	if streamOpen(st) {
		_ = writeRaw(w, sseErrorLine(protocol.CodeInternal, reason))
	} else {
		writeHTTPError(w, statusFor(protocol.CodeInternal), "server_error",
			protocol.CodeInternal, reason)
	}
	r.meterTerminal(j, nil)
	return outcomeError
}

// streamEvent renders one node event as SSE frames. The second
// return value reports whether the job ended (a terminal event or a
// write failure); a delta returns (outcomeNone, false) and the
// caller keeps reading. wrote tracks whether the SSE response began
// (headers + role chunk) — after that, failures travel as SSE error
// events; before it, they are honest HTTP statuses.
func (r *Relay) streamEvent(
	w http.ResponseWriter,
	st *sseState,
	j *job,
	m protocol.Message,
	respID string,
	created int64,
	model string,
) (outcome, bool) {
	switch ev := m.(type) {
	case *protocol.StreamDelta:
		if err := r.openStream(w, st, respID, created, model); err != nil {
			return r.clientGone(j, nil), true
		}
		if err := r.writeChunk(w, sseChunk{
			ID: respID, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []sseChoice{{Index: 0, Delta: deltaOf(ev)}},
		}); err != nil {
			return r.clientGone(j, nil), true
		}
		j.meter.deliver(ev) // delivered, not generated: the write succeeded
		return outcomeNone, false

	case *protocol.StreamDone:
		if err := r.openStream(w, st, respID, created, model); err != nil {
			return r.clientGone(j, &ev.UsageReport), true
		}
		finish := ev.FinishReason
		if finish == "" {
			finish = "stop"
		}
		if err := r.writeChunk(w, sseChunk{
			ID: respID, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []sseChoice{{Index: 0, Delta: sseDelta{}, FinishReason: &finish}},
		}); err != nil {
			return r.clientGone(j, &ev.UsageReport), true
		}
		u := usageOf(j.meter.prompt, j.meter.outputTokens())
		if err := r.writeChunk(w, sseChunk{
			ID: respID, Object: "chat.completion.chunk", Created: created, Model: model,
			Choices: []sseChoice{}, Usage: &u,
		}); err != nil {
			return r.clientGone(j, &ev.UsageReport), true
		}
		if err := writeRaw(w, "data: [DONE]\n\n"); err != nil {
			return r.clientGone(j, &ev.UsageReport), true
		}
		r.unregister(j)
		r.meterTerminal(j, &ev.UsageReport)
		r.log.Info("chat job done", "job", j.id, "node", j.nodeID,
			"prompt_tokens", j.meter.prompt, "output_tokens", j.meter.outputTokens(),
			"node_prompt_tokens", ev.UsageReport.PromptTokens,
			"node_output_tokens", ev.UsageReport.OutputTokens)
		return outcomeDone, true

	case *protocol.StreamError:
		r.unregister(j)
		if streamOpen(st) {
			// Mid-stream: the client already has chunks; an error
			// event terminates the SSE response (no [DONE] — the
			// stream did not complete).
			_ = writeRaw(w, sseErrorLine(ev.Code, ev.Message))
		} else {
			writeHTTPError(w, statusFor(ev.Code), "server_error", ev.Code, ev.Message)
		}
		r.meterTerminal(j, nil)
		r.log.Warn("chat job failed", "job", j.id, "node", j.nodeID, "code", ev.Code,
			"prompt_tokens", j.meter.prompt, "output_tokens", j.meter.outputTokens())
		return outcomeError, true

	case *protocol.JobReject:
		r.unregister(j)
		if streamOpen(st) {
			// A node that streamed and then "rejected" is lying —
			// fail, never reroute behind output already sent. The
			// output was delivered, so the row is written for what
			// reached the client (a reject carries no report).
			_ = writeRaw(w, sseErrorLine(protocol.CodeInternal,
				"node rejected a job it had begun serving"))
			r.meterTerminal(j, nil)
			return outcomeError, true
		}
		return outcomeReject, true

	default:
		return outcomeNone, false
	}
}

// deltaOf maps one node delta to the client delta shape. Tool-call
// fragments pass through raw — one fragment per delta, as the events
// carry them.
func deltaOf(ev *protocol.StreamDelta) sseDelta {
	d := sseDelta{Content: ev.Text, ReasoningContent: ev.Reasoning}
	if len(ev.ToolCall) > 0 {
		d.ToolCalls = []json.RawMessage{ev.ToolCall}
	}
	return d
}

// renderBuffered renders one job as a single JSON completion: the
// same events, accumulated — the client asked for no stream, and
// one body is what it gets. A failure mid-buffer is a clean HTTP
// error (nothing was written).
func (r *Relay) renderBuffered(
	ctx context.Context,
	w http.ResponseWriter,
	j *job,
	respID string,
	created int64,
	model string,
) outcome {
	// The buffered path accumulates the whole answer before the client
	// sees a byte: bounded in bytes (maxBufferedResponse) and in time
	// (Config.JobTimeout), the same deadline the streaming path has.
	// It never opens SSE, so st stays closed — jobDead's HTTP-status
	// branch is the only one reachable.
	st := &sseState{}
	deadline := time.NewTimer(r.cfg.JobTimeout)
	defer deadline.Stop()
	var text, reasoning []byte
	var tools []json.RawMessage
	toolBytes := 0
	for {
		select {
		case m := <-j.ch:
			switch ev := m.(type) {
			case *protocol.StreamDelta:
				j.meter.stage(ev)
				text = append(text, ev.Text...)
				reasoning = append(reasoning, ev.Reasoning...)
				if len(ev.ToolCall) > 0 {
					tools = append(tools, ev.ToolCall)
					toolBytes += len(ev.ToolCall)
				}
				if len(text)+len(reasoning)+toolBytes > maxBufferedResponse {
					r.unregister(j)
					j.kill("buffered response exceeds the relay budget")
					writeHTTPError(w, http.StatusBadGateway, "server_error",
						"response_too_large", "buffered response exceeds the relay budget")
					r.log.Warn("chat job exceeded the buffered-response budget",
						"job", j.id, "node", j.nodeID,
						"bytes", len(text)+len(reasoning)+toolBytes)
					go r.cancelAtNode(j)
					r.meterTerminal(j, nil)
					return outcomeError
				}
			case *protocol.StreamDone:
				r.unregister(j)
				finish := ev.FinishReason
				if finish == "" {
					finish = "stop"
				}
				// The body states the whole answer's count; the meter
				// commits the staged half only if the write succeeds —
				// the buffered body is all-or-nothing, and a failed
				// write delivered nothing (§5: finalize from what was
				// relayed).
				usage := usageOf(j.meter.prompt, j.meter.pendingTokens())
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				if err := json.NewEncoder(w).Encode(completionResponse{
					ID: respID, Object: "chat.completion", Created: created, Model: model,
					Choices: []completionChoice{{
						Index: 0, FinishReason: finish,
						Message: message{
							Role: "assistant", Content: string(text),
							ReasoningContent: string(reasoning),
							ToolCalls:        mergeToolCalls(tools),
						},
					}},
					Usage: usage,
				}); err != nil {
					// The client vanished mid-body: discard the staged
					// bytes (nothing was delivered), cancel at the node
					// (best effort, harmless — the node already finished),
					// and keep the report that arrived (§5: reports are
					// audit data, even on a job the client abandoned).
					return r.clientGone(j, &ev.UsageReport)
				}
				j.meter.commit()
				r.meterTerminal(j, &ev.UsageReport)
				r.log.Info("chat job done", "job", j.id, "node", j.nodeID,
					"prompt_tokens", j.meter.prompt, "output_tokens", j.meter.outputTokens(),
					"node_prompt_tokens", ev.UsageReport.PromptTokens,
					"node_output_tokens", ev.UsageReport.OutputTokens)
				return outcomeDone
			case *protocol.StreamError:
				r.unregister(j)
				writeHTTPError(w, statusFor(ev.Code), "server_error", ev.Code, ev.Message)
				r.meterTerminal(j, nil)
				r.log.Warn("chat job failed",
					"job", j.id, "node", j.nodeID, "code", ev.Code,
					"prompt_tokens", j.meter.prompt,
					"output_tokens", j.meter.outputTokens())
				return outcomeError
			case *protocol.JobReject:
				r.unregister(j)
				return outcomeReject
			}
		case <-j.dead:
			return r.jobDead(w, st, j)
		case <-deadline.C:
			r.log.Warn("chat job timed out", "job", j.id, "node", j.nodeID,
				"timeout", r.cfg.JobTimeout)
			j.kill("job timed out after " + r.cfg.JobTimeout.String())
			r.answerThenCancel(w, st, j)
			return outcomeError
		case <-ctx.Done():
			return r.clientGone(j, nil)
		}
	}
}

// mergeToolCalls joins streamed tool-call fragments into the
// non-streaming message shape: one call per index, arguments
// concatenated. Phase 0 engines do not emit tool calls; the fragments
// still merge honestly when one does.
func mergeToolCalls(frags []json.RawMessage) []json.RawMessage {
	if len(frags) == 0 {
		return nil
	}
	type call struct {
		Index    int             `json:"index"`
		ID       string          `json:"id"`
		Type     string          `json:"type"`
		Function json.RawMessage `json:"function"`
	}
	var parsed []call
	for _, f := range frags {
		var c call
		if err := json.Unmarshal(f, &c); err != nil {
			continue // a fragment that is not a call: pass the set through
		}
		parsed = append(parsed, c)
	}
	if len(parsed) == 0 {
		return frags
	}
	// Group by index; concatenate arguments inside each group.
	merged := make(map[int]*call)
	var order []int
	for i := range parsed {
		c := parsed[i]
		if m, ok := merged[c.Index]; ok {
			if len(c.ID) > 0 && m.ID == "" {
				m.ID = c.ID
			}
			if len(c.Type) > 0 && m.Type == "" {
				m.Type = c.Type
			}
			if fn, ok := concatFunction(m.Function, c.Function); ok {
				m.Function = fn
			}
			continue
		}
		cc := c
		merged[c.Index] = &cc
		order = append(order, c.Index)
	}
	out := make([]json.RawMessage, 0, len(order))
	for _, idx := range order {
		c := merged[idx]
		out = append(out, mustJSON(map[string]any{
			"index": c.Index, "id": c.ID, "type": c.Type, "function": c.Function,
		}))
	}
	return out
}

// concatFunction merges two function fragments by concatenating
// their arguments strings.
func concatFunction(a, b json.RawMessage) (json.RawMessage, bool) {
	var fa, fb struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(a, &fa); err != nil {
		return nil, false
	}
	if err := json.Unmarshal(b, &fb); err != nil {
		return nil, false
	}
	if fb.Name != "" && fa.Name == "" {
		fa.Name = fb.Name
	}
	fa.Arguments += fb.Arguments
	return mustJSON(
		map[string]any{"name": fa.Name, "arguments": fa.Arguments},
	), true
}

// mustJSON marshals or returns a null literal — render paths, where
// a marshal failure is impossible and unwritable anyway.
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// streamOpen reports whether the SSE response has begun: once the
// first chunk is out, error reporting switches from HTTP statuses to
// SSE error events. The job struct records the fact — a bool the
// render path owns, not a header read after WriteHeader (net/http
// keeps the map readable today, but a wrapping middleware or a
// future stdlib change must not decide this endpoint's behavior).
type sseState struct {
	opened bool
}

// streamOpen reports whether w's SSE response began, tracked in st.
func streamOpen(st *sseState) bool { return st.opened }

// openStream begins the SSE response (headers + the role chunk)
// once. The render path calls it before every write; the
// Content-Type header records that it happened.
func (r *Relay) openStream(
	w http.ResponseWriter,
	st *sseState,
	respID string,
	created int64,
	model string,
) error {
	if st.opened {
		return nil
	}
	st.opened = true
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	return r.writeChunk(w, sseChunk{
		ID: respID, Object: "chat.completion.chunk", Created: created, Model: model,
		Choices: []sseChoice{{Index: 0, Delta: sseDelta{Role: "assistant"}}},
	})
}

// writeChunk writes one SSE data frame and flushes.
func (r *Relay) writeChunk(w http.ResponseWriter, c sseChunk) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", b)
	if err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// writeRaw writes one raw SSE line and flushes.
func writeRaw(w http.ResponseWriter, s string) error {
	if _, err := fmt.Fprint(w, s); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// sseErrorLine builds the mid-stream error event: an error object
// and no [DONE] — the stream did not complete.
func sseErrorLine(code, msg string) string {
	b, err := json.Marshal(
		errorBody{
			Error: errorDetail{Message: msg, Type: "server_error", Code: code},
		},
	)
	if err != nil {
		return "data: {\"error\":{\"message\":\"relay error\"," +
			"\"type\":\"server_error\"}}\n\n"
	}
	return "data: " + string(b) + "\n\n"
}
