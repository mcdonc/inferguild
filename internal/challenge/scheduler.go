package challenge

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// Defaults for the scheduler's cadence. The spot check is a slow
// drumbeat, not a heartbeat: hourly re-judgment per node+model, and
// a set id that rotates daily so an earned rung lapses within a day
// of going unanswered.
const (
	DefaultInterval    = time.Hour
	DefaultRotateEvery = 24 * time.Hour
)

// Hub is the scheduler's view of the node registry (§1): dispatch a
// frame to one node's live session, read every node's snapshot.
// *hub.Hub satisfies it.
type Hub interface {
	Send(nodeID string, msg protocol.Message) error
	Nodes() []hub.Node
}

// SchedulerConfig tunes a Scheduler. The zero value is completed in New.
type SchedulerConfig struct {
	// Store is the held probe file (required): Current answers the
	// live signed set per model, Rotate mints the fresh ids.
	Store *Store

	// Interval is the spot-check cadence: how long one answer keeps
	// a node+model fresh, and how long the scheduler waits between
	// ticks. A node that never answers hears its set again at every
	// tick.
	Interval time.Duration

	// RotateEvery is how often the live set id rotates. A rotation
	// lapses every verdict earned under the old ids, and the next
	// tick re-dispatches the fresh set.
	RotateEvery time.Duration

	Now func() time.Time
	Log *slog.Logger // default: discard (main installs one)
}

// Scheduler runs §9's guildhall loop: rotate the signed sets,
// dispatch the current one to every active node advertising the
// model, judge the answers, and expose the verdict the relay's
// challenge-verified mint reads. Create with New, hand the hub in
// with Attach before Run, and feed results to OnResult (main wires
// it as the hub's OnChallenge callback).
type Scheduler struct {
	cfg SchedulerConfig
	log *slog.Logger

	// hub is set by Attach, before Run. Only Run's goroutine reads
	// it — OnResult runs on session goroutines and touches neither
	// the hub nor this field.
	hub Hub

	mu         sync.Mutex
	state      map[verdictKey]verdict // node+model → the current answer's standing
	lastRotate time.Time

	mid atomic.Int64 // message ids for the dispatches this scheduler sends
}

// verdictKey is one node's standing on one model.
type verdictKey struct{ node, model string }

// verdict is the standing one answer earned: the set id it answered
// (a verdict under a rotated-out id is lapsed by the comparison
// alone), whether the set answered whole and honest, and when.
type verdict struct {
	setID  string
	passed bool
	at     time.Time
}

// New builds a Scheduler, completing cfg's zero fields.
func New(cfg SchedulerConfig) *Scheduler {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.RotateEvery <= 0 {
		cfg.RotateEvery = DefaultRotateEvery
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Scheduler{
		cfg:   cfg,
		log:   cfg.Log,
		state: make(map[verdictKey]verdict),
	}
}

// Attach hands the scheduler its hub. Call it before Run: the tick
// loop reads the field without a lock, and no session exists before
// the hub serves, so nothing dispatches through a nil hub in the
// wired shape. A nil receiver does nothing, so the boot path can
// call it unconditionally.
func (s *Scheduler) Attach(h Hub) {
	if s == nil {
		return
	}
	s.hub = h
}

// Run drives the loop until ctx ends: one tick at boot (a node
// already connected when the guildhall starts hears its set now),
// then one per Interval.
func (s *Scheduler) Run(ctx context.Context) {
	s.mu.Lock()
	s.lastRotate = s.cfg.Now()
	s.mu.Unlock()
	s.tick()
	t := time.NewTicker(s.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick()
		}
	}
}

// tick runs one round: rotate if the cadence is due, then judge
// every active node's advertised models for freshness.
func (s *Scheduler) tick() {
	if s.hub == nil {
		return
	}
	now := s.cfg.Now()
	s.mu.Lock()
	due := now.Sub(s.lastRotate) >= s.cfg.RotateEvery
	if due {
		s.lastRotate = now
	}
	s.mu.Unlock()
	if due {
		if n := s.cfg.Store.Rotate(); n > 0 {
			s.log.Info("challenge sets rotated", "models", n)
		}
	}
	for _, node := range s.hub.Nodes() {
		if !node.Connected || node.State != protocol.NodeStateActive || node.Capacity == nil {
			continue
		}
		seen := make(map[string]bool, len(node.Capacity.Models))
		for _, ms := range node.Capacity.Models {
			if ms.ID == "" || seen[ms.ID] {
				continue
			}
			seen[ms.ID] = true
			s.dispatchIfDue(node.ID, ms.ID, now)
		}
	}
}

// dispatchIfDue sends the current signed set to one node for one
// model, unless a fresh answer already stands: the set it answered
// is still out, and the answer arrived within Interval. A node that
// never answers — paused, wedged, hostile — hears the set again at
// every tick; silence is the refusal, and the re-dispatch is the
// scheduler's whole answer to it.
func (s *Scheduler) dispatchIfDue(nodeID, model string, now time.Time) {
	set, ok := s.cfg.Store.Current(model)
	if !ok {
		return // no set for the model: nothing to ask
	}
	s.mu.Lock()
	v := s.state[verdictKey{nodeID, model}]
	fresh := v.setID == set.Challenge && now.Sub(v.at) < s.cfg.Interval
	s.mu.Unlock()
	if fresh {
		return
	}
	d := set
	d.Envelope = protocol.Envelope{
		V: protocol.Version, Type: protocol.TypeChallengeDispatch,
		MID: s.nextMID(), TS: now.UTC(),
	}
	if err := s.hub.Send(nodeID, &d); err != nil {
		s.log.Debug("challenge dispatch failed",
			"node_id", nodeID, "challenge", set.Challenge, "model", model, "err", err)
		return
	}
	s.log.Info("challenge dispatched",
		"node_id", nodeID, "challenge", set.Challenge, "model", model, "probes", len(set.Probes))
}

// OnResult records the verdict one answer earns. A result for a set
// that is not the one out — a replay, a straggler from before a
// rotation — lands nowhere: the store accepts only the current id.
// The #90 pass rule is structural: the set answered whole (every
// probe of the dispatched set, present once) with no honest failure
// line. #92's bands sharpen it to a behavioral comparison.
func (s *Scheduler) OnResult(nodeID string, res *protocol.ChallengeResult) {
	set, ok := s.cfg.Store.Current(res.Model)
	if !ok {
		s.log.Debug("challenge result for a model with no set",
			"node_id", nodeID, "model", res.Model)
		return
	}
	if res.Challenge != set.Challenge {
		s.log.Debug("challenge result for a set that is no longer out",
			"node_id", nodeID, "challenge", res.Challenge, "model", res.Model)
		return
	}
	passed := answeredWhole(set, res)
	s.mu.Lock()
	s.state[verdictKey{nodeID, res.Model}] = verdict{
		setID: set.Challenge, passed: passed, at: s.cfg.Now(),
	}
	s.mu.Unlock()
	if passed {
		s.log.Info("challenge passed",
			"node_id", nodeID, "challenge", set.Challenge, "model", res.Model)
		return
	}
	s.log.Warn("challenge failed",
		"node_id", nodeID, "challenge", set.Challenge, "model", res.Model,
		"probes", len(res.Probes))
}

// answeredWhole applies the structural pass rule: one result probe
// per dispatched probe, the same ids, and no error line — the set
// answered, whatever the captures say. #92 judges the captures.
func answeredWhole(set protocol.ChallengeDispatch, res *protocol.ChallengeResult) bool {
	if len(res.Probes) != len(set.Probes) {
		return false
	}
	asked := make(map[string]bool, len(set.Probes))
	for _, p := range set.Probes {
		asked[p.ID] = true
	}
	for _, r := range res.Probes {
		if !asked[r.Probe] || r.Error != "" {
			return false
		}
	}
	return true
}

// Passing is the relay's mint seam (#90): does this node's current
// challenge for the model stand — answered whole, for the set now
// out? The relay judges a passing slot at the challenge rung; a
// lapsed, failed, or absent verdict answers false, and the slot
// routes on its advertised rung alone.
func (s *Scheduler) Passing(nodeID, model string) bool {
	set, ok := s.cfg.Store.Current(model)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.state[verdictKey{nodeID, model}]
	return ok && v.setID == set.Challenge && v.passed
}

// nextMID returns a message id for a dispatch this scheduler sends.
func (s *Scheduler) nextMID() string {
	return "ghc_" + strconv.FormatInt(s.mid.Add(1), 10)
}
