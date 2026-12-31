package relay

import (
	"sync"
	"sync/atomic"

	"github.com/mcdonc/inferguild/protocol"
)

// job is one in-flight dispatch: the events the node streams for it,
// the failure signal for the paths that cannot deliver an event
// (node death, relay overflow), and the metering state the terminal
// paths record (#33). rung is the slot's effective assurance rung
// the dispatch judged (#84, the challenge mint included) — the
// spend's per-rung pricing input (#92): declared or
// challenge-verified, the two rungs the ladder holds (#536).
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

func (j *job) kill(reason string) {
	j.reason.Store(&reason)
	j.killOnce.Do(func() { close(j.dead) })
}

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
	r.inflight[nodeID]++ // #380: the dispatch takes one of the node's slots
	r.mu.Unlock()
	return j
}

func (r *Relay) unregister(j *job) {
	r.mu.Lock()
	if _, ok := r.jobs[j.id]; ok {
		delete(r.jobs, j.id)
		// #380: the job's exit from r.jobs is its exit from the
		// node's in-flight count. The presence check is what keeps
		// this once-per-job: a terminal path and a kill path can
		// both reach unregister for one job.
		if r.inflight[j.nodeID] > 0 {
			r.inflight[j.nodeID]--
		} else {
			// Unreachable under the invariant — every r.jobs entry
			// was counted at register, and only this path decrements
			// — but loud rather than silently absorbing a broken
			// one, the ledger-seed posture.
			r.log.Error("unregister: in-flight count already zero",
				"node_id", j.nodeID, "job", j.id)
		}
		if r.inflight[j.nodeID] == 0 {
			delete(r.inflight, j.nodeID)
		}
	}
	r.mu.Unlock()
}

// inflightOf reports how many dispatched-not-terminal jobs the relay
// holds for one node (#380) — the count the router reads beside the
// advertisement's free slots.
func (r *Relay) inflightOf(nodeID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inflight[nodeID]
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

func (r *Relay) jobOf(jobID string) *job {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[jobID]
}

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
