package relay

import (
	"fmt"
	"math"
	"net/http"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// Billing is #34's phase-0 price seam: groats per K-token, one rate
// per model with a default, the floor a member without a floors row
// falls back to, and the worst-case token budget a request that
// omits max_tokens is priced at — never zero, because an absent cap
// is a big cap, not a free one. The Book of Rates replaces the rate
// half with signed-manifest prices later; the posting path and the
// floor rule do not change when it does. nil on the Config: no
// floor check and no journal posting — #33's metering behavior,
// unchanged.
type Billing struct {
	Rates        map[string]int64 // groats per 1,000 tokens, per model; an explicit entry wins, 0 included
	RateDefault  int64            // groats per 1,000 tokens when the model has no rate entry
	FloorDefault int64            // groats, ≤ 0, when the member has no floors row
	MaxTokens    int64            // worst-case tokens when the request omits max_tokens

	// Bands is #36's plausibility seam: per-model ceilings in
	// delivered tokens per second. An answer whose measured rate
	// exceeds the ceiling has its credit leg voided — the cheapest
	// cheat is substitution, an 8B under a 32B's name, ~3× too
	// fast. The manifest's performance-class tier replaces the
	// seam later; the check's shape does not change. An explicit
	// entry wins; BandDefault serves models without one; a
	// non-positive ceiling (the unset default) judges nothing —
	// void only what a band says is impossible, and the ceiling is
	// generous: the void is for the impossible, not the impressive.
	Bands       map[string]float64
	BandDefault float64
}

// rate is the model's groats per K-token.
func (b *Billing) rate(model string) int64 {
	if r, ok := b.Rates[model]; ok {
		return r
	}
	return b.RateDefault
}

// cost prices a delivered count at the model's rate: count ×
// groats-per-K, rounded up — a nonzero delivery at a nonzero rate
// always costs at least one grot. A zero rate (a free model) or a
// zero count prices at zero. A product the integer type cannot
// hold prices at the ceiling, never at a wrapped negative: the
// client's max_tokens is unvalidated upstream, and a wrapped
// estimate would wave an unpriceable worst case through the gate.
func (b *Billing) cost(model string, tokens int64) int64 {
	r := b.rate(model)
	if r <= 0 || tokens <= 0 {
		return 0
	}
	if tokens > (math.MaxInt64-999)/r {
		return math.MaxInt64
	}
	return (tokens*r + 999) / 1000
}

// estimate is the pre-flight worst case: the request's max_tokens,
// or the config budget when the request omits it (or names a
// non-positive one — the same dodge, the same answer), at the
// model's rate. The prompt's own tokens are not in it: max_tokens
// bounds the completion, and phase 0's estimate errs only low, by
// the prompt, never high — the floor's slack is for that.
func (b *Billing) estimate(model string, req protocol.ChatRequest) int64 {
	cap := b.MaxTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		cap = int64(*req.MaxTokens)
	}
	return b.cost(model, cap)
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
func (r *Relay) preflight(w http.ResponseWriter, member, model string, creq protocol.ChatRequest) bool {
	if r.led == nil || r.cfg.Billing == nil {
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
		// store that cannot say the moot's number falls back to the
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
		worst := fmt.Sprintf("worst-case %d groats", est)
		if est == math.MaxInt64 {
			worst = "an unpriceable worst case"
		}
		writeHTTPError(w, http.StatusPaymentRequired, "insufficient_quota", "below_floor",
			fmt.Sprintf("member %s: balance %d groats minus %s for model %s is below your floor of %d groats",
				member, bal, worst, model, floor))
		return false
	}
	return true
}

// sharpened is #36's verdict: was this job's measured delivery
// rate above the model's band ceiling? The measurement is the
// gateway's alone — delivered output tokens over the relay's own
// first-to-last delta window — never the node's count (its
// usage_report is audit data) and never its clock (the envelope
// timestamps are never read). No band, no window (a one-delta
// answer), or no delivered output is not judged; a rate exactly at
// the ceiling is inside it.
func (b *Billing) sharpened(model string, m *meter) bool {
	ceiling := b.BandDefault
	if c, ok := b.Bands[model]; ok {
		ceiling = c
	}
	if ceiling <= 0 {
		return false
	}
	w, ok := m.window()
	if !ok {
		return false
	}
	tokens := m.outputTokens()
	if tokens <= 0 {
		return false
	}
	return float64(tokens)/w.Seconds() > ceiling
}

// postSpend is the terminal posting (#34, its credit rules
// refined by #35, its plausibility verdict by #36): the metering
// row's count is priced and posted
// as one double entry — debit the requesting member, credit the
// serving node's member from identity's node→member binding
// (#20). The credit leg obeys PROTOCOL §6. Its amount is the
// delivered count — the same number the debit bills, from the
// same row: a stream abandoned mid-way earns half, a connection
// that dies mid-stream earns what had been delivered, and the
// node's usage_report is never an input (it stays in the row,
// audit data for the plausibility check). The prompt half rides
// both legs too, by the issue's definition — the number the debit
// bills — not §6's strictest reading (output only). When the
// binding names
// the requesting member itself, both legs post to that one
// account: the usage is metered and journaled, the balance is
// unchanged — work served to yourself earns nothing, and the
// zero-sum invariant holds by construction. A node with no
// binding (or no identity store) posts the same self-dealt shape:
// the entry kept for audit, the balance unchanged. A measured
// rate above the band voids the credit leg — but only when there
// is one: a void denies an earner, and a self-dealt entry has
// none, so it posts unvoided and the #35 net-zero stands (the
// verdict still lives on the row, sharpened per node). A voided
// entry posts with Voided set — the debit stands, the
// counterparty's balance never moves, and the replayed balances
// dip below zero by the voided groats (the burn, honest: no
// minting sink absorbs fraud). A
// zero cost posts nothing — a free model bills no groats, and the
// metering row is that job's record. The post never refuses: a
// job that was served and metered is paid for, so a failed
// append is loud in the log and nothing else.
func (r *Relay) postSpend(j *job, tokens int64, voided bool) {
	if r.led == nil || r.cfg.Billing == nil {
		return
	}
	groats := r.cfg.Billing.cost(j.model, tokens)
	if groats == 0 {
		return
	}
	credit := j.member
	if r.cfg.Identity != nil {
		if _, m, ok := r.cfg.Identity.Lookup(j.nodeID); ok && m != "" {
			credit = m
		}
	}
	// A self-dealt entry has no earner to deny: the void targets
	// the credit leg, and there is none.
	voided = voided && credit != j.member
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
		Job: j.id, Node: j.nodeID, Model: j.model, Voided: voided,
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
