package relay

import (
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

// pickNode chooses the node for one dispatch: the member's pinned
// node when it can still take the model, else the first active,
// connected node whose advertisement carries the model with a free
// slot — and whose slot's assurance rung is at or above assurFloor,
// the policy floor the moot's config and the requester's header
// resolved to (#84: a declared model routes only where policy
// allows it), and whose slot's digest the signed catalog confirms
// when the rung claims hashed bytes (#44,
// §3's "a model missing from the signed catalog makes the whole
// advertisement invalid"), and whose hello-reported engine build
// meets the model's engine_build_min (§4: "the guildhall MUST NOT
// dispatch a model to a node whose hello reported a lower build") —
// a gate on guild-built nodes only (#83): an attached node's build
// says nothing about the guild bundle, so the floor never applies
// to it.
// §3: "routing decisions are made from this message alone" — the
// capacity advertisement, plus the Book of Rates that says what its
// digests and build floors mean. Nodes() is sorted by id, so a fresh
// pick is deterministic; excluded holds the nodes that already
// rejected or failed this request (reroute bookkeeping).
//
// The pin (#46) is in-memory and interactive-queue-only: a member's
// follow-up request for the same model lands back on the node where
// the model is hot, because first token and tok/s matter (DESIGN:
// Routing — the KV cache is the point). The pin breaks on node
// death, on a reroute (the home refused this job), when the node
// stops advertising the model (it went cold), or when a gate refuses
// the home (a floor the catalog raised, a digest it stopped
// attesting — the guild's word about that node changed — or a
// measured decode rate under the model's tier floor, #62: the
// node's own performance disqualified it — or an assurance rung
// below the policy floor, #84: this request's floor excludes the
// node's rung), so the session moves the
// way a reroute moves it. Hot but out of free
// slots keeps the pin: the cache is still warm, and the next request
// with a free slot lands home — this request scans for capacity
// elsewhere. The spot queue is phase 1; nothing here pins for it.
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
// model, build, capacity, pin (DESIGN, Routing) — plus the one
// measured property, the decode rate the admission gate reads (#62):
// a measurement of the node's own serving, not a guess about the
// task. No task-difficulty guessing, no nameplate hardware
// opinions; tier pricing does the matching.
func (r *Relay) pickNode(
	member, model string,
	excluded map[string]bool,
	assurFloor string,
) (nodeID, rung string, ok bool) {
	nodes := r.hub.Nodes()
	floor, floorOK := r.buildFloor(model)
	minRate, minRateOK := r.decodeFloor(model)

	home := "" // the node the pin branch already judged; the scan skips it
	if pinned, ok := r.pinOf(member, model); ok {
		home = pinned
		n, found := nodeByID(nodes, pinned)
		hot := found && servesModel(n, model)
		v, rung := vSkip, ""
		if hot {
			v, rung = r.judge(
				n,
				model,
				floor,
				floorOK,
				minRate,
				minRateOK,
				assurFloor,
			)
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
			return pinned, rung, true
		case hot && v == vSkip:
			// Hot but no usable slot right now: keep the home, take
			// capacity wherever it is this once — the scan's pick does
			// not steal the pin (setPinIfAbsent), so the next request
			// with a free slot lands home.
		default:
			// Dead, inactive, the model went cold there, or a gate
			// refuses the home: the session moves, like a reroute.
			r.dropPin(member, model, pinned)
		}
	}

	for _, n := range nodes {
		if excluded[n.ID] || n.ID == home {
			continue
		}
		v, rung := r.judge(
			n,
			model,
			floor,
			floorOK,
			minRate,
			minRateOK,
			assurFloor,
		)
		if v != vRoute {
			continue
		}
		r.setPinIfAbsent(member, model, n.ID)
		return n.ID, rung, true
	}
	return "", "", false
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
// only (#83): the floor is the pinned llama.cpp bundle's number, and
// an attached node's engine is the member's, floored on nothing the
// engine did not say about itself — and the node's measured decode
// rate at or above the model's tier floor (#62). Called once
// per node per pick; a node-level refusal logs here, once, and a
// per-slot refusal (the assurance floor, the digest gate) logs at
// its slot — a node advertising the model in several slots can
// therefore log twice. assurFloor is the
// resolved rung word (requestAssuranceFloor): validated, never
// empty.
func (r *Relay) judge(
	n hub.Node,
	model string,
	floor int,
	floorOK bool,
	minRate float64,
	minRateOK bool,
	assurFloor string,
) (nodeVerdict, string) {
	if !servesModel(n, model) {
		return vSkip, ""
	}
	if floorOK &&
		n.Capacity.Engine.EffectiveMode() == protocol.EngineModeGuildBuilt &&
		n.EngineBuild < floor {
		r.log.Warn(
			"node skipped for routing: engine build is below the model's "+
				"engine_build_min",
			"node_id",
			n.ID,
			"model",
			model,
			"build",
			n.EngineBuild,
			"engine_build_min",
			floor,
			"engine_family",
			n.Capacity.Engine.Family,
			"engine_version",
			n.Capacity.Engine.Version,
		)
		return vGated, ""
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
		if protocol.AssuranceRank(rung) < floorRank {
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

// buildFloor reads the model's engine_build_min from the Book of
// Rates (§4's guildhall half). No catalog configured: no floor is
// known, the gate passes everything.
func (r *Relay) buildFloor(model string) (floor int, floorOK bool) {
	b := r.cfg.Billing
	if b == nil || b.Catalog == nil {
		return 0, false
	}
	return b.Catalog.BuildMin(model)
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
