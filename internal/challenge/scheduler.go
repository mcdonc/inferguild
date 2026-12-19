package challenge

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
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

	// Profiles is the catalog's behavioral seam (#92): the answer
	// key per probe and the quant class's tolerance band. nil keeps
	// #90's structural verdict — a guildhall whose catalog carries
	// no answer key judges structure alone, and every reference the
	// founder records sharpens the rule without a code change.
	Profiles Profiles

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

// Profiles is the catalog's word on what the true model answers
// (#92): the answer key per model, keyed by probe id, and the band
// its quant class pins. The catalog service (internal/catalog)
// implements it; tests hand a fake.
type Profiles interface {
	// References returns the model's answer key, keyed by probe id.
	// ok is false when the entry carries no spec: every probe of
	// the set is judged structurally alone (#90's rule). The
	// references are copies; the caller cannot reach the held view.
	References(model string) (map[string]protocol.ChallengeReference, bool)

	// Band returns the tolerance band for the model's quant class.
	// ok is false when the quant is unmapped: a reference-bearing
	// probe cannot be judged, and fails closed.
	Band(model string) (catalog.Band, bool)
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
	checked := make(
		map[string]bool,
	) // the curation cross-check runs once per model per tick
	for _, node := range s.hub.Nodes() {
		if !node.Connected || node.State != protocol.NodeStateActive ||
			node.Capacity == nil {
			continue
		}
		seen := make(map[string]bool, len(node.Capacity.Models))
		for _, ms := range node.Capacity.Models {
			if ms.ID == "" || seen[ms.ID] {
				continue
			}
			seen[ms.ID] = true
			s.dispatchIfDue(node.ID, ms.ID, now, checked)
		}
	}
}

// dispatchIfDue sends the current signed set to one node for one
// model, unless a fresh answer already stands: the set it answered
// is still out, and the answer arrived within Interval. A node that
// never answers — paused, wedged, hostile — hears the set again at
// every tick; silence is the refusal, and the re-dispatch is the
// scheduler's whole answer to it. checked dedupes the tick's
// curation cross-check to one warning per model.
func (s *Scheduler) dispatchIfDue(
	nodeID, model string,
	now time.Time,
	checked map[string]bool,
) {
	set, ok := s.cfg.Store.Current(model)
	if !ok {
		return // no set for the model: nothing to ask
	}
	// The answer key must name probes the set actually dispatches
	// (#92): a reference keyed to a typo'd probe id would silently
	// judge nothing, the one curation mistake that fails open. The
	// warning repeats each tick until the founder fixes the id —
	// loud by design, the catalog refusal's own posture.
	if s.cfg.Profiles != nil && !checked[model] {
		checked[model] = true
		dispatched := make(map[string]bool, len(set.Probes))
		for i := range set.Probes {
			dispatched[set.Probes[i].ID] = true
		}
		refs, _ := s.cfg.Profiles.References(model)
		for id := range refs {
			if !dispatched[id] {
				s.log.Warn(
					"challenge reference names a probe the set does not dispatch",
					"model",
					model,
					"probe",
					id,
				)
			}
		}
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
		s.log.Debug(
			"challenge dispatch failed",
			"node_id",
			nodeID,
			"challenge",
			set.Challenge,
			"model",
			model,
			"err",
			err,
		)
		return
	}
	s.log.Info(
		"challenge dispatched",
		"node_id",
		nodeID,
		"challenge",
		set.Challenge,
		"model",
		model,
		"probes",
		len(set.Probes),
	)
}

// OnResult records the verdict one answer earns. A result for a set
// that is not the one out — a replay, a straggler from before a
// rotation — lands nowhere: the store accepts only the current id.
// The verdict rule is #90's structural half and #92's behavioral
// one: the set answers whole, every probe honest, and every
// reference-bearing probe matches its answer key within the band.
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
	passed, reason, probe := s.judge(set, res)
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
		"probes", len(res.Probes), "probe", probe, "reason", reason)
}

// judge applies the verdict rule to one result and names the probe
// and rule that failed it: the set answered whole (#90) — one
// result per dispatched probe, the same ids, no error line — and
// every reference-bearing probe matched its answer key within the
// band (#92). A probe with no reference is judged structurally
// alone; a reference without a band (an unmapped quant) fails
// closed and says so.
func (s *Scheduler) judge(
	set protocol.ChallengeDispatch,
	res *protocol.ChallengeResult,
) (bool, string, string) {
	asked := make(map[string]bool, len(set.Probes))
	for i := range set.Probes {
		asked[set.Probes[i].ID] = true
	}
	seen := make(map[string]bool, len(set.Probes))
	for i := range res.Probes {
		r := &res.Probes[i]
		if !asked[r.Probe] || seen[r.Probe] {
			// An id the set never dispatched is hostile free text —
			// the hub validates only the set id and the model — so
			// the refusal names the rule, never the bytes. (A
			// duplicate of a dispatched id is a known word; it logs.)
			probe := r.Probe
			if !asked[probe] {
				probe = ""
			}
			return false, "result does not correlate with the dispatched set", probe
		}
		seen[r.Probe] = true
		if r.Error != "" {
			// The error string is engine-controlled text — it never
			// reaches the log (#23's ids-and-counts rule). The refusal
			// names the rule, not the bytes.
			return false, "probe errored", r.Probe
		}
	}
	if len(res.Probes) != len(set.Probes) {
		return false, "set did not answer whole", ""
	}
	if s.cfg.Profiles == nil {
		return true, "", ""
	}
	band, bandOK := s.cfg.Profiles.Band(res.Model)
	refs, _ := s.cfg.Profiles.References(res.Model)
	for i := range res.Probes {
		r := &res.Probes[i]
		ref, ok := refs[r.Probe]
		if !ok {
			continue // no answer key: structural alone
		}
		if !bandOK {
			return false,
				"reference cannot be judged: the quant class has no band",
				r.Probe
		}
		if ok, reason := judgeProbe(&ref, band, r); !ok {
			return false, reason, r.Probe
		}
	}
	return true, "", ""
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
