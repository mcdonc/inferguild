package relay

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// Catalog is the Book of Rates as the relay reads it (#42's
// manifest half, #44's attestation half): a model with a manifest
// entry is priced at the manifest's price — integer groats per
// 1,000 tokens, in and out halves — banded at its performance-class
// tier's tok/s ceiling, and its advertised digest checked against
// the entry at dispatch. The catalog service (internal/catalog)
// implements it. nil keeps the flag seam (#34's rates, #36's bands)
// and skips the digest gate (no Book of Rates, nothing to attest
// against — the pre-catalog world); a model the catalog does not
// list falls back to the same flags on price and band, and is
// simply unroutable on digest, so a catalog and the flags coexist
// per model.
type Catalog interface {
	// Pricing returns the model's manifest price and plausibility
	// ceiling. ok is false when the catalog has no entry for the
	// model.
	Pricing(model string) (price protocol.Price, tokSCeiling float64, ok bool)

	// Rate returns the model's per-rung pricing override (#92): the
	// rate an assurance rung bills at when the founder set one.
	// ok is false when the entry carries no override for the rung —
	// the base Pricing serves that rung, and the caller falls back.
	Rate(model, rung string) (price protocol.Price, ok bool)

	// Advertised answers the attestation gate (#44, §3): is this
	// advertised digest the signed manifest's for that model? An
	// unknown digest names bytes the guild never signed — the slot
	// claiming it is unroutable. Live at call time: a republished
	// catalog re-answers the gate for new dispatches without a
	// reconnect.
	Advertised(model, digest string) bool

	// Floor returns the model's tier-band floor (#62): the slow end
	// of its performance class's expected tok/s band — the number
	// the admission gate compares a node's measured decode rate
	// against. ok is false when the catalog has no entry for the
	// model: no manifest, no floor known to the gate.
	Floor(model string) (tokSMin float64, ok bool)

	// AssuranceMin returns the model's entry-level minimum routing
	// rung (#118): the rung a slot's minted word must meet before
	// the entry routes at all — the founder's structural refusal of
	// shapes the ladder cannot vouch for, the weights-less proxy
	// first among them. ok is false when the catalog has no entry
	// for the model, or the entry names no minimum: declared
	// suffices there, under the policy floor. Live at call time,
	// like the other seam reads.
	AssuranceMin(model string) (rung string, ok bool)

	// Entries returns the catalog's whole published list — the Book
	// of Rates' manifests in the founder's curation order, copied.
	// The models endpoint (#45) serves them verbatim: the id is the
	// routing contract, the price the rate halves. Live at call
	// time, like Pricing; empty when no catalog is configured.
	Entries() []protocol.ModelEntry
}

// Billing is #34's phase-0 price seam, half-retired by #42's Book
// of Rates: groats per K-token, one rate per model with a default,
// the floor a member without a floors row falls back to, and the
// worst-case token budget a request that omits max_tokens is
// priced at — never zero, because an absent cap is a big cap, not
// a free one. With Catalog set, a model with a manifest entry is
// priced and banded from the manifest — the rate table and band
// map serve the models the catalog does not list — and the
// posting path and the floor rule do not change (#34's promise,
// kept): the gate still prices the worst case before dispatch, and
// the post still bills the metered row as one double entry. nil on
// the Config: no floor check and no journal posting — #33's
// metering behavior, unchanged.
type Billing struct {
	// groats per 1,000 tokens, per model; an explicit entry wins, 0 included
	Rates map[string]int64
	// groats per 1,000 tokens when the model has no rate entry
	RateDefault  int64
	FloorDefault int64 // groats, ≤ 0, when the member has no floors row
	// worst-case tokens when the request omits max_tokens
	MaxTokens int64

	// DrawCycle is the sweep interval the draw cap resets on (#266):
	// the cycle a member's per-cycle draw counts within. The sweep's
	// interval, the guild's rhythm.
	DrawCycle time.Duration
	// DrawCapDefault is the guild's draw cap for a member with no
	// draw_cap row (#266): the assembly's number for members it has
	// not given an individual cap. Zero grants nothing until the
	// assembly sets one.
	DrawCapDefault int64

	// Bands is #36's plausibility seam: per-model ceilings in
	// delivered tokens per second. An answer whose measured rate
	// exceeds the ceiling is flagged for review (#336) — the
	// cheapest cheat is substitution, an 8B under a 32B's name,
	// ~3× too fast. A manifest entry's tier is the model's ceiling
	// when the catalog is set (the same tier table DESIGN's tier
	// pricing feeds, so the check and the prices stay
	// commensurable); the map and default serve models without an
	// entry. The table's slow end is different: TokSMin is the
	// admission gate's floor (#62) and reads from the catalog alone
	// — no flag-seam fallback, no floor without a Book of Rates. A
	// non-positive ceiling (the unset default) judges nothing —
	// the flag is for the impossible, not the impressive.
	Bands       map[string]float64
	BandDefault float64

	// Catalog is the Book of Rates (#42): manifest prices and tier
	// bands, read live at each decision — the estimate's price, the
	// verdict's ceiling, the post's price each read the Book of
	// Rates as it stands when that decision runs, so a reload
	// reprices without a restart. A reload mid-job can therefore
	// price the estimate at the old catalog and the post at the
	// new: separate decisions, not one atomic read (a job priced
	// atomically across a live catalog would need a snapshot
	// captured at dispatch — not worth the state in phase 0).
	// nil: the flag seam alone.
	Catalog Catalog
}

// price is the model's manifest price: the catalog entry's in and
// out halves when the catalog lists the model, the flag seam's
// single rate doubled into both halves otherwise — one shape for
// every caller, whichever source answered.
func (b *Billing) price(model string) protocol.Price {
	if b.Catalog != nil {
		if p, _, ok := b.Catalog.Pricing(model); ok {
			return p
		}
	}
	r := b.RateDefault
	if v, ok := b.Rates[model]; ok {
		r = v
	}
	return protocol.Price{InPer1k: r, OutPer1k: r}
}

// priceFor is the model's price at one assurance rung (#92): the
// entry's per-rung override when it carries one, the base price
// otherwise — declared's rate is the base, and a rung without an
// override is priced like declared by construction. rung is the
// effective rung the dispatch judged (the mint included); any
// unknown word reads as declared here.
func (b *Billing) priceFor(model, rung string) protocol.Price {
	if b.Catalog != nil {
		if p, ok := b.Catalog.Rate(model, rung); ok {
			return p
		}
	}
	return b.price(model)
}

// worst is the priciest the model can bill, per half (#92's floor
// gate input): the maximum of the base price and every per-rung
// override the entry carries, taken independently per half. The
// pre-flight estimate prices at this — the gate's number is a
// worst case, and a rung-rate job that dips below the floor is
// caught here, not forgiven.
func (b *Billing) worst(model string) protocol.Price {
	p := b.price(model)
	if b.Catalog == nil {
		return p
	}
	out := p
	for _, rung := range []string{
		protocol.AssuranceChallengeVerified,
		protocol.AssuranceHashVerified,
	} {
		if r, ok := b.Catalog.Rate(model, rung); ok {
			if r.InPer1k > out.InPer1k {
				out.InPer1k = r.InPer1k
			}
			if r.OutPer1k > out.OutPer1k {
				out.OutPer1k = r.OutPer1k
			}
		}
	}
	return out
}

// ceiling is the model's plausibility ceiling: the manifest
// entry's tier band when the catalog lists the model, the flag
// seam otherwise.
func (b *Billing) ceiling(model string) float64 {
	if b.Catalog != nil {
		if _, c, ok := b.Catalog.Pricing(model); ok {
			return c
		}
	}
	if c, ok := b.Bands[model]; ok {
		return c
	}
	return b.BandDefault
}

// mulClamp multiplies two non-negative counts, clamped at the
// integer ceiling: a product the type cannot hold is priced at
// MaxInt64, never at a wrapped negative — the client's
// max_tokens is unvalidated upstream, and a wrapped estimate
// would wave an unpriceable worst case through the gate.
func mulClamp(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// costP prices a delivered pair at an explicit price: prompt ×
// in-per-K + output × out-per-K, rounded up once over the sum —
// a nonzero delivery at a nonzero price always costs at least
// one grot, and one rounding over the whole job is the node's
// defense: per-field rounding would let fragmentation inflate the
// count. A zero price (a free model) or zero counts prices at
// zero. The in half prices the prompt, the out half the
// completion — the manifest's halves, and the flag seam's single
// rate lands in both. The caller names the price: the estimate
// prices at worst (the per-rung overrides included, #92), the
// post at the rung the dispatch judged.
func costP(p protocol.Price, prompt, output int64) int64 {
	g := mulClamp(prompt, p.InPer1k)
	if o := mulClamp(output, p.OutPer1k); o > math.MaxInt64-g {
		g = math.MaxInt64
	} else {
		g += o
	}
	if g <= 0 {
		return 0
	}
	if g > math.MaxInt64-999 {
		return math.MaxInt64
	}
	return (g + 999) / 1000
}

// discountedPrompt splits the gateway's prompt count into the part
// the engine reprocessed and the part it answered from its prefix
// cache, and returns the part that bills (#257). Cached tokens were
// a KV reuse, not work, so they bill at zero — the cache's rate is
// zero by decision, so no catalog field carries it. The gateway keeps
// authority over the total (#33: it prices its own count, never the
// node's) and borrows only the split: the share of the engine's prompt
// it served from cache, applied to the gateway's prompt. A nil report,
// a node that reported no prompt, or zero cached tokens leave the
// prompt whole — no split, no discount. The arithmetic is integer and
// clamped on both sides: the cached part never exceeds the gateway's
// prompt, and a report claiming a larger cache than its own prompt is
// read as "all of it". Truncation errs toward billing a token or two
// more, never fewer.
func discountedPrompt(prompt int64, rep *protocol.UsageReport) int64 {
	if rep == nil || prompt <= 0 || rep.PromptTokens <= 0 ||
		rep.CachedPromptTokens <= 0 {
		return prompt
	}
	cached := int64(rep.CachedPromptTokens)
	if cached > int64(rep.PromptTokens) {
		cached = int64(rep.PromptTokens)
	}
	cachedPart := mulClamp(prompt, cached) / int64(rep.PromptTokens)
	if cachedPart > prompt {
		cachedPart = prompt
	}
	return prompt - cachedPart
}

// estimate is the pre-flight worst case: the request's max_tokens,
// or the config budget when the request omits it (or names a
// non-positive one — the same dodge, the same answer), priced at
// the model's out-per-K — max_tokens bounds the completion, and
// the completion is the out half's to price. The prompt's own
// tokens are not in it: phase 0's estimate errs only low, by the
// prompt (and by the in half's margin over the out, when they
// differ), never high — the floor's slack is for that.
func (b *Billing) estimate(model string, req protocol.ChatRequest) int64 {
	cap := b.MaxTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		cap = int64(*req.MaxTokens)
	}
	return costP(b.worst(model), 0, cap)
}

// preflight is #34's gate, run before dispatch: price the worst
// case and reject when balance − estimate would land the member
// below its floor. The check is a gate, not a lock: two
// simultaneous requests can both pass it and one debit can land
// below the floor — the post never refuses, because a served,
// metered job is always paid for; the *next* request is the one
// rejected. No pretend transactionality. A member with no floors
// row is gated at the config default; a balance that cannot be
// read fails open and loud in the log — the metering insert's own
// posture, so one broken store does not half-close the gateway.
func (r *Relay) preflight(
	w http.ResponseWriter,
	member, model string,
	creq protocol.ChatRequest,
) bool {
	if r.led == nil || r.cfg.Billing == nil {
		return true
	}
	// The self-deal escape (#253): when every node that could serve
	// this model posts its spend to the requester, the job cannot
	// move the balance and the floor has nothing to guard. A solo
	// guild's founder serving their own model is the shape this
	// unlocks — the balance sits at 0 and can never rise, so a gate
	// demanding balance ≥ floor + estimate would lock the model away
	// from its own owner forever. The rule holds vacuously when no
	// node serves the model at all (#259): nothing dispatches, and
	// pickNode's model_not_found answers.
	if r.selfDealtOnly(member, model) {
		return true
	}
	bal, err := r.led.Balance(member)
	if err != nil {
		r.log.Error("balance unread; floor check skipped",
			"member", member, "err", err)
		return true
	}
	floor := r.cfg.Billing.FloorDefault
	if f, ok, ferr := r.led.Floor(member); ferr != nil {
		// The same posture as the balance read: fail open, loud — a
		// store that cannot say the assembly's number falls back to the
		// founder's default, in the log, not silently.
		r.log.Error("floor unread; config default in force",
			"member", member, "err", ferr)
	} else if ok {
		floor = f
	}
	est := r.cfg.Billing.estimate(model, creq)
	// bal < floor + est, not bal − est < floor: est is non-negative
	// and clamped at the ceiling, and the ledger's floors are ≤ 0,
	// so the sum cannot wrap — the comparison never overflows on
	// either side, whatever the client sent.
	if bal < floor+est {
		// #266: the refusal is no longer automatic. The member draws
		// from the common box the shortfall that would clear the
		// gate, bounded by the member's per-cycle cap and the box's
		// depth. The draw clears the gate or the refusal stands —
		// all-or-nothing, so a partial draw never moves groats for a
		// job that stays refused. Note the posture split: an
		// unreadable balance fails open above, but a draw that fails
		// refuses the gate — a gate that cannot be funded stays
		// closed.
		if est == math.MaxInt64 {
			// An unpriceable worst case has no computable shortfall;
			// it refuses as it always has.
			r.refuseBelowFloor(w, member, model, bal, floor,
				"an unpriceable worst case")
			return false
		}
		shortfall := floor + est - bal
		if _, derr := r.led.Draw(member, shortfall,
			r.cfg.Billing.DrawCycle, time.Now(),
			r.cfg.Billing.DrawCapDefault,
		); derr != nil {
			// The refusal stands: the box is dry, the cap is
			// spent, or the assembly granted no cap. The draw
			// records the member's first refusal of the cycle;
			// the log surfaces it, coalesced refusals quiet.
			r.logDrawRefusal(derr, member, model, shortfall)
			r.refuseBelowFloor(w, member, model, bal, floor,
				fmt.Sprintf("worst-case %d groats", est))
			return false
		}
		return true
	}
	return true
}

// logDrawRefusal surfaces a refused draw to the operator. A refusal
// that recorded the member's first refusal of the cycle warns; one
// coalesced into that record is debug, so a client retrying the gate
// does not spam the log. A draw that could not read the ledger at
// all — not a refusal — warns.
func (r *Relay) logDrawRefusal(
	derr error, member, model string, shortfall int64,
) {
	var refused *ledger.DrawRefused
	if errors.As(derr, &refused) {
		if refused.Recorded {
			r.log.Warn("draw refused the gate; recorded",
				"member", member, "model", model,
				"shortfall", shortfall, "err", derr)
			return
		}
		r.log.Debug("draw refused the gate; coalesced",
			"member", member, "model", model,
			"shortfall", shortfall, "err", derr)
		return
	}
	r.log.Warn("draw could not fund the gate",
		"member", member, "model", model,
		"shortfall", shortfall, "err", derr)
}

// refuseBelowFloor writes the gate's 402: the member's balance
// minus the worst case lands below the floor. #266 made this the
// exceptional answer — the box draw comes first — but when the
// draw cannot fund the gate, this is still what the client hears.
func (r *Relay) refuseBelowFloor(
	w http.ResponseWriter,
	member, model string,
	bal, floor int64,
	worst string,
) {
	writeHTTPError(
		w,
		http.StatusPaymentRequired,
		"insufficient_quota",
		"below_floor",
		fmt.Sprintf(
			"member %s: balance %d groats minus %s for model %s "+
				"is below your floor of %d groats",
			member,
			bal,
			worst,
			model,
			floor,
		),
	)
}

// selfDealtOnly reports whether every node that could serve the
// model posts its spend self-dealt, so the floor gate has nothing
// to guard (#253). The rule holds vacuously when no node serves the
// model: nothing dispatches, nothing charges, and pickNode's
// model_not_found is the honest answer (#259). pickNode only picks
// nodes that serve the model, so when every such node posts both
// legs to the requester, the dispatch that follows lands the debit
// and the credit on one account and the requester's balance does
// not move. A node counts as self-dealt when its binding names the
// requester, or when it carries no binding at all — postSpend posts
// an unbound node's entry to the requester anyway. A node bound to
// a member other than the requester disproves it: a job routed
// there is real debt, and the gate must price it.
//
// This is a check, not a lock — the same honesty the gate itself
// carries. The binding landscape is read here, at pre-flight; the
// node is picked afterward, and the credit leg is resolved again at
// post time. A stranger's node that connects and advertises the
// model in the gap between this read and the pick, or an operator
// who re-binds the serving node before the post, can still take the
// job, and its debit lands unpriced. The bound is one per request,
// not one per attempt: the shapes that bill — a reject behind output
// already sent, a stream error, a death, a gone client — end the
// request without rerouting, and the shapes that reroute — a reject
// before the stream opens — deliver nothing and post nothing. The
// damage is metered delivery's cost, never the estimate's. A
// dispatch-time re-check of the picked node's binding would close
// the routing gap if it ever matters.
//
// The escape stands aside only when no stranger node serves the
// model at all. Serving is what servesModel reads: connected,
// active, advertising the model. A stranger that serves but cannot
// take the job — its slots are full, its rung is below the policy
// floor — still disproves it, because this read knows bindings, not
// routability. A guild with any stranger serving the model therefore
// still gates, conservatively; a stranger paused, draining, or stale
// does not disprove it. Narrowing that to the router's own gates is
// future work.
//
// The escape also needs the identity store to be configured. With no
// store, postSpend would self-deal every job, but there are no
// bindings to read, and the relay chooses not to trust the no-store
// shape: the gate keeps its pure form, the flag-seam world, where
// the floor is the whole rule. Production always configures one
// (guildhall exits without it). The no-node case keeps that shape
// too: with no store the escape never stands aside, and the gate
// still prices — a member below the floor gets the 402 even for an
// unserved model.
//
// No node serving the model at all answers true (#259). The rule
// holds vacuously: no node posts a debit, because no job dispatches.
// The gate used to answer false here, on the theory that pickNode's
// honest model_not_found would follow — but it only follows when the
// gate passes. A solo guild's balance sits at 0 and never rises, so
// an expensive model was locked out with a below_floor error for the
// whole window its only node was restarting. Answering true lets
// pickNode's 404 answer instead; the stranger-in-the-gap race above
// is the one this case carries too.
func (r *Relay) selfDealtOnly(member, model string) bool {
	if r.cfg.Identity == nil {
		return false
	}
	for _, n := range r.hub.Nodes() {
		if !servesModel(n, model) {
			continue
		}
		if _, m, ok := r.cfg.Identity.Lookup(n.ID); ok &&
			m != "" && m != member {
			return false
		}
	}
	return true
}

// plausibility is #36's verdict and #336's flag measurement in one
// read: was this job's measured delivery rate above the model's
// band ceiling, and what were the rate and the ceiling. Reading
// once keeps the metering row's verdict and the member event's
// numbers consistent even while the meter's window is still live —
// a delta landing between two separate reads could move the rate
// across the ceiling and make the event contradict the row. The
// measurement is the gateway's alone: delivered output tokens over
// the relay's own first-to-last delta window, never the node's
// count (its usage_report is audit data) and never its clock (the
// envelope timestamps are never read). The ceiling is the model's
// manifest tier band when the catalog lists it, the flag seam
// otherwise. No band, no window (a one-delta answer), or no
// delivered output is not judged; a rate exactly at the ceiling is
// inside it.
func (b *Billing) plausibility(
	model string, m *meter,
) (flagged bool, rate, ceiling float64) {
	ceiling = b.ceiling(model)
	if ceiling <= 0 {
		return false, 0, 0
	}
	w, ok := m.window()
	if !ok {
		return false, 0, 0
	}
	tokens := m.outputTokens()
	if tokens <= 0 {
		return false, 0, 0
	}
	rate = float64(tokens) / w.Seconds()
	return rate > ceiling, rate, ceiling
}

// sharpened is #36's verdict: was this job's measured delivery rate
// above the model's band ceiling? The bool half of plausibility,
// which carries the shared measurement.
func (b *Billing) sharpened(model string, m *meter) bool {
	flagged, _, _ := b.plausibility(model, m)
	return flagged
}

// postSpend is the terminal posting (#34, its credit rules refined
// by #35, its prices by #42's manifest halves): the metering row's
// counts are priced — prompt at the in-per-K half, output at the
// out-per-K half — and posted as one double entry — debit the
// requesting member, credit the serving node's member from
// identity's node→member binding (#20). The credit leg obeys
// PROTOCOL §6. Its amount is the delivered count — the same number
// the debit bills, from the same row: a stream abandoned mid-way
// earns half, a connection that dies mid-stream earns what had been
// delivered, and the node's usage_report is never an input (it stays
// in the row, audit data for the plausibility check). The prompt
// half rides both legs too, by the issue's definition — the number
// the debit bills — not §6's strictest reading (output only). When
// the binding names the requesting member itself, both legs post to
// that one account: the usage is metered and journaled, the balance
// is unchanged — work served to yourself earns nothing, and the
// zero-sum invariant holds by construction. A node with no binding
// (or no identity store) posts the same self-dealt shape: the entry
// kept for audit, the balance unchanged. A measured rate above the
// band no longer denies the credit (#336). The entry posts as
// earned, and the verdict rides the metering row, where
// flagPlausibility turns it into a member event. Money moves on
// trust, and the flag opens a conversation the founder can close by
// hand. A zero cost posts nothing — a free model bills no groats,
// and the metering row is that job's record. The post never
// refuses: the job is done and the row stands whether the entry
// posts or not, so a failed append is loud in the log and nothing
// else.
func (r *Relay) postSpend(j *job, prompt, output int64) {
	if r.led == nil || r.cfg.Billing == nil {
		return
	}
	groats := costP(r.cfg.Billing.priceFor(j.model, j.rung), prompt, output)
	if groats == 0 {
		return
	}
	credit := r.creditMember(j)
	// Both accounts must exist for the append's foreign keys; a
	// self-dealt entry needs one.
	parts := []string{j.member}
	if credit != j.member {
		parts = append(parts, credit)
	}
	for _, m := range parts {
		if err := r.led.EnsureMember(m); err != nil {
			r.log.Error("spend entry not written: member ensure failed",
				"job", j.id, "member", m, "err", err)
			return
		}
	}
	if _, err := r.led.Append(ledger.Entry{
		Debit: j.member, Credit: credit, Groats: groats, Kind: "spend",
		Job: j.id, Node: j.nodeID, Model: j.model,
	}); err != nil {
		// The entry is the billing record — a missing entry is
		// loud, never silent, and never absorbed into the client's
		// answer: the job is done, the metering row stands, and the
		// next request's floor check runs on whatever did land.
		r.log.Error("spend entry not written", "job", j.id,
			"member", j.member, "counterparty", credit,
			"groats", groats, "err", err)
	}
}

// creditMember resolves the member a job's serving node pays.
// It is identity's node→member binding (#20), or the requesting
// member when the node has no binding. The latter is the
// self-dealt shape, where both legs post to one account and the
// balance is unchanged.
func (r *Relay) creditMember(j *job) string {
	if r.cfg.Identity != nil {
		if _, m, ok := r.cfg.Identity.Lookup(j.nodeID); ok && m != "" {
			return m
		}
	}
	return j.member
}

// flagPlausibility is what a flagged job leaves behind (#336).
// The measured delivery rate exceeded the model's band ceiling,
// but the credit is not denied. The spend posted as earned, and
// the verdict becomes a member event on the node operator's tab,
// naming the job, the model, the node, and the two rates. It is a
// conversation, not a verdict. The founder reviews flagged jobs
// and reverses a real problem by hand. The rate and ceiling are
// the figures plausibility measured at verdict time, handed in so
// the event and the row cannot disagree.
func (r *Relay) flagPlausibility(j *job, rate, ceiling float64) {
	if r.led == nil {
		return
	}
	credit := r.creditMember(j)
	// The flag targets the node operator, and a self-dealt job has
	// no identified one: with a binding the operator is the
	// requester themselves, and with no binding the node is
	// unidentified. Either way there is no operator to notify, so
	// the flag stays silent — matching the old self-deal void
	// exemption (#336).
	if credit == j.member {
		return
	}
	// member_events.member carries a foreign key to members. On a
	// free model postSpend returns before ensuring anyone, so
	// ensure the operator here rather than let the insert fail.
	if err := r.led.EnsureMember(credit); err != nil {
		r.log.Error("plausibility event not written: member ensure failed",
			"job", j.id, "member", credit, "err", err)
		return
	}
	detail := fmt.Sprintf(
		"job %s on %s from node %s delivered %.0f tok/s, "+
			"above the %.0f tok/s ceiling; check your node's config",
		j.id, j.model, j.nodeID, rate, ceiling,
	)
	if err := r.led.AddMemberEvent(
		credit, ledger.EventPlausibility, detail,
	); err != nil {
		r.log.Error("plausibility event not written", "job", j.id, "err", err)
	}
}
