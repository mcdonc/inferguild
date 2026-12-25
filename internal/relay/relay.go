// Package relay is the guildhall's client-facing chat endpoint
// (issue #17): POST /v1/chat/completions, OpenAI-compatible,
// streaming client↔node. The gateway resolves the requested model
// against the registry's advertised models, dispatches job.start to
// a node, and renders the node's stream.* events back to the client
// as SSE — or one JSON body for stream:false (the same events,
// buffered). job.cancel goes to the node when the client walks away;
// job.reject reroutes once, and a node that routinely rejects sinks
// behind the steady in the routing order (#276); a dead connection
// fails the client stream (§1.4: jobs in flight on a dead connection
// are abandoned).
//
// The guild's contract ends at the node: the daemon normalizes its
// engine's output into stream events (§5 — SSE is a client-facing
// wire detail), and the gateway re-renders its own SSE for the
// client. Metering is gateway-authoritative (#33, §5): the relay
// counts the tokens itself — the prompt from the body it parsed,
// the output from the deltas it delivered — answers the client
// with its own numbers, and records the audit row (the gateway's
// count beside the node's report) when Config.Ledger names a
// store. The node's usage_report never reaches a balance.
package relay

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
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

// HeaderAssuranceMin is the requester's per-request dispatch floor
// (#84): the client's word for the weakest assurance rung it
// accepts — declared, challenge-verified, hash-verified. Absent:
// the moot's configured floor alone judges. A header, not a body
// field — ChatRequest relays the body's fields to the engine
// uninterpreted, and the relay does not interpret the request it
// forwards; policy is the envelope around it (the same shape as the
// Authorization header's key).
const HeaderAssuranceMin = "X-Guild-Assurance-Min"

// HeaderSensitivityTier is the requester's per-request sensitivity
// tier (#275, DESIGN: Privacy model): local, trusted, or open — how
// far the prompt may reach. Absent reads as open, the phase-0
// shape. The gateway refuses local (it never leaves the machine),
// and trusted narrows the router's candidate universe to the nodes
// whose owner the requester endorses. Same envelope shape as
// HeaderAssuranceMin: a header beside it, never a body field the
// relay forwards to the engine.
const HeaderSensitivityTier = "X-Guild-Sensitivity-Tier"

// Verdicts is the challenge rung's mint (#90): the challenge
// scheduler's answer to one question — does this node currently
// pass the guild's signed behavioral challenge for this model?
// *challenge.Scheduler satisfies it; tests hand a fake.
type Verdicts interface {
	Passing(nodeID, model string) bool
}

// Reliability is the commitment tracker's feed (#270): the jobs the
// node completed, the in-flight jobs its own session end cut, and
// the session ends themselves. The tracker's capacity-ad feed comes
// from the hub's OnCapacity hook; the relay is hooked to the hub's
// node-down, so it carries the session-end and job feeds.
// *reliability.Tracker satisfies it; tests hand a fake. nil means
// no tracker is wired and nothing is recorded.
type Reliability interface {
	// Served records one job the node completed: a stream.done for
	// a job the relay still tracks. The node's receipt that it
	// finished the work.
	Served(nodeID string)
	// Interrupted records count in-flight jobs the node's own
	// session end cut — a drain that ran out of grace, a death
	// mid-stream, a reconnect's abandoned session. The node ended
	// the work, and the guild's clients saw capacity disappear
	// under them.
	Interrupted(nodeID string, count int)
	// Disconnected records the end of the node's session: the
	// relay's node-down hook, which also fires for a replaced
	// session, so a reconnect's churn counts. The tracker closes
	// the node's advertisement era and banks its elapsed time.
	Disconnected(nodeID string)
}

// PlacementWeigher is #269's read of the commitment tracker
// (#270): the per-node weights interactive placement weighs
// alongside the ad's bench. *reliability.Tracker satisfies it;
// tests hand a fake. The weights are in [0,1]: 1.0 for a node
// that keeps its promises, and 1.0 for a node with no evidence
// either way — unproven is neutral, not untrustworthy. The
// returned map is a snapshot: callers must not mutate it, and
// implementations must not mutate a returned map in place.
type PlacementWeigher interface {
	// PlacementWeights returns one weight per node id, keyed by
	// node id. A node missing from the map weighs neutral.
	PlacementWeights() map[string]float64
}

// eventBuffer bounds one job's relay queue. Deltas pile up when the
// client drains slowly (TCP backpressure on a streaming response);
// past the bound the job fails honestly instead of stalling the
// node's session — a stalled session would stop answering pings and
// take the node's other jobs down with it.
const eventBuffer = 128

// DefaultJobTimeout is the wall-clock bound on one dispatched job:
// a node that accepts job.start and never answers (a wedged engine,
// a hostile daemon) must not pin the client handler until the client
// gives up. Generous by design — a real slow generation is minutes —
// and configurable, because the guild sets its own tolerance.
const DefaultJobTimeout = 5 * time.Minute

// DefaultRestartWindow bounds the restart window's promise (#317): a
// model a node in the request's universe advertised within this long
// is answered with the retryable 503 model_unavailable while that
// node is unreachable — restarting, re-dialing, or re-verifying —
// instead of the 404 that means "never." The universe is the endorsed
// set for a trusted request and every node for an open one. Long
// enough to cover a node's boot, container re-verification, and
// self-benchmark; short enough that a node gone for good stops
// promising its return. Configurable, because a guild with
// slow-to-verify weights may want it longer.
const DefaultRestartWindow = 10 * time.Minute

// maxBufferedResponse bounds the non-streaming path's accumulation.
// The streaming path writes chunks as they arrive; stream:false
// buffers the whole answer in guildhall memory before the client
// sees a byte, so the one path that accumulates needs an explicit
// ceiling — a client's max_tokens is relayed to the engine
// unvalidated (§5: the gateway forwards the body, it does not judge
// it), and a malicious or buggy node can emit without any limit at
// all. Past the bound the job fails honestly.
const maxBufferedResponse = 8 << 20

// Config tunes a Relay. The zero value (Hub aside) is completed in
// New.
type Config struct {
	Hub *hub.Hub // required: the node registry to dispatch through

	// Identify maps a client request to a member id — the
	// caller-identity seam the ledger lands on (debit, self-dealing
	// denial) and, since #133, the api-key gate: ok false rejects
	// the request with 401 before the router, before the body is
	// read, before any node is picked — one fixed answer for a
	// missing, malformed, unknown, and revoked token (no oracle), a
	// member token included (the key is the account root; it left the
	// OpenAI surface with #133). The second return is the presented
	// credential's label — the API key's issue-time name, the
	// word the request log and the metering row carry so a leak is
	// attributable to its app. "" when the caller authenticated
	// without a label (the dev loop's seam names no credential).
	// Default returns ("dev", "", true): the dev loop runs with auth
	// explicitly disabled (--auth=false). The member id rides the
	// metering row (#33) and the spend entry's debit leg (#34); the
	// label rides the row (#133) and the dispatched log line.
	Identify func(*http.Request) (member, label string, ok bool)

	// Ledger is the metering store (#33): every terminal job's row —
	// the gateway's count beside the node's report — is written
	// through it. nil: no ledger — the client is still answered
	// with the gateway's count, nothing is recorded.
	Ledger *ledger.Store

	// Identity is the node→member binding the spend's credit leg
	// reads (#20): the serving node's member is the counterparty
	// credited at stream end. A binding that names the requesting
	// member is the self-dealing case (#35): both legs post to that
	// one account, metered, net zero. nil, or a node with no
	// binding: the same self-dealt shape — the entry kept for
	// audit, the balance unchanged.
	Identity identity.Store

	// Billing is the price and plausibility seam — #34's rate
	// table, floor default, and worst-case budget for requests
	// that omit max_tokens; #36's per-model tok/s ceilings. With
	// Ledger set it gates dispatch at the floor and posts the spend
	// double entry at stream end, its credit leg under the
	// plausibility verdict. nil: metering rows alone, #33's
	// behavior unchanged.
	Billing *Billing

	// AssuranceFloor is the moot's dispatch floor (#84, §3's
	// models[].assurance): the rung name — declared,
	// challenge-verified, hash-verified — below which no advertised
	// model routes, whatever the requester asks. "" (and any unknown
	// word) reads as declared: the boot flag is validated loudly at
	// startup, so a garbage value here is library misuse, replaced
	// not honored — the same shape as a non-positive MaxTokens. The
	// declared default routes every rung the ads carry: a floor the
	// moot never set refuses nothing.
	AssuranceFloor string

	// Challenges is the challenge rung's mint (#90, §9): the
	// scheduler's word on which node+model pairs currently pass the
	// guild's signed behavioral challenge. The router judges a
	// passing slot at the challenge rung, above the declared word
	// its ad carries; nil means no minter is wired and every slot
	// routes on its advertised rung alone (the pre-#90 shape).
	Challenges Verdicts

	// Reliability is the commitment tracker's feed (#270): the
	// node's job receipts and its session-end interruptions. nil:
	// no tracker wired, nothing recorded — the measure's other
	// feeds (the hub's ads and session ends) run regardless.
	Reliability Reliability

	// Placement is the commitment tracker's placement read
	// (#269): the per-node weights the fresh pick applies to the
	// ad's bench, so a flappy node's advertised capacity counts
	// at a discount. The tracker that feeds Reliability satisfies
	// this too, and the guildhall wires the same object to both;
	// tests hand a fake. nil means no tracker is wired and every
	// node weighs neutral — the bench orders alone, the pre-#269
	// shape.
	Placement PlacementWeigher

	// Count is the gateway's token counter (#33) — the metering
	// authority's measure. Default: ApproxCounter (one token per
	// four bytes, an honestly labeled approximation).
	Count Counter

	MaxAttempts int // dispatch attempts per request; default 2
	// wall-clock bound per dispatched job; default DefaultJobTimeout
	JobTimeout time.Duration
	// RestartWindow bounds the restart window (#317): how long after
	// a node in the request's universe last advertised a model the
	// guild still answers "restarting, retry shortly" (503
	// model_unavailable) rather than "never" (404 model_not_found)
	// while that node is unreachable. Default DefaultRestartWindow.
	RestartWindow time.Duration
	Now           func() time.Time // clock; default time.Now
	Log           *slog.Logger     // default: discard (main installs one)
}

// Relay is the endpoint. New wires it to the hub (frame and
// node-down callbacks); Handler mounts at /v1/chat/completions.
type Relay struct {
	cfg Config
	hub *hub.Hub
	led *ledger.Store
	log *slog.Logger

	// message ids, job ids, response ids — one counter, distinct prefixes
	seq atomic.Int64

	mu   sync.Mutex
	jobs map[string]*job   // job id → in-flight job
	pins map[pinKey]string // member+model → pinned node id (#46); guarded by mu

	// measured decode rates per node+model — the admission gate's feed (#62)
	adm *admission

	// the rolling reject record the fresh-pick scan's ordering
	// reads (#276): per node, the recent concluded-job verdicts
	rej *rejects
}

// New builds a Relay and attaches it to the hub: node frames route
// to jobs here, and node deaths fail the jobs they carried.
func New(cfg Config) *Relay {
	if cfg.Identify == nil {
		cfg.Identify = func(*http.Request) (string, string, bool) {
			return "dev", "", true
		}
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = defaultMaxAttempts
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = DefaultJobTimeout
	}
	if cfg.RestartWindow <= 0 {
		cfg.RestartWindow = DefaultRestartWindow
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Count == nil {
		cfg.Count = ApproxCounter{}
	}
	// A non-positive worst-case budget would price an absent
	// max_tokens at zero — the exact dodge the estimate exists to
	// close — so a misconfigured one is replaced, not honored. The
	// substitute is the shipped --max-tokens default.
	if cfg.Billing != nil && cfg.Billing.MaxTokens <= 0 {
		cfg.Billing.MaxTokens = 2048
	}
	// An unknown floor word would read as nothing at all — every
	// rank clears it — so it is replaced with the weakest rung: the
	// boot gate (validateBootFlags) is where a typo fails loudly;
	// here it merely loses its teeth.
	if protocol.AssuranceRank(cfg.AssuranceFloor) < 0 {
		cfg.AssuranceFloor = protocol.AssuranceDeclared
	}
	r := &Relay{cfg: cfg, hub: cfg.Hub, led: cfg.Ledger, log: cfg.Log,
		jobs: make(map[string]*job), pins: make(map[pinKey]string),
		adm: newAdmission(cfg.Now), rej: newRejects(cfg.Now)}
	// #214: the ledger outlives the process, the id counter does
	// not. An unseeded counter re-mints the job ids a previous
	// process already recorded — each refused by the row's primary
	// key and the journal's per-job index, the UNIQUE errors #214
	// reports. Seed above the largest persisted job number. Fail
	// open, loud: a store whose max cannot be read leaves the
	// counter unseeded, and the store's keys refuse a collision as
	// they always have. Seeding fixes restarts, not concurrency: two
	// processes over one ledger seed from the same max and re-mint
	// the same ids, so one ledger keeps one writer — a deployment
	// limit the counter cannot enforce on its own.
	if r.led != nil {
		if maxJob, err := r.led.MaxJobNum(); err != nil {
			r.log.Error("ledger job-id max unread; relay id counter unseeded",
				"err", err)
		} else if maxJob > 0 {
			r.seq.Store(maxJob)
		}
	}
	cfg.Hub.Attach(r.onFrame, r.onNodeDown)
	return r
}

// Handler serves POST /v1/chat/completions.
func (r *Relay) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			writeHTTPError(
				w,
				http.StatusMethodNotAllowed,
				"invalid_request_error",
				"method_not_allowed",
				"POST /v1/chat/completions only",
			)
			return
		}
		r.serveChat(w, req)
	})
}

// authMember resolves the request's member through Identify — the
// one gate both client-facing handlers share (#53, #133). ok false
// writes the 401 itself: one fixed message whether the token was
// missing, malformed, unknown, or revoked — or a member token, which
// the OpenAI surface refuses since #133 (the key is the account
// root; apps carry API keys). WWW-Authenticate names the
// scheme a correct client should retry with. It runs after the
// handler's method check (a wrong method is 405 with no auth
// check) and before the body is read or the router consulted. The
// /node route never passes through here: node tokens (#20) are a
// different credential for a different surface. The label rides
// out with the member — the log line's and the metering row's
// attribution word.
func (r *Relay) authMember(
	w http.ResponseWriter,
	req *http.Request,
) (string, string, bool) {
	member, label, ok := r.cfg.Identify(req)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="guildhall"`)
		writeHTTPError(w, http.StatusUnauthorized, "invalid_request_error",
			"invalid_api_key", "invalid or missing API key")
		return "", "", false
	}
	return member, label, true
}

// job is one in-flight dispatch: the events the node streams for it,
// the failure signal for the paths that cannot deliver an event
// (node death, relay overflow), and the metering state the terminal
// paths record (#33). rung is the slot's effective assurance rung
// the dispatch judged (#84, the mint included) — the spend's
// per-rung pricing input (#92).
type job struct {
	id       string
	nodeID   string
	member   string
	token    string // the credential's label (#133): which app held it
	model    string
	rung     string
	meter    *meter
	ch       chan protocol.Message
	dead     chan struct{} // closed by kill
	reason   atomic.Pointer[string]
	killOnce sync.Once
	// metered is the terminal metering's once-flag (#214): a job's
	// ledger row and spend entry post exactly once, whatever
	// terminal paths fire for it. The store's job keys are the
	// backstop, never the relay's guarantee — the flag keeps the
	// second write from ever happening.
	metered atomic.Bool
	// served is the node's receipt flag (#270): stream.done arrived
	// for this job. A later session end must not count the job as
	// interrupted — the work is finished and the renderer is still
	// delivering it to the client.
	served atomic.Bool
}

// kill fails the job without an event: the render loop sees dead and
// reports the reason to the client.
func (j *job) kill(reason string) {
	j.reason.Store(&reason)
	j.killOnce.Do(func() { close(j.dead) })
}

// register books a job before dispatch, so a node that answers
// instantly finds its listener. rung is the routed slot's effective
// rung — the spend bills at that rung's rate (#92). token is the
// request's credential label (#133), carried to the row and the log.
func (r *Relay) register(
	id, nodeID, member, token, model, rung string,
	m *meter,
) *job {
	j := &job{
		id:     id,
		nodeID: nodeID,
		member: member,
		token:  token,
		model:  model,
		rung:   rung,
		meter:  m,
		ch:     make(chan protocol.Message, eventBuffer),
		dead:   make(chan struct{}),
	}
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
// Deltas stamp the job's plausibility window here, at arrival —
// the node's production timeline on the gateway's clock, before
// the render goroutine's client writes can stretch it (#36: the
// window measures the node, not the client's read pace). The stamp
// lands before the queue, so a delta is always stamped before any
// count of it can exist — and the delta that overflows the queue
// still stamps, like every other arrival.
//
// The terminal frames also feed the two rolling measures: a done
// is the node's receipt (#270's Served, #276's concluded job), a
// reject is the node's confession (#276's reject ratio).
func (r *Relay) onFrame(nodeID string, m protocol.Message) {
	var jobID string
	switch msg := m.(type) {
	case *protocol.StreamDelta:
		jobID = msg.Job
	case *protocol.StreamDone:
		jobID = msg.Job
	case *protocol.StreamError:
		jobID = msg.Job
	case *protocol.JobReject:
		jobID = msg.Job
	default:
		return
	}
	j := r.jobOf(jobID)
	if j == nil {
		return // a frame for a finished job — the node was late
	}
	// #270's receipt: a done for a job the relay still tracks is the
	// node's word that it finished the work. A late done for an
	// untracked job is not — the job was already gone (a client that
	// walked away, an overflow), and work nobody waits for is not a
	// receipt the guild counts.
	if _, ok := m.(*protocol.StreamDone); ok {
		// The job is served: the node's word that it finished the
		// work. The flag keeps a later session end from counting the
		// job as interrupted — the renderer is still delivering it
		// to the client.
		j.served.Store(true)
		if rel := r.cfg.Reliability; rel != nil {
			rel.Served(nodeID)
		}
		// #276's receipt beside the confession: the done is the
		// concluded job the reject ratio counts — the node took the
		// job and finished it, which is what an ad is for.
		r.rej.served(nodeID)
	}
	// #276's confession: a reject for a job the node had not
	// finished is the node's own word that its ad raced its
	// capacity — the cheapest signal in the system, filed into the
	// rolling ratio the fresh pick weighs. A reject after a done is
	// late garbage: the job is served, and a receipt is a receipt.
	if rej, ok := m.(*protocol.JobReject); ok && !j.served.Load() {
		ratio, concluded, routine := r.rej.reject(nodeID)
		r.log.Warn("node rejected a job",
			"node_id", nodeID, "job", jobID, "model", j.model,
			"reason", rej.Reason, "reject_ratio", ratio,
			"concluded", concluded, "routine", routine)
	}
	if d, ok := m.(*protocol.StreamDelta); ok {
		j.meter.saw(d)
	}
	r.deliverTo(j, m)
}

// jobOf looks up an in-flight job.
func (r *Relay) jobOf(jobID string) *job {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[jobID]
}

// deliverTo queues one event for its job. A full queue means the
// client is not draining: the job dies with an honest reason rather
// than stalling the node's session goroutine.
func (r *Relay) deliverTo(j *job, m protocol.Message) {
	select {
	case j.ch <- m:
	default:
		// The client is not draining and the queue is full: fail the
		// job rather than stall the node's session goroutine — and
		// tell the node to stop generating (nobody is reading).
		// Unregistering first stops the amplification: without it,
		// every further delta for the dead job would spawn another
		// cancel goroutine and another frame until the node's abort
		// landed.
		r.unregister(j)
		j.kill("relay buffer overflow: client not draining")
		go r.cancelAtNode(j)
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
	r.dropPinsToLocked(nodeID) // node death breaks its session pins (#46)
	r.mu.Unlock()
	// #270's interruption: the node's session ended with jobs in
	// flight — the node ended the work, whatever ended it. A job
	// that already received stream.done is the node's receipt: the
	// work is finished and the renderer is still delivering it to
	// the client, so it is neither killed nor counted here —
	// counting it would mark a served job as interrupted.
	unserved := 0
	for _, j := range doomed {
		if !j.served.Load() {
			unserved++
		}
	}
	if unserved > 0 {
		if rel := r.cfg.Reliability; rel != nil {
			rel.Interrupted(nodeID, unserved)
		}
	}
	for _, j := range doomed {
		if j.served.Load() {
			continue // the node finished it; the renderer delivers it
		}
		// The successor-session race: a job dispatched to the node's
		// new session can be caught here by the old session's late
		// cleanup. Cancelling is correct either way — the node's
		// engine aborts a generation whose client is gone, and a job
		// the relay no longer tracks must not keep slots busy.
		j.kill("serving node disconnected")
		go r.cancelAtNode(j)
	}
	// #270's session end: close the node's advertisement era and
	// bank its elapsed time. This fires for a replaced session too,
	// so a reconnect's churn counts. The successor-session race
	// reaches here as well: a late cleanup can close the successor's
	// era when the successor's ad beat the cleanup — the next ad or
	// state flip reopens it.
	if rel := r.cfg.Reliability; rel != nil {
		rel.Disconnected(nodeID)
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

// serveChat runs one client request end to end: authenticate,
// parse, resolve, dispatch (with the one reroute), render. Auth
// runs first — a 401 answers before the body is read, the model
// resolved, or the router consulted; the request's size and shape
// are no business of a caller without a key.
func (r *Relay) serveChat(w http.ResponseWriter, req *http.Request) {
	member, label, ok := r.authMember(w, req)
	if !ok {
		return
	}
	body, ok := r.readBody(w, req)
	if !ok {
		return
	}
	creq, model, ok := parseChatRequest(w, body)
	if !ok {
		return
	}
	// The assurance floor (#84): the requester's rung word from the
	// header, never below the moot's configured floor. A garbage
	// word is answered here — before any node is picked — because
	// silently reading a typo as the declared floor would downgrade
	// exactly the policy the client asked for.
	assurFloor, ok := r.requestAssuranceFloor(w, req)
	if !ok {
		return
	}
	// The sensitivity tier (#275): the requester's word for how far
	// the prompt may reach, local already refused.
	tier, ok := r.resolveTier(w, req)
	if !ok {
		return
	}
	// The trusted set (#275): for a trusted request, the members
	// the requester endorses — read into a set at dispatch, the
	// issue's smallest shape. Open carries no set: the router's
	// gate admits every node, today's behavior unchanged.
	endorsed := r.endorsedSetFor(tier, member)
	// The floor gate (#34): worst-case price before dispatch — a
	// member below its floor is answered here, before any node is
	// picked or any job.start sent.
	if !r.preflight(w, member, model, creq) {
		return
	}
	stream := creq.Stream != nil && *creq.Stream
	respID := r.nextID("chatcmpl-")
	created := r.cfg.Now().Unix()
	// The gateway's prompt count is fixed here, from the body it
	// parsed itself — the request it is about to relay, whatever
	// node takes it (#33: prompt tokens from the parsed request,
	// never the node's word).
	prompt := r.cfg.Count.Prompt(creq)

	excluded := make(map[string]bool)
	// reroute marks a node as refused for this request and breaks the
	// session pin that pointed at it (#46): a home that rejected or
	// lost the job does not get the follow-ups either.
	reroute := func(nodeID string) {
		excluded[nodeID] = true
		r.dropPin(member, model, nodeID)
	}
	for attempt := 1; attempt <= r.cfg.MaxAttempts; attempt++ {
		nodeID, rung, reason := r.pickNode(
			member, model, excluded, assurFloor, endorsed,
		)
		if reason != pickRoute {
			if attempt == 1 {
				// The registry has no route for the model; the reason
				// decides the honest status (#294) — a model nobody
				// serves is a 404, a model that is served but has no
				// capacity right now is a 503.
				r.answerNoRoute(w, reason, model)
				return
			}
			break // reroutes exhausted
		}

		jobID := r.nextID("j_")
		j := r.register(
			jobID,
			nodeID,
			member,
			label,
			model,
			rung,
			newMeter(r.cfg.Count, prompt, r.cfg.Now),
		)
		r.log.Info(
			"chat job dispatched",
			"job",
			jobID,
			"node",
			nodeID,
			"model",
			model,
			"member",
			member,
			"token",
			label,
			"assurance",
			rung,
			"tier",
			tier,
		)
		err := r.hub.Send(nodeID, &protocol.JobStart{
			Envelope: protocol.Envelope{
				V: protocol.Version, Type: protocol.TypeJobStart,
				MID: r.nextID("rl_"), TS: r.cfg.Now().UTC(),
			},
			Job:     jobID,
			Model:   model,
			Tier:    tier, // the request's sensitivity tier (#275)
			Request: creq,
		})
		if err != nil {
			// The pick was stale — the node died or reconnected
			// between snapshot and send. Same remedy as a reject.
			r.unregister(j)
			reroute(nodeID)
			r.log.Warn(
				"dispatch failed",
				"job",
				jobID,
				"node",
				nodeID,
				"err",
				err,
			)
			continue
		}

		if stream {
			out := r.renderStream(req.Context(), w, j, respID, created, model)
			if out == outcomeReject {
				reroute(nodeID)
				continue
			}
			return
		}
		if out := r.renderBuffered(
			req.Context(),
			w,
			j,
			respID,
			created,
			model,
		); out == outcomeReject {
			reroute(nodeID)
			continue
		}
		return
	}
	writeHTTPError(
		w,
		http.StatusServiceUnavailable,
		"server_error",
		"overloaded",
		"no node could take the job",
	)
}

// requestAssuranceFloor resolves one request's dispatch floor (#84):
// the requester's rung word from HeaderAssuranceMin, never below the
// moot's configured floor — a requester may tighten the guild's
// policy for their own request, never loosen it. ok false writes the
// 400: an unknown word is a client error, and the reply names the
// rungs a correct client sends.
func (r *Relay) requestAssuranceFloor(
	w http.ResponseWriter,
	req *http.Request,
) (string, bool) {
	asked := req.Header.Get(HeaderAssuranceMin)
	if asked == "" {
		return r.cfg.AssuranceFloor, true
	}
	if protocol.AssuranceRank(asked) < 0 {
		writeHTTPError(
			w,
			http.StatusBadRequest,
			"invalid_request_error",
			"bad_request",
			HeaderAssuranceMin+" must be declared, challenge-verified, or hash-verified",
		)
		return "", false
	}
	if protocol.AssuranceRank(
		asked,
	) > protocol.AssuranceRank(
		r.cfg.AssuranceFloor,
	) {
		return asked, true
	}
	return r.cfg.AssuranceFloor, true
}

// resolveTier resolves one request's sensitivity tier (#275): the
// tier word, with local already refused. ok false: the client
// already heard its answer — an unknown word's 400 or the local
// tier's refusal, both before any node is picked and before any
// balance is checked: the gateway never dispatches a local request,
// and the refusal is the local-only mode DESIGN's table promises.
func (r *Relay) resolveTier(
	w http.ResponseWriter,
	req *http.Request,
) (string, bool) {
	tier, ok := r.requestSensitivityTier(w, req)
	if !ok {
		return "", false
	}
	if tier == protocol.SensitivityLocal {
		writeHTTPError(w, http.StatusBadRequest, "invalid_request_error",
			"local_tier_unsupported",
			"the local tier never leaves the member's machine — the "+
				"guildhall dispatches trusted and open requests only; "+
				"serve local requests on your own machine")
		return "", false
	}
	return tier, true
}

// requestSensitivityTier resolves one request's sensitivity tier
// (#275): the requester's tier word from HeaderSensitivityTier,
// absent reading as open. A garbage word is answered here with a
// 400 — before any node is picked — because silently reading a typo
// as open would route a prompt the client meant to keep closer.
func (r *Relay) requestSensitivityTier(
	w http.ResponseWriter,
	req *http.Request,
) (string, bool) {
	asked := req.Header.Get(HeaderSensitivityTier)
	if asked == "" {
		return protocol.SensitivityOpen, true
	}
	if !protocol.SensitivityKnown(asked) {
		writeHTTPError(
			w,
			http.StatusBadRequest,
			"invalid_request_error",
			"bad_request",
			HeaderSensitivityTier+" must be local, trusted, or open",
		)
		return "", false
	}
	return asked, true
}

// endorsedSetFor reads the trusted tier's endorsement set (#275):
// the members the requester endorses, into a set at dispatch — the
// issue's smallest shape, a member_events walk per request. Open
// carries no set (nil: the router's gate admits every node). A
// ledgerless hall holds no vouches, so a trusted request there
// finds no endorsed nodes — an empty set, the same honest nothing
// as a member who vouches for nobody. A store that fails to answer
// fails closed: an unreadable vouch list is not a license to route
// wider than the policy asked.
func (r *Relay) endorsedSetFor(tier, member string) map[string]bool {
	if tier != protocol.SensitivityTrusted {
		return nil
	}
	if r.led == nil {
		return map[string]bool{}
	}
	set, err := r.led.EndorsedMembers(member)
	if err != nil {
		r.log.Error("endorsement set unread; trusted routes nowhere",
			"member", member, "err", err)
		return map[string]bool{}
	}
	return set
}

// readBody reads the request body within the frame-budget bound.
// Only an over-budget body is 413; any other read error (a client
// that vanished mid-upload) is a plain bad request.
func (r *Relay) readBody(
	w http.ResponseWriter,
	req *http.Request,
) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequestBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeHTTPError(
				w,
				http.StatusRequestEntityTooLarge,
				"invalid_request_error",
				"request_too_large",
				"request body exceeds the relay budget",
			)
			return nil, false
		}
		writeHTTPError(w, http.StatusBadRequest, "invalid_request_error",
			"bad_request", "request body could not be read")
		return nil, false
	}
	return body, true
}

// parseChatRequest validates the client body: the model (resolved by
// the gateway before dispatch — protocol.ChatRequest carries it
// deliberately not), the messages, and the whole body through
// ChatRequest's preserving decode so unknown fields survive.
func parseChatRequest(
	w http.ResponseWriter,
	body []byte,
) (protocol.ChatRequest, string, bool) {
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
// writes. A report that had already arrived (a done whose final
// chunks could not be written) is kept in the row — §5: reports
// are audit data. Usually none had.
func (r *Relay) clientGone(j *job, rep *protocol.UsageReport) outcome {
	r.unregister(j)
	r.cancelAtNode(j)
	r.meterTerminal(j, rep)
	r.log.Info("client gone; job cancelled", "job", j.id, "node", j.nodeID)
	return outcomeClientGone
}

// cancelAtNode sends job.cancel for j, best effort (§5): the client
// will not read the answer, and the node should stop generating it.
// Every abandon path uses this — a client that walks away, a job
// that times out, a relay-side kill — because §6's delivery-based
// credit pays only for delivered output, and a generation nobody
// reads earns the node nothing while holding its slots.
func (r *Relay) cancelAtNode(j *job) {
	_ = r.hub.Send(j.nodeID, &protocol.JobCancel{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobCancel,
			MID: r.nextID("rl_"), TS: r.cfg.Now().UTC(),
		},
		Job: j.id,
	})
}

// nextID mints an id with the given prefix.
func (r *Relay) nextID(prefix string) string {
	return prefix + strconv.FormatInt(r.seq.Add(1), 10)
}
