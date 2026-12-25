package relay

import (
	"net/http"
	"sort"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// pinKey is one session pin: the member and model a pin belongs to.
// The model is part of the key because the pin's worth is the hot KV
// cache for *that* model — a member switching models has changed the
// subject, and the next pick pins afresh.
type pinKey struct {
	member, model string
}

// pinOf returns the node a member+model pair is pinned to.
func (r *Relay) pinOf(member, model string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.pins[pinKey{member, model}]
	return id, ok
}

// setPinIfAbsent pins member+model to nodeID only when no pin is
// there. The scan's fallback dispatch must not steal a kept home:
// when the home is hot but full, the pin survives the detour, and
// the next free slot takes the member back. A fresh or forfeited
// session gets the scan's pick as its new home.
func (r *Relay) setPinIfAbsent(member, model, nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := pinKey{member, model}
	if _, ok := r.pins[k]; !ok {
		r.pins[k] = nodeID
	}
}

// dropPin removes the member+model pin — but only if it still points
// at nodeID. Two concurrent requests for the same member+model can
// pin different nodes (one rerouted while the other's pick landed);
// the stale dropper must not clobber the newer pin.
func (r *Relay) dropPin(member, model, nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := pinKey{member, model}
	if r.pins[k] == nodeID {
		delete(r.pins, k)
	}
}

// dropPinsToLocked removes every pin naming nodeID — the node-down
// sweep. r.mu must be held.
func (r *Relay) dropPinsToLocked(nodeID string) {
	for k, id := range r.pins {
		if id == nodeID {
			delete(r.pins, k)
		}
	}
}

// nodeVerdict is one node's route worthiness for one dispatch.
type nodeVerdict int

const (
	// nothing usable: not hot, or hot but out of free slots (transient)
	vSkip nodeVerdict = iota
	// a free slot exists, but the floor or the digest gate refuses it
	vGated
	vRoute // a free slot, attested, at or above the build floor
)

// pickReason is how one pickNode call ended (#294). A pick that
// finds no node separates the honest answers, because they read
// differently to the client: 404 model_not_found says "this model
// does not exist here" and a client gives up or falls back, while
// 503 overloaded says "retry later". A busy node frees its slots in
// seconds to minutes, so a model that is served but has no capacity
// right now must not answer the 404 that means "never".
type pickReason int

const (
	// pickRoute: a node was picked; nodeID and rung carry it.
	pickRoute pickReason = iota
	// pickNotServed: the Book of Rates does not list the model, or no
	// connected node advertises it. The guild does not have what the
	// client asked for → 404 model_not_found.
	pickNotServed
	// pickNoCapacity: a connected node advertises the model, but no
	// advertising node is active with a free slot — every one is either
	// at zero free slots or not active (paused, draining, or unhealthy).
	// The model is served; it has no capacity this moment → 503
	// overloaded.
	pickNoCapacity
	// pickPolicyGated: an advertising node is active with a free slot,
	// so a dispatch gate is the only thing between the request and a
	// route (assurance floor #84, entry minimum #118, digest gate #44,
	// decode-rate floor #62). The router's deliberate non-leakage keeps
	// this a 404: the client is not told which gate bit, or that one
	// bit at all — the refusal is logged for the operator, not the
	// client.
	pickPolicyGated
	// pickRestarting (#317): no connected node advertises the model,
	// but an endorsed node advertised it within the restart window and
	// is now unreachable — offline mid-restart, re-dialed but not yet
	// re-advertised, or advertising without the model while it
	// re-verifies. The model is served; its server is coming back, so
	// this answers 503 model_unavailable — "retry shortly" — not the
	// 404 that means "never". The window is what separates "coming
	// back" from "gone": past it, the memory retires and the answer
	// falls back to the 404 it was before.
	pickRestarting
)

// pickNode chooses the node for one dispatch: the member's pinned
// node when it can still take the model, else the first active,
// connected node whose advertisement carries the model with a free
// slot — scanned by discounted bench first (#277, #269), with
// #276's routine rejecters sunk behind the steady and the node id
// breaking ties — and whose slot's assurance rung is at or above
// assurFloor, the policy floor the moot's config and the requester's
// header resolved to (#84: a declared model routes only where policy
// allows it), and whose slot's digest the signed catalog confirms
// when the rung claims hashed bytes (#44,
// §3's "a model missing from the signed catalog makes the whole
// advertisement invalid").
// §3: "routing decisions are made from this message alone" — the
// capacity advertisement, plus the Book of Rates that says what its
// digests and build floors mean. A fresh pick orders the candidates
// by the ad's own bench for the model, discounted by the node's
// placement weight (#269), fastest first, the node id breaking ties,
// with the nodes that routinely reject their own ad (#276:
// job.reject is the node's confession that the ad raced its
// capacity) sunk behind the steady ones — the discounted bench
// still orders within each group, and a routine rejecter never
// leaves the registry, only the front of it. The pick is
// deterministic, and it concentrates interactive traffic on the
// strong rigs that keep their promises (DESIGN: Routing). The bench
// is the node's own claim, and a measured one: the daemon's
// supervisor times a real generation against the engine and banks
// the rate from the reply's completion tokens, not a hand-typed
// number. #270's commitment tracker measures availability overclaim
// — advertised versus offered time, interruptions — so a false
// rate surfaces there only if the node proves unreliable; #269 turns
// that measure into the discount: the ad's bench counts at the
// node's placement weight, so a flappy node's claimed capacity
// counts at a discount and the stable node outranks it. #62's
// decode floor stays the hard gate beneath the preference, but the
// gate judges the relay's own measurements, and only once the
// catalog sets the model's floor and samples accumulate: until then
// the claim stands, as #277 accepts. A node with no bench reading
// for the model ranks below every node with a measured rate and a
// weight above zero — unproven is not faster — while a node
// discounted to zero weighs no more than the unbenched: its claim
// is worth nothing either way, and the id order breaks the tie.
// The guild daemon serves a model only after its startup
// self-benchmark passes for it, so the unbenched shape is the
// transient or a stranger's unproven claim. excluded holds the
// nodes that already rejected or failed this request (reroute
// bookkeeping).
//
// The trusted tier (#275) narrows the candidate universe before
// any of this: a trusted request considers only the nodes whose
// owner sits in the requester's endorsement set, and a node outside
// it is not a candidate at all — the pin is not theirs to break
// either (the gate is the requester's policy, not a property of the
// home, so an open request's warm pin survives a trusted detour).
// The set is the seam peering would attach to: federated capacity
// serves the open tier only unless peering carries cross-guild
// endorsement (DESIGN: When guilds peer), and this gate is where
// that rule would live — phase 0 has no peers, so the gate judges
// the registry's own nodes alone.
//
// The pin (#46) is pickPinned's subject: the member's pinned node
// when it can still take the model, the scan's pick otherwise. The
// pin's break-and-keep rules — and the trusted tier's refusal to
// break it — live with the branch that judges it.
//
// Each node is judged at most once per pick, so a refusal logs once
// — the operator's clue lives here, in the guildhall's log, because
// the client sees only the honest model_not_found.
//
// The gates are routing-only, per their issues: an unverified slot
// never receives a job.start, a node below the build floor never
// sees the model's job, a rung below the policy floor is skipped
// for that request only (another requester's floor may admit it),
// and a node's cataloged slots keep routing —
// the gates skip the slot or the node, never the registry. Without
// a catalog configured there is nothing to attest against and no
// catalog floor to read: every slot routes on those gates — the
// pre-catalog world (the same seam the billing half keeps for
// flags). The assurance floor is policy, not catalog: it judges
// with or without a Book of Rates.
//
// The router stays dumb on purpose: declared properties only —
// model, build, capacity, pin (DESIGN, Routing) — plus four
// measured properties of the node's own serving: the ad's bench,
// which orders the fresh pick (#277); the decode rate the admission
// gate reads (#62); the rolling reject ratio that sinks routine
// rejecters behind the steady (#276); and the guild's own
// reliability measure of the node, which discounts the bench for
// placement (#269, reading #270's tracker). None is a guess about
// the task. No task-difficulty guessing, no nameplate hardware
// opinions; tier pricing does the matching.
func (r *Relay) pickNode(
	member, model string,
	excluded map[string]bool,
	assurFloor string,
	endorsed map[string]bool,
) (nodeID, rung string, reason pickReason) {
	// The catalog's membership rule (#79): a model the Book of Rates
	// does not list is not routable at any rung — the guild cannot
	// price what it never blessed, and the declared rung is not a
	// way around the list. No catalog configured: nothing is known,
	// nothing is refused here.
	if b := r.cfg.Billing; b != nil && b.Catalog != nil {
		if _, _, listed := b.Catalog.Pricing(model); !listed {
			return "", "", pickNotServed
		}
	}
	nodes := r.hub.Nodes()
	// #277, #276, #269: the fresh-pick scan below reads this order —
	// the routine rejecters sunk behind the steady, the discounted
	// bench first within each group. The pin branch judges by id
	// lookup and does not care.
	r.orderCandidates(nodes, model, r.rej.routineSet())
	minRate, minRateOK := r.decodeFloor(model)
	entryMin := r.entryMinimum(model)

	// The pin branch: the member's pinned node when it can still
	// take the model. home is the node the branch already judged;
	// the scan skips it either way.
	home, nodeID, rung, ok := r.pickPinned(
		nodes, member, model, excluded,
		minRate, minRateOK, assurFloor, entryMin, endorsed,
	)
	if ok {
		return nodeID, rung, pickRoute
	}

	for _, n := range nodes {
		if excluded[n.ID] || n.ID == home {
			continue
		}
		if !r.ownerEndorsed(n, endorsed) {
			// Outside this request's trusted set (#275): not a
			// candidate, quietly — the gate is the requester's own
			// policy, not a defect of the node, and a trusted scan
			// would otherwise log every unendorsed node on every
			// request.
			continue
		}
		v, rung := r.judge(n, model, minRate, minRateOK, assurFloor, entryMin)
		if v != vRoute {
			continue
		}
		r.setPinIfAbsent(member, model, n.ID)
		return n.ID, rung, pickRoute
	}
	return "", "", r.classifyPickFailure(nodes, model, endorsed)
}

// classifyPickFailure decides why pickNode's scan found no node,
// from the registry snapshot the scan already read (#294). It reads
// the advertisement, not the gate verdicts, because judge() folds
// "not active" and "active but full" into one vSkip and the two want
// different client answers:
//
//   - pickNotServed (404): no connected, endorsed node's
//     advertisement carries the model. The guild does not have what
//     the client asked for — or has it only where this request's
//     trust does not reach.
//   - pickNoCapacity (503): a connected node advertises the model,
//     but no advertising node is active with a free slot — every one
//     is either at zero free slots or not active (paused, draining, or
//     unhealthy). The model is served; it has no capacity this moment,
//     and the client should retry rather than give up.
//   - pickPolicyGated (404): an advertising node is active with a
//     free slot, so the only thing standing between the request and
//     a route is a dispatch gate. A scan that failed with a free slot
//     present means a gate refused it, and the router's deliberate
//     non-leakage keeps the answer a 404.
//   - pickRestarting (503, #317): no connected node advertises the
//     model, but an endorsed node advertised it within the restart
//     window and is now unreachable — restarting, re-dialing, or
//     re-verifying. The model is served and its server is coming
//     back, so the answer is the retryable 503, not the 404 that
//     means "never". The window bounds the promise: past it the
//     memory retires and the answer reverts to the 404.
//
// The caller consults this reason only on a first attempt, where
// excluded is empty and the registry snapshot is the whole story. On
// a later attempt the failure is the reroute budget running out, and
// the caller answers the trailing 503 on its own: this classifier
// cannot see a node that rejected a job, so its output there (where
// excluded is not empty) is not a client answer and must not be
// treated as one. The trusted tier's endorsement set (#275) narrows
// the universe here exactly as it does in the scan: an unendorsed
// node is invisible, so a model only unendorsed nodes serve reads as
// not served, never as served-but-busy.
func (r *Relay) classifyPickFailure(
	nodes []hub.Node, model string, endorsed map[string]bool,
) pickReason {
	advertised, activeWithFree := false, false
	for _, n := range nodes {
		if !n.Connected || n.Capacity == nil {
			continue
		}
		if !r.ownerEndorsed(n, endorsed) {
			continue
		}
		for _, ms := range n.Capacity.Models {
			if ms.ID != model {
				continue
			}
			advertised = true
			if n.State == protocol.NodeStateActive && ms.SlotsFree > 0 {
				activeWithFree = true
			}
		}
	}
	// Nothing advertises the model, but an endorsed node carried it
	// within the restart window and is unreachable now: its server is
	// coming back, so the answer is "retry shortly," not "never"
	// (#317).
	if !advertised && r.servedRecently(nodes, model, endorsed) {
		return pickRestarting
	}
	switch {
	case !advertised:
		return pickNotServed
	case activeWithFree:
		return pickPolicyGated
	default:
		return pickNoCapacity
	}
}

// servedRecently reports whether an endorsed node carried the model
// in a recent advertisement and is not making a deliberate claim
// about its models right now (#317). It counts the shapes that read
// as "coming back": offline mid-restart (its entry keeps the memory),
// re-dialed but not yet advertising, or unhealthy while it re-verifies
// or its engine is down. It does not count a connected node
// advertising active, paused, or draining: that frame is a deliberate
// statement, so a model missing from it went cold on purpose, the
// node is paused, or it is leaving — none of those is "restarting,
// retry shortly" (#275's universe keeps the deliberate shape a 404).
// The window is the bound: past it the memory retires and the node
// stops counting as coming back.
func (r *Relay) servedRecently(
	nodes []hub.Node, model string, endorsed map[string]bool,
) bool {
	now := r.cfg.Now()
	for _, n := range nodes {
		if !r.ownerEndorsed(n, endorsed) {
			continue
		}
		// A connected node advertising anything but "no ad yet" or
		// "unhealthy" has made a deliberate claim; only the unreachable
		// or transitional shapes count as coming back.
		if n.Connected && n.State != protocol.NodeStateUnhealthy &&
			n.State != "" {
			continue
		}
		if at, ok := n.LastAdvertised[model]; ok &&
			now.Sub(at) < r.cfg.RestartWindow {
			return true
		}
	}
	return false
}

// answerNoRoute answers a first-attempt pick failure with the
// honest status (#294, #317). A model the registry does not serve —
// the catalog does not list it, or no node advertised it within the
// restart window — is a 404 model_not_found: the guild does not have
// what the client asked for. A model that is served but has no
// capacity right now (every advertising node full or not active) is
// a 503 overloaded: the client should retry, not give up or fall back
// to another provider. A model whose server is restarting — an
// endorsed node advertised it within the window and is now
// unreachable (#317) — is a 503 model_unavailable: the same "retry
// shortly," because the server is coming back. A policy-gated refusal
// stays a 404 — the router does not leak which gate bit, or that one
// bit at all (the refusal is logged for the operator).
func (r *Relay) answerNoRoute(
	w http.ResponseWriter,
	reason pickReason,
	model string,
) {
	switch reason {
	case pickNoCapacity:
		writeHTTPError(w, http.StatusServiceUnavailable, "server_error",
			"overloaded", "no node could take the job for "+model)
	case pickRestarting:
		writeHTTPError(w, http.StatusServiceUnavailable, "server_error",
			"model_unavailable",
			"a node that served "+model+
				" is restarting or re-verifying; retry shortly")
	default:
		writeHTTPError(w, http.StatusNotFound, "invalid_request_error",
			"model_not_found", "no node is serving "+model)
	}
}

// pickPinned judges the member's pinned node for one dispatch — the
// pin's half of pickNode. ok true routes to the pin; home is the
// pin's node when one stands (the scan skips it either way, routed
// or not).
//
// The pin (#46) is in-memory: a member's follow-up request for the
// same model lands back on the node where the model is hot, because
// first token and tok/s matter (DESIGN: Routing — the KV cache is
// the point). The pin breaks on node
// death, on a reroute (the home refused this job), when the node
// stops advertising the model (it went cold), or when a gate refuses
// the home (a floor the catalog raised, a digest it stopped
// attesting — the guild's word about that node changed — or a
// measured decode rate under the model's tier floor, #62: the
// node's own performance disqualified it — or an assurance rung
// below the policy floor, #84: this request's floor excludes the
// node's rung — or below the entry's own minimum (#118): the
// founder's per-entry floor excludes the node's rung for every
// requester), so the session moves the
// way a reroute moves it. Hot but out of free
// slots keeps the pin: the cache is still warm, and the next request
// with a free slot lands home — this request scans for capacity
// elsewhere.
// A statistical rejecter (#276) does not break the pin: the ratio
// sinks the home in the scan for fresh members, and the pin holds
// until the home actually refuses this session's job — the reroute
// that refuses is the break.
//
// The trusted tier's gate (#275) is not a gate that breaks the pin:
// it is the requester's policy, not a property of the home, so an
// open request's warm pin survives a trusted detour — an unendorsed
// home reads as hot-but-unusable, the keep-and-detour shape.
func (r *Relay) pickPinned(
	nodes []hub.Node,
	member, model string,
	excluded map[string]bool,
	minRate float64,
	minRateOK bool,
	assurFloor, entryMin string,
	endorsed map[string]bool,
) (home, nodeID, rung string, ok bool) {
	pinned, has := r.pinOf(member, model)
	if !has {
		return "", "", "", false
	}
	home = pinned
	n, found := nodeByID(nodes, pinned)
	hot := found && servesModel(n, model)
	v, rung := vSkip, ""
	if hot && r.ownerEndorsed(n, endorsed) {
		v, rung = r.judge(n, model, minRate, minRateOK, assurFloor, entryMin)
	}
	switch {
	case excluded[pinned]:
		// The home refused or failed this very job: it has
		// forfeited the session for now. (A concurrent request
		// may have re-pinned it in between; this drop can remove
		// that fresh pin — conservative, and the node did refuse
		// a job.)
		r.dropPin(member, model, pinned)
	case v == vRoute:
		return home, pinned, rung, true
	case hot && v == vSkip:
		// Hot but no usable slot right now — or outside this
		// request's trusted set (#275): keep the home, take
		// capacity wherever it is this once. The scan's pick does
		// not steal the pin (setPinIfAbsent), so the next request
		// with a free slot — or an open one — lands home.
	default:
		// Dead, inactive, the model went cold there, or a gate
		// refuses the home: the session moves, like a reroute.
		r.dropPin(member, model, pinned)
	}
	return home, "", "", false
}

// ownerEndorsed is the trusted tier's gate (#275): a node is a
// candidate for a trusted request only when its owner sits in the
// requester's endorsement set. A nil set is no restriction — the
// open tier's shape, today's behavior. A node with no member
// binding is not endorsed: there is no owner to have vouched, and a
// node nobody owns carries no trust the ladder can read. The binding
// is the same identity store the spend's credit leg reads (#20).
func (r *Relay) ownerEndorsed(n hub.Node, endorsed map[string]bool) bool {
	if endorsed == nil {
		return true
	}
	if r.cfg.Identity == nil {
		return false
	}
	_, owner, ok := r.cfg.Identity.Lookup(n.ID)
	return ok && endorsed[owner]
}

// orderCandidates sorts one Nodes() snapshot for the fresh-pick
// scan: the routine rejecters last (#276 — a node that routinely
// rejects its own ad sinks behind the steady ones without ever
// leaving the registry), then the ad's own bench for the model
// (#277), discounted by the node's placement weight (#269) — what
// the claimed speed is worth given how the node has kept its
// promises — fastest first, the node id breaking ties so the pick
// stays deterministic and testable. Interactive traffic
// concentrating on the strong rigs is the DESIGN's stated
// efficiency win (DESIGN: Routing); the id order Nodes() returns
// scatters it. The discount is a preference, not a gate: a heavily
// discounted node still routes when it is the only candidate, and
// a node missing from the weight map weighs neutral — unproven is
// not untrustworthy. The comparator is a total order — registry
// ids are unique — so sort.Slice's instability cannot change the
// result; keep it that way.
func (r *Relay) orderCandidates(
	nodes []hub.Node, model string, routine map[string]bool,
) {
	weights := r.placementWeights()
	sort.Slice(nodes, func(i, j int) bool {
		ri, rj := routine[nodes[i].ID], routine[nodes[j].ID]
		if ri != rj {
			return rj // the steady first; the routine rejecters sink
		}
		ki := benchOf(nodes[i], model) * weightOf(weights, nodes[i].ID)
		kj := benchOf(nodes[j], model) * weightOf(weights, nodes[j].ID)
		if ki != kj {
			return ki > kj
		}
		return nodes[i].ID < nodes[j].ID
	})
}

// placementWeights reads the tracker's weights (#269), once per
// pick. No weigher wired: no weights, and every node weighs
// neutral — the bench orders alone, the pre-#269 shape.
func (r *Relay) placementWeights() map[string]float64 {
	if r.cfg.Placement == nil {
		return nil
	}
	return r.cfg.Placement.PlacementWeights()
}

// weightOf reads one node's placement weight (#269). Absent —
// never advertised, no window history — or outside the contract's
// [0,1] (negative, NaN, above one): neutral, the pre-#269 shape.
// A broken feed never earns extra trust: a weight above one would
// outrank every promise-keeping node, and a negative one would
// bench-block a node the tracker has not measured.
func weightOf(weights map[string]float64, id string) float64 {
	w, ok := weights[id]
	if !ok || !(w >= 0 && w <= 1) {
		return 1
	}
	return w
}

// benchOf reads one node's self-benchmark for the model: the
// "<model>_tok_s" entry the capacity ad's Bench carries. Absent,
// zero, negative, or NaN reads as 0 — an unmeasured node ranks
// below every measured one.
func benchOf(n hub.Node, model string) float64 {
	if n.Capacity == nil {
		return 0
	}
	rate := n.Capacity.Bench[model+"_tok_s"]
	if !(rate > 0) { // false for 0, negatives, and NaN
		return 0
	}
	return rate
}

// nodeByID finds one node in a Nodes() snapshot.
func nodeByID(nodes []hub.Node, id string) (hub.Node, bool) {
	for _, n := range nodes {
		if n.ID == id {
			return n, true
		}
	}
	return hub.Node{}, false
}

// servesModel reports whether the node is alive, active, and still
// advertising the model at all — "hot" in the pin's sense: the
// weights are loaded, whatever the slot count says. A model that
// vanished from the advertisement went cold, and the pin with it.
func servesModel(n hub.Node, model string) bool {
	if !n.Connected || n.State != protocol.NodeStateActive ||
		n.Capacity == nil {
		return false
	}
	for _, ms := range n.Capacity.Models {
		if ms.ID == model {
			return true
		}
	}
	return false
}

// judge applies the dispatch gates to one node: the model hot with a
// free slot, the slot's assurance at or above the policy floor (#84 —
// the moot's floor and the requester's per-request one, whichever is
// stricter — with the challenge mint applied first, #90: a node
// passing the guild's current challenge for the model routes at the
// challenge rung), the slot's digest attested when the rung claims bytes
// were hashed (#44: hash-verified must name and match the manifest's
// digest; the challenge and declared rungs claim no bytes — nothing
// here is attestable, and the rung alone (floored above) is the claim),
// the node's engine
// build at or above the model's floor (§4) — a guild-built-node gate
// (#62): the node's measured decode rate at or above the model's
// tier floor — and the slot's rung at or above the entry's own
// minimum (#118): the founder's per-entry floor, the structural
// refusal of shapes the ladder cannot vouch for (a weights-less
// proxy first). Called once
// per node per pick; a node-level refusal logs here, once, and a
// per-slot refusal (the assurance floor, the entry minimum, the
// digest gate) logs at
// its slot — a node advertising the model in several slots can
// therefore log twice. assurFloor is the
// resolved rung word (requestAssuranceFloor): validated, never
// empty. entryMin is the entry's rung word from the signed catalog,
// or empty for no requirement.
func (r *Relay) judge(
	n hub.Node,
	model string,
	minRate float64,
	minRateOK bool,
	assurFloor string,
	entryMin string,
) (nodeVerdict, string) {
	if !servesModel(n, model) {
		return vSkip, ""
	}
	if minRateOK {
		if rate, samples, toks, slow := r.adm.gated(n.ID, model, minRate); slow {
			r.log.Warn(
				"node skipped for routing: measured decode rate is below the model's "+
					"tier floor",
				"node_id",
				n.ID,
				"model",
				model,
				"tok_s",
				rate,
				"samples",
				samples,
				"decode_tokens",
				toks,
				"tok_s_min",
				minRate,
			)
			return vGated, ""
		}
	}
	floorRank := protocol.AssuranceRank(assurFloor)
	gated := false
	for _, ms := range n.Capacity.Models {
		if ms.ID != model || ms.SlotsFree <= 0 {
			continue
		}
		rung := r.mintedRung(n, model, ms.EffectiveAssurance())
		rungRank := protocol.AssuranceRank(rung)
		if rungRank < floorRank {
			r.log.Warn(
				"node skipped for routing: assurance is below the policy floor",
				"node_id",
				n.ID,
				"model",
				model,
				"assurance",
				rung,
				"assurance_floor",
				assurFloor,
			)
			gated = true
			continue
		}
		// The entry minimum (#118) judges the same minted rung against
		// the founder's per-entry floor: a challenge mint lifts a
		// proxy's word to the challenge rung, and a hash-verified entry
		// still refuses it — no mint mints bytes. Empty: the entry
		// requires nothing, the rank floors out at −1, nothing refuses
		// here.
		if rungRank < protocol.AssuranceRank(entryMin) {
			r.log.Warn(
				"slot ignored for routing: assurance is below the "+
					"catalog entry's minimum rung",
				"node_id",
				n.ID,
				"model",
				model,
				"assurance",
				rung,
				"entry_minimum",
				entryMin,
			)
			gated = true
			continue
		}
		// The digest gate is the hash rung's proof (#44): a slot
		// claiming hashed bytes must name a digest the signed catalog
		// confirms. The other rungs claim no bytes — nothing here is
		// attestable, and the rung alone (floored above) is the claim.
		if rung == protocol.AssuranceHashVerified &&
			!r.attest(n.ID, model, ms.Digest) {
			gated = true
			continue
		}
		// The routed rung rides with the verdict: the spend prices at
		// the slot's per-rung rate (#92), the effective rung the mint
		// may have raised, not the ad's word.
		return vRoute, rung
	}
	if gated {
		// Every free slot failed the assurance floor or the digest
		// gate; the refusals logged each.
		return vGated, ""
	}
	return vSkip, ""
}

// mintedRung applies the challenge mint (#90, §9) to one slot's
// advertised rung: a node whose current challenge for the model
// passes routes at the challenge rung, above the declared word the
// ad carries. The verdict upgrades only — a hash-verified slot
// already outranks the challenge, and a failed, lapsed, or absent
// verdict changes nothing, never the ad's own claim.
func (r *Relay) mintedRung(n hub.Node, model, rung string) string {
	if protocol.AssuranceRank(
		rung,
	) < protocol.AssuranceRank(
		protocol.AssuranceChallengeVerified,
	) &&
		r.cfg.Challenges != nil &&
		r.cfg.Challenges.Passing(n.ID, model) {
		return protocol.AssuranceChallengeVerified
	}
	return rung
}

// decodeFloor reads the model's tier-band floor — the tier table's
// TokSMin, the slow end a measured decode rate must keep (#62). No
// catalog configured: no floor is known, the admission gate judges
// nothing — the same seam the build floor and the digest gate keep.
func (r *Relay) decodeFloor(model string) (minRate float64, ok bool) {
	b := r.cfg.Billing
	if b == nil || b.Catalog == nil {
		return 0, false
	}
	return b.Catalog.Floor(model)
}

// entryMinimum reads the model's per-entry minimum routing rung
// (#118) — the founder's structural refusal, part of the signed
// body the policy floor is not. No catalog configured, the model
// unlisted, or the entry requiring nothing: empty, the declared
// rung suffices under the floors above it — the same seam the build
// floor and the digest gate keep.
func (r *Relay) entryMinimum(model string) string {
	b := r.cfg.Billing
	if b == nil || b.Catalog == nil {
		return ""
	}
	rung, _ := b.Catalog.AssuranceMin(model)
	return rung
}

// attest is the digest gate (#44): a slot routes only when the
// signed catalog confirms its advertised digest is the manifest's.
// The refusal is loud — the operator's clue is here, in the
// guildhall's log, because the client sees only the honest
// model_not_found — and it names the sharpened vocabulary: an
// unknown digest names bytes the guild never signed.
//
// Like the pricing seam, the gate is one live read of the Book of
// Rates: a catalog reloading between this read, the estimate's
// price read, and the post's price read can judge one dispatch
// against two snapshots. That non-atomicity is the accepted shape
// (Billing.Catalog's doc): a snapshot captured at dispatch would be
// state for phase-0's worth.
func (r *Relay) attest(nodeID, model, digest string) bool {
	b := r.cfg.Billing
	if b == nil || b.Catalog == nil {
		return true // no Book of Rates configured: nothing to attest against
	}
	if b.Catalog.Advertised(model, digest) {
		return true
	}
	r.log.Warn(
		"slot ignored for routing: advertised digest is not in the signed catalog",
		"node_id",
		nodeID,
		"model",
		model,
		"digest",
		digest,
	)
	return false
}
