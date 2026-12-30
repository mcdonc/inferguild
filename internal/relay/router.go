package relay

import (
	"cmp"
	"net/http"
	"slices"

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

func (r *Relay) pinOf(member, model string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	id, ok := r.pins[pinKey{member, model}]
	return id, ok
}

func (r *Relay) setPinIfAbsent(member, model, nodeID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := pinKey{member, model}
	if _, ok := r.pins[k]; !ok {
		r.pins[k] = nodeID
	}
}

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
	// full (zero free slots on the ad, or its dispatched-not-terminal
	// jobs at the advertised count, #380) or not active (paused,
	// draining, or unhealthy). The model is served; it has no capacity
	// this moment → 503 overloaded.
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
	// but a node advertised it within the restart window and
	// is now unreachable — offline mid-restart, re-dialed but not yet
	// re-advertised, or advertising without the model while it
	// re-verifies. The model is served; its server is coming back, so
	// this answers 503 model_unavailable — "retry shortly" — not the
	// 404 that means "never". The window is what separates "coming
	// back" from "gone": past it, the memory retires and the answer
	// falls back to the 404 it was before.
	pickRestarting
)

func (r *Relay) pickNode(
	member, model string,
	excluded map[string]bool,
	assurFloor string,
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
		minRate, minRateOK, assurFloor, entryMin,
	)
	if ok {
		return nodeID, rung, pickRoute
	}

	for _, n := range nodes {
		if excluded[n.ID] || n.ID == home {
			continue
		}
		v, rung := r.judge(n, model, minRate, minRateOK, assurFloor, entryMin)
		if v != vRoute {
			continue
		}
		r.setPinIfAbsent(member, model, n.ID)
		return n.ID, rung, pickRoute
	}
	return "", "", r.classifyPickFailure(nodes, model)
}

func (r *Relay) classifyPickFailure(
	nodes []hub.Node, model string,
) pickReason {
	advertised, activeWithFree := false, false
	for _, n := range nodes {
		if !n.Connected || n.Capacity == nil {
			continue
		}
		// #380: the same gap the scan closes. The ad's free count is
		// the node's word from the last heartbeat; a node whose
		// dispatched jobs have reached that count is not free, and the
		// classifier must not call it free and answer the gate's 404
		// where the honest answer is the full node's 503.
		busy := r.inflightOf(n.ID)
		for _, ms := range n.Capacity.Models {
			if ms.ID != model {
				continue
			}
			advertised = true
			if n.State == protocol.NodeStateActive && ms.SlotsFree > busy {
				activeWithFree = true
			}
		}
	}
	// Nothing advertises the model, but a node carried it
	// within the restart window and is unreachable now: its server is
	// coming back, so the answer is "retry shortly," not "never"
	// (#317).
	if !advertised && r.servedRecently(nodes, model) {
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

func (r *Relay) servedRecently(
	nodes []hub.Node, model string,
) bool {
	now := r.cfg.Now()
	for _, n := range nodes {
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

func (r *Relay) pickPinned(
	nodes []hub.Node,
	member, model string,
	excluded map[string]bool,
	minRate float64,
	minRateOK bool,
	assurFloor, entryMin string,
) (home, nodeID, rung string, ok bool) {
	pinned, has := r.pinOf(member, model)
	if !has {
		return "", "", "", false
	}
	home = pinned
	n, found := nodeByID(nodes, pinned)
	hot := found && servesModel(n, model)
	v, rung := vSkip, ""
	if hot {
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
		// Hot but no usable slot right now: keep the home, take
		// capacity wherever it is this once. The scan's pick does
		// not steal the pin (setPinIfAbsent), so the next request
		// with a free slot lands home.
	default:
		// Dead, inactive, the model went cold there, or a gate
		// refuses the home: the session moves, like a reroute.
		r.dropPin(member, model, pinned)
	}
	return home, "", "", false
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
// ids are unique — so slices.SortFunc's instability cannot change the
// result; keep it that way.
func (r *Relay) orderCandidates(
	nodes []hub.Node, model string, routine map[string]bool,
) {
	weights := r.placementWeights()
	slices.SortFunc(nodes, func(a, b hub.Node) int {
		ra, rb := routine[a.ID], routine[b.ID]
		if ra != rb {
			if ra {
				return 1 // the steady first; the routine rejecters sink
			}
			return -1
		}
		ka := benchOf(a, model) * weightOf(weights, a.ID)
		kb := benchOf(b, model) * weightOf(weights, b.ID)
		if ka != kb {
			return cmp.Compare(kb, ka)
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func (r *Relay) placementWeights() map[string]float64 {
	if r.cfg.Placement == nil {
		return nil
	}
	return r.cfg.Placement.PlacementWeights()
}

func weightOf(weights map[string]float64, id string) float64 {
	w, ok := weights[id]
	if !ok || !(w >= 0 && w <= 1) {
		return 1
	}
	return w
}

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

func nodeByID(nodes []hub.Node, id string) (hub.Node, bool) {
	for _, n := range nodes {
		if n.ID == id {
			return n, true
		}
	}
	return hub.Node{}, false
}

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
	// #380: the ad is the node's word from the last heartbeat, and
	// the relay's own count of dispatched-not-terminal jobs is the
	// gap closed against it: a node whose in-flight work has reached
	// its advertised headroom is full, whatever the snapshot still
	// says.
	//
	// The count is per node, and slots are engine-level (#82). For a
	// single-engine daemon the node's count and the advertised
	// headroom are the one engine's, and the comparison is exact. A
	// daemon serving several endpoints (#403) advertises each
	// endpoint's own headroom per model, while this count sums the
	// node's jobs across endpoints — a busy endpoint can spend another
	// endpoint's headroom here, and the node skips a model whose
	// endpoint is idle. That under-dispatches, in the safe direction:
	// the daemon's per-endpoint gate (#403) admits what this count
	// refuses, and the excess comes back as job.reject for the relay
	// to reroute.
	busy := r.inflightOf(n.ID)
	for _, ms := range n.Capacity.Models {
		if ms.ID != model {
			continue
		}
		if ms.SlotsFree <= busy {
			// The refusal is loud, like the other routing refusals:
			// the ad claimed headroom and this node's in-flight work
			// spent it — the operator's clue when a node looks free
			// and the clients get 503. A zero-slot ad is full by its
			// own word; there is nothing new to say.
			if ms.SlotsFree > 0 {
				r.log.Warn(
					"node skipped for routing: dispatched jobs fill the advertised slots",
					"node_id",
					n.ID,
					"model",
					model,
					"slots_free",
					ms.SlotsFree,
					"in_flight",
					busy,
				)
			}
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

func (r *Relay) decodeFloor(model string) (minRate float64, ok bool) {
	b := r.cfg.Billing
	if b == nil || b.Catalog == nil {
		return 0, false
	}
	return b.Catalog.Floor(model)
}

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
