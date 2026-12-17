// Package relay is the guildhall's client-facing chat endpoint
// (issue #17): POST /v1/chat/completions, OpenAI-compatible,
// streaming client↔node. The gateway resolves the requested model
// against the registry's advertised models, dispatches job.start to
// a node, and renders the node's stream.* events back to the client
// as SSE — or one JSON body for stream:false (the same events,
// buffered). job.cancel goes to the node when the client walks away;
// job.reject reroutes once; a dead connection fails the client
// stream (§1.4: jobs in flight on a dead connection are abandoned).
//
// The guild's contract ends at the node: the beadle normalizes its
// engine's output into stream events (§5 — SSE is a client-facing
// wire detail), and the gateway re-renders its own SSE for the
// client. Metering is not here yet: the client-facing usage passes
// through one function (usageFrom) that the ledger's
// gateway-authoritative metering item replaces.
package relay

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// maxRequestBody bounds the client body: the job.start frame it
// becomes must fit under the hub's 1 MiB read limit, and the
// relayed body is re-emitted near-verbatim (unknown fields pass as
// raw JSON), so 512 KiB bounds the frame with room for the envelope.
const maxRequestBody = 512 << 10

// defaultMaxAttempts is the dispatch budget: the first node, plus
// one reroute after a job.reject (§5) or a stale pick.
const defaultMaxAttempts = 2

// eventBuffer bounds one job's relay queue. Deltas pile up when the
// client drains slowly (TCP backpressure on a streaming response);
// past the bound the job fails honestly instead of stalling the
// node's session — a stalled session would stop answering pings and
// take the node's other jobs down with it.
const eventBuffer = 128

// Config tunes a Relay. The zero value (Hub aside) is completed in
// New.
type Config struct {
	Hub *hub.Hub // required: the node registry to dispatch through

	// Identify maps a client request to a member id — the
	// caller-identity seam the ledger lands on (debit, self-dealing
	// denial). Default returns "dev": the dev loop has no member auth
	// (TLS + member API keys are their own subissue). The id rides
	// logs today, credit decisions never.
	Identify func(*http.Request) string

	MaxAttempts int              // dispatch attempts per request; default 2
	Now         func() time.Time // clock; default time.Now
	Log         *slog.Logger     // default: discard (main installs one)
}

// Relay is the endpoint. New wires it to the hub (frame and
// node-down callbacks); Handler mounts at /v1/chat/completions.
type Relay struct {
	cfg Config
	hub *hub.Hub
	log *slog.Logger

	seq atomic.Int64 // message ids, job ids, response ids — one counter, distinct prefixes

	mu   sync.Mutex
	jobs map[string]*job // job id → in-flight job
}

// New builds a Relay and attaches it to the hub: node frames route
// to jobs here, and node deaths fail the jobs they carried.
func New(cfg Config) *Relay {
	if cfg.Identify == nil {
		cfg.Identify = func(*http.Request) string { return "dev" }
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultMaxAttempts
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	r := &Relay{cfg: cfg, hub: cfg.Hub, log: cfg.Log, jobs: make(map[string]*job)}
	cfg.Hub.Attach(r.onFrame, r.onNodeDown)
	return r
}

// Handler serves POST /v1/chat/completions.
func (r *Relay) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			writeHTTPError(w, http.StatusMethodNotAllowed, "invalid_request_error",
				"method_not_allowed", "POST /v1/chat/completions only")
			return
		}
		r.serveChat(w, req)
	})
}

// job is one in-flight dispatch: the events the node streams for it,
// and the failure signal for the paths that cannot deliver an event
// (node death, relay overflow).
type job struct {
	id       string
	nodeID   string
	ch       chan protocol.Message
	dead     chan struct{} // closed by kill
	reason   atomic.Pointer[string]
	killOnce sync.Once
}

// kill fails the job without an event: the render loop sees dead and
// reports the reason to the client.
func (j *job) kill(reason string) {
	j.reason.Store(&reason)
	j.killOnce.Do(func() { close(j.dead) })
}

// register books a job before dispatch, so a node that answers
// instantly finds its listener.
func (r *Relay) register(id, nodeID string) *job {
	j := &job{id: id, nodeID: nodeID,
		ch:   make(chan protocol.Message, eventBuffer),
		dead: make(chan struct{})}
	r.mu.Lock()
	r.jobs[id] = j
	r.mu.Unlock()
	return j
}

// unregister removes a job; late frames for it are ignored.
func (r *Relay) unregister(j *job) {
	r.mu.Lock()
	delete(r.jobs, j.id)
	r.mu.Unlock()
}

// onFrame routes node frames to the jobs they belong to. Called on
// the hub's session read goroutine: it must not block (a full queue
// kills the job instead) and it never calls back into the hub.
func (r *Relay) onFrame(nodeID string, m protocol.Message) {
	switch msg := m.(type) {
	case *protocol.StreamDelta:
		r.deliver(msg.Job, m)
	case *protocol.StreamDone:
		r.deliver(msg.Job, m)
	case *protocol.StreamError:
		r.deliver(msg.Job, m)
	case *protocol.JobReject:
		r.deliver(msg.Job, m)
	}
}

// deliver queues one event for its job. A full queue means the
// client is not draining: the job dies with an honest reason rather
// than stalling the node's session goroutine.
func (r *Relay) deliver(jobID string, m protocol.Message) {
	r.mu.Lock()
	j := r.jobs[jobID]
	r.mu.Unlock()
	if j == nil {
		return // a frame for a finished job — the node was late
	}
	select {
	case j.ch <- m:
	default:
		j.kill("relay buffer overflow: client not draining")
	}
}

// onNodeDown fails every job the dead session carried (§1.4: jobs
// in flight on a dead connection are abandoned — no resumption, no
// reroute). Replacement fires this too: the old session's jobs are
// gone even though the node reconnected.
func (r *Relay) onNodeDown(nodeID string) {
	r.mu.Lock()
	doomed := make([]*job, 0, len(r.jobs))
	for _, j := range r.jobs {
		if j.nodeID == nodeID {
			doomed = append(doomed, j)
		}
	}
	r.mu.Unlock()
	for _, j := range doomed {
		j.kill("serving node disconnected")
	}
}

// outcome is how one dispatch attempt ended for the renderer.
type outcome int

const (
	outcomeNone       outcome = iota // a delta was rendered; keep going
	outcomeDone                      // terminal success, client answered
	outcomeError                     // terminal failure, client answered
	outcomeReject                    // node rejected; caller may reroute
	outcomeClientGone                // client disconnected mid-render
)

// serveChat runs one client request end to end: parse, resolve,
// dispatch (with the one reroute), render.
func (r *Relay) serveChat(w http.ResponseWriter, req *http.Request) {
	body, ok := r.readBody(w, req)
	if !ok {
		return
	}
	creq, model, ok := parseChatRequest(w, body)
	if !ok {
		return
	}
	member := r.cfg.Identify(req)
	stream := creq.Stream != nil && *creq.Stream
	respID := r.nextID("chatcmpl-")
	created := r.cfg.Now().Unix()

	excluded := make(map[string]bool)
	for attempt := 1; attempt <= r.cfg.MaxAttempts; attempt++ {
		nodeID, ok := r.pickNode(model, excluded)
		if !ok {
			if attempt == 1 {
				// Nothing in the registry serves the model at all —
				// the guild does not have what the client asked for.
				writeHTTPError(w, http.StatusNotFound, "invalid_request_error",
					"model_not_found", "no node is serving "+model)
				return
			}
			break // reroutes exhausted
		}

		jobID := r.nextID("j_")
		j := r.register(jobID, nodeID)
		r.log.Info("chat job dispatched",
			"job", jobID, "node", nodeID, "model", model, "member", member)
		err := r.hub.Send(nodeID, &protocol.JobStart{
			Envelope: protocol.Envelope{
				V: protocol.Version, Type: protocol.TypeJobStart,
				MID: r.nextID("rl_"), TS: r.cfg.Now().UTC(),
			},
			Job:     jobID,
			Model:   model,
			Tier:    "open", // phase 0 serves the open tier only (§3)
			Request: creq,
		})
		if err != nil {
			// The pick was stale — the node died or reconnected
			// between snapshot and send. Same remedy as a reject.
			r.unregister(j)
			excluded[nodeID] = true
			r.log.Warn("dispatch failed", "job", jobID, "node", nodeID, "err", err)
			continue
		}

		if stream {
			out := r.renderStream(req.Context(), w, j, respID, created, model)
			if out == outcomeReject {
				excluded[nodeID] = true
				continue
			}
			return
		}
		if out := r.renderBuffered(req.Context(), w, j, respID, created, model); out == outcomeReject {
			excluded[nodeID] = true
			continue
		}
		return
	}
	writeHTTPError(w, http.StatusServiceUnavailable, "server_error", "overloaded",
		"no node could take the job")
}

// readBody reads the request body within the frame-budget bound.
func (r *Relay) readBody(w http.ResponseWriter, req *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequestBody))
	if err != nil {
		writeHTTPError(w, http.StatusRequestEntityTooLarge, "invalid_request_error",
			"request_too_large", "request body exceeds the relay budget")
		return nil, false
	}
	return body, true
}

// parseChatRequest validates the client body: the model (resolved by
// the gateway before dispatch — protocol.ChatRequest carries it
// deliberately not), the messages, and the whole body through
// ChatRequest's preserving decode so unknown fields survive.
func parseChatRequest(w http.ResponseWriter, body []byte) (protocol.ChatRequest, string, bool) {
	var head struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		writeHTTPError(w, http.StatusBadRequest, "invalid_request_error",
			"bad_request", "request body is not a JSON object")
		return protocol.ChatRequest{}, "", false
	}
	if head.Model == "" {
		writeHTTPError(w, http.StatusBadRequest, "invalid_request_error",
			"bad_request", "model is required")
		return protocol.ChatRequest{}, "", false
	}
	var creq protocol.ChatRequest
	if err := json.Unmarshal(body, &creq); err != nil {
		writeHTTPError(w, http.StatusBadRequest, "invalid_request_error",
			"bad_request", "request body is not a valid chat request")
		return protocol.ChatRequest{}, "", false
	}
	if len(creq.Messages) == 0 {
		writeHTTPError(w, http.StatusBadRequest, "invalid_request_error",
			"bad_request", "messages is required")
		return protocol.ChatRequest{}, "", false
	}
	return creq, head.Model, true
}

// clientGone is the disconnect path: the job is cancelled at its
// node, best effort (§5), and the request ends without further
// writes.
func (r *Relay) clientGone(j *job) outcome {
	r.unregister(j)
	_ = r.hub.Send(j.nodeID, &protocol.JobCancel{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobCancel,
			MID: r.nextID("rl_"), TS: r.cfg.Now().UTC(),
		},
		Job: j.id,
	})
	r.log.Info("client gone; job cancelled", "job", j.id, "node", j.nodeID)
	return outcomeClientGone
}

// nextID mints an id with the given prefix.
func (r *Relay) nextID(prefix string) string {
	return prefix + strconv.FormatInt(r.seq.Add(1), 10)
}
