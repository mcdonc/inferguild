// The model-proposal surface (#119): the hall-side half of the
// proposal flow. The daemon drafts its entry and the hub hands the
// frame here (OnProposal); the queue holds the draft in the
// ledger; the founder blesses it over their member token (#191) —
// "guild catalog approve", an HTTP client of the running hall
// behind the founder gate. Approval merges the draft into the
// founder's catalog file
// (version bumped), and the existing catalog watch re-signs and
// republishes catalog.update — no founder-machine step, and the
// draft carries none of the signature's authority until a human
// says yes.
//
// The policy fields are the founder's alone: tier and price, with
// defaults derived from the draft's declared facts — the parameter
// count, the serving-box VRAM, the context window, the quant
// family — so "guild catalog approve <member> <model>" is the
// whole ceremony. No technical field is founder-typed.
//
// The delist (#473) is the merge running in reverse, at the
// member's own hand: the member token gates it, the provenance
// table answers "their own model", and the entry leaves the book
// the same way it entered — file rewrite, version bump, watch
// republish. An entry the founder added by hand has no owner and
// no member can pull it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mcdonc/inferguild/internal/atomicfile"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// proposalQueue is the hall's intake: the hub's proposal callback
// feeding the ledger's queue, and the operator routes deciding it.
// Wired when a ledger and a catalog file are both open — no Book
// of Rates to bless into means no queue worth holding.
type proposalQueue struct {
	led  *ledger.Store
	path string // the founder's catalog file approval rewrites
	log  *slog.Logger

	// vm is the verdict mail (#126): the outcome each decision
	// mails the member. Nil (no inbox configured) mails nothing;
	// the decision itself is unaffected.
	vm *verdictMail

	// fm is the founder's doorbell (#121), reused by the delist
	// (#473): the catalog file is the founder's, and a member's
	// pull of their own entry out of it mails the founder once.
	// Nil (no inbox configured) mails nothing; the delist itself
	// is unaffected.
	fm *founderMail

	// dropNotifier reaches a member's connected nodes with the
	// model.drop directive (#473) and reports how many accepted it
	// and how many nodes the member holds. It runs after the file
	// write, outside the decision mutex: a node's handshake must not
	// hold the approves and delists behind it. Nil (the dev loop's
	// hubless wiring, or no member surface) notifies nothing and
	// reports zero of zero.
	dropNotifier func(
		ctx context.Context, member, model string,
	) (reached, total int, err error)

	// dropAllNotifier is the directive's guild-wide scope (#504): the
	// founder pulling an entry no proposal stands behind cannot know
	// whose machines serve it, so every connected node is told. Nil
	// notifies nothing and reports zero of zero.
	dropAllNotifier func(
		ctx context.Context, model string,
	) (reached, total int, err error)

	// isFounder answers whether a member acts with the founder's
	// prerogative (#504), for the delist's ownership refusal: the
	// founder may pull any entry, owned or not. Nil (no member
	// surface) answers false for everyone.
	isFounder func(ctx context.Context, member string) (bool, error)

	// decideMu serializes one founder decision: the pending read,
	// the file merge (Load → validate → atomic write), and the
	// ledger decide run as one step — net/http runs handlers
	// concurrently, and two interleaved approves would each compute
	// "version+1" from the same loaded file, the loser's entry
	// vanishing while its row reads approved. Denied decisions hold
	// the same lock: the deny's answer must not interleave with an
	// approve's file write.
	decideMu sync.Mutex
}

// intakeArrival is one proposal's arrival at the queue: who sent
// it, and the draft.
type intakeArrival struct {
	nodeID string
	p      *protocol.ModelPropose
}

// intakeBuffer is the handoff channel's depth — drafts arrive at
// human pace (one per uncataloged model per catalog change), so a
// backed-up intake is a broken store, not a burst. Overflow drops
// loudly: the proposing daemon re-proposes after the next accepted
// catalog.
const intakeBuffer = 64

// proposalIntakeOf builds the hub's OnProposal callback. The frame
// arrives on the session's read goroutine, which must not block —
// so the callback only hands off (one channel send, bounded), and
// the hall's own goroutine does the ledger work: resolve the node
// to its member (the proposal is attributed to the member the node
// belongs to), make sure the ledger knows the member, and queue
// the draft. A node with no member binding is refused — the queue
// keys on the member, and "guild catalog approve <member>
// <model>" needs one.
func proposalIntakeOf(
	nodes identity.Store,
	led *ledger.Store,
	log *slog.Logger,
	fm *founderMail,
) func(nodeID string, p *protocol.ModelPropose) {
	arrivals := make(chan intakeArrival, intakeBuffer)
	go func() {
		// The intake consumer is a background worker for the
		// process's lifetime: the arrivals channel is never closed,
		// and the hall's shutdown does not currently cut it.
		ctx := context.Background()
		for in := range arrivals {
			intakeOne(ctx, nodes, led, log, fm, in.nodeID, in.p)
		}
	}()
	return func(nodeID string, p *protocol.ModelPropose) {
		select {
		case arrivals <- intakeArrival{nodeID: nodeID, p: p}:
		default:
			log.Error(
				"model proposal dropped; the intake is backed up — the hall "+
					"never queued it, and the daemon re-sends identical facts "+
					"only at its next restart or fact change (PROTOCOL §11)",
				"node_id", nodeID, "model", p.Model,
			)
		}
	}
}

func intakeOne(
	ctx context.Context,
	nodes identity.Store,
	led *ledger.Store,
	log *slog.Logger,
	fm *founderMail,
	nodeID string,
	p *protocol.ModelPropose,
) {
	_, member, ok, err := nodes.Lookup(ctx, nodeID)
	if err != nil {
		log.Error("model proposal refused; the node lookup failed",
			"node_id", nodeID, "model", p.Model, "err", err)
		return
	}
	if !ok || member == "" {
		log.Error(
			"model proposal refused; node has no member binding",
			"node_id", nodeID, "model", p.Model,
		)
		return
	}
	if err := led.EnsureMember(ctx, member); err != nil {
		log.Error("model proposal refused", "member", member, "err", err)
		return
	}
	// One lane (#540): the declared facts are the draft, and any
	// bytes are dropped on arrival. The wire still admits an old
	// daemon's measured shape (the legacy fields stand until the
	// wire sub-issue), so the intake clears them before the row is
	// written — the queue holds facts, never a measured set. The row
	// carries the member's word; zero is the honest unstated value.
	p.Container = ""
	p.Files = nil
	written, replaced, err := led.ProposeModel(
		ctx, member, nodeID, p, p.Params, p.VRAMTotalMB, time.Now(),
	)
	if err != nil {
		log.Error(
			"model proposal queue failed",
			"member", member, "node", nodeID, "model", p.Model, "err", err,
		)
		return
	}
	log.Info(
		"model proposal queued",
		"member", member, "node", nodeID, "model", p.Model,
		"quant", p.Quant, "context", p.Context,
		"params", p.Params, "vram_mib", p.VRAMTotalMB,
		"engine", p.Engine,
	)
	// The doorbell (#121): the draft is durable, so the mail is
	// advisory — a failed or absent notice costs a delayed
	// blessing, never a lost draft. It rings once per draft, not
	// once per arrival (#523): a re-send that replaced an identical
	// standing draft is the member's same word arriving again, and
	// the founder hears it once. A fresh draft, or a re-send whose
	// declared facts changed, rings it.
	if replaced == nil || draftChanged(replaced, &written) {
		fm.proposed(member, nodeID, p)
	}
}

// draftChanged reports whether the written draft differs from the
// standing one it replaced in any declared fact: the node that sent
// it, the quant, the context window, the engine, the parameter
// count, or the serving-box VRAM. proposed_at is the arrival stamp,
// not content — a re-send that changes nothing else is the member's
// same word, and the notice for it has already rung.
func draftChanged(standing, written *ledger.ModelProposal) bool {
	return standing.Node != written.Node ||
		standing.Quant != written.Quant ||
		standing.Context != written.Context ||
		standing.Engine != written.Engine ||
		standing.Params != written.Params ||
		standing.VRAMTotalMB != written.VRAMTotalMB
}

func mountProposalRoutes(
	mux *http.ServeMux,
	q *proposalQueue,
	gate func(http.Handler) http.Handler,
) {
	if q == nil {
		return
	}
	gateOf := func(h http.Handler) http.Handler {
		if gate == nil {
			return h
		}
		return gate(h)
	}
	mux.Handle("GET /catalog/proposals", gateOf(q.listHandler()))
	mux.Handle("POST /catalog/proposals/approve", gateOf(q.approveHandler()))
	mux.Handle("POST /catalog/proposals/deny", gateOf(q.denyHandler()))
}

func wireProposalIntake(
	cfg *hub.Config,
	pq *proposalQueue,
	nodes identity.Store,
	led *ledger.Store,
	log *slog.Logger,
	fm *founderMail,
) {
	if pq == nil {
		return
	}
	cfg.OnProposal = proposalIntakeOf(nodes, led, log, fm)
}

func proposalQueueOf(
	led *ledger.Store,
	catPath string,
	vm *verdictMail,
	fm *founderMail,
	log *slog.Logger,
) *proposalQueue {
	if led == nil || catPath == "" {
		return nil
	}
	return &proposalQueue{
		led: led, path: catPath, vm: vm, fm: fm, log: log,
	}
}

func proposalNote(mounted bool) string {
	if !mounted {
		return ""
	}
	return "model proposals at GET /catalog/proposals (queue), POST " +
		"/catalog/proposals/approve and /deny (guild catalog ...)"
}

// proposalView is the wire shape of one queued draft: the declared
// facts pre-filled, the derived defaults spelled, and the conflicts
// the queue can see named — the catalog's entry holding different
// declared facts, or a rival draft stating different ones (#540).
type proposalView struct {
	Member         string         `json:"member"`
	Node           string         `json:"node"`
	Model          string         `json:"model"`
	Quant          string         `json:"quant"`
	Context        int            `json:"context"`
	Params         int            `json:"params"`
	VRAMTotalMB    int            `json:"vram_total_mb"`
	Engine         string         `json:"engine"`
	ProposedAt     string         `json:"proposed_at"`
	SuggestedTier  string         `json:"suggested_tier"`
	SuggestedPrice protocol.Price `json:"suggested_price"`
	Conflicts      []string       `json:"conflicts,omitempty"`
}

func (q *proposalQueue) listHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		pending, err := q.led.PendingProposals(req.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		doc, derr := catalog.Load(q.path)
		if derr != nil {
			http.Error(w, derr.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]proposalView, 0, len(pending))
		for i := range pending {
			out = append(out, q.viewOf(req.Context(), &pending[i], doc))
		}
		writeJSON(w, http.StatusOK, out)
	})
}

func (q *proposalQueue) viewOf(
	ctx context.Context,
	p *ledger.ModelProposal,
	doc catalog.Document,
) proposalView {
	tier, price := SuggestTierPrice(p.Quant, p.Context, p.Params, p.VRAMTotalMB)
	v := proposalView{
		Member:         p.Member,
		Node:           p.Node,
		Model:          p.Model,
		Quant:          p.Quant,
		Context:        p.Context,
		Params:         p.Params,
		VRAMTotalMB:    p.VRAMTotalMB,
		Engine:         p.Engine,
		ProposedAt:     p.ProposedAt,
		SuggestedTier:  tier,
		SuggestedPrice: price,
	}
	if e := entryByID(doc, p.Model); e != nil {
		// The catalog's entry is the whole compare (#540): its stated
		// facts arbitrate the draft's, and matching facts resolve as
		// already blessed.
		v.Conflicts = append(v.Conflicts, declaredEntryConflict(e, p)...)
	}
	others, err := q.led.PendingProposalsForModel(ctx, p.Model)
	if err == nil {
		for i := range others {
			o := &others[i]
			if o.Member == p.Member {
				continue
			}
			// Two drafts of one id compare their stated facts (#540):
			// quant and context are the facts an entry will carry,
			// and both cannot bless one id with different ones.
			if !strings.EqualFold(o.Quant, p.Quant) ||
				o.Context != p.Context {
				v.Conflicts = append(v.Conflicts,
					o.Member+" proposes the same id with different "+
						"declared facts — both cannot bless")
			}
		}
	}
	return v
}

// declaredEntryConflict states the catalog's conflict with the
// draft (#540), the queue's mirror of the approve merge's own
// compare. The entry's quant and context arbitrate the draft's —
// the only facts a cataloged entry holds. Nil means no conflict:
// the stated facts match, so approve resolves the row as already
// blessed.
func declaredEntryConflict(
	e *protocol.ModelEntry,
	p *ledger.ModelProposal,
) []string {
	if e.Quant != "" && !strings.EqualFold(e.Quant, p.Quant) ||
		e.Context != 0 && e.Context != p.Context {
		return []string{
			"the catalog already holds " + p.Model +
				" with different declared facts — approval resolves by " +
				"deny, or by --as a namespaced id",
		}
	}
	return nil
}

// declaredMerge resolves a proposal against an entry the catalog
// already holds (#540). An entry whose stated facts match the
// draft's is the queue's AlreadyBlessed: the standing entry's own
// policy resolves the queue row. Facts that differ refuse the
// merge, and the refusal names the same deny-or-namespace
// remedies the queue view shows.
func declaredMerge(
	w http.ResponseWriter,
	e *protocol.ModelEntry,
	p *ledger.ModelProposal,
	id string,
	doc catalog.Document,
) (approveResult, bool) {
	if (e.Quant == "" || strings.EqualFold(e.Quant, p.Quant)) &&
		(e.Context == 0 || e.Context == p.Context) {
		return approveResult{
			Approved:       true,
			AlreadyBlessed: true,
			Member:         p.Member,
			Model:          p.Model,
			EntryID:        id,
			// The standing entry's own policy, not this call's
			// flags: the file's words are the blessing's (#126's
			// mail reads the same two fields).
			Tier:           e.TierMin,
			Price:          e.Price,
			CatalogVersion: doc.Version,
			Note: "the catalog already carries these declared " +
				"facts; the queue row is resolved",
		}, true
	}
	http.Error(w,
		"catalog conflict on "+id+": the cataloged entry's declared "+
			"facts differ from the proposal's — deny the proposal "+
			"or bless it as a namespaced id (--as)",
		http.StatusConflict)
	return approveResult{}, false
}

// approveBody is the approve call's JSON: the member+model to
// decide, the two policy fields (absent: the derived defaults),
// and the collision resolution — "as" blesses under a fresh,
// namespaced id.
type approveBody struct {
	Member   string `json:"member"`
	Model    string `json:"model"`
	Tier     string `json:"tier"`
	PriceIn  *int64 `json:"price_in"`
	PriceOut *int64 `json:"price_out"`
	As       string `json:"as"`
}

func (q *proposalQueue) approveHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body approveBody
		if !decodeBody(w, req, &body,
			"the approve call is one JSON object: member, model, and "+
				"optionally tier, price_in, price_out, as",
		) {
			return
		}
		body.Member = strings.TrimSpace(body.Member)
		body.Model = strings.TrimSpace(body.Model)
		body.As = strings.TrimSpace(body.As)
		if body.Member == "" || body.Model == "" {
			http.Error(w, "approve needs member and model", http.StatusBadRequest)
			return
		}
		q.decideMu.Lock()
		defer q.decideMu.Unlock()
		p, ok := q.pending(req.Context(), w, body.Member, body.Model)
		if !ok {
			return
		}
		tier, price, ok := resolvePolicy(w, &body, p)
		if !ok {
			return
		}
		id := body.Model
		if body.As != "" {
			id = body.As
		}
		result, ok := q.merge(w, p, id, tier, price)
		if !ok {
			return
		}
		// A row already decided is not an error: the blessing stands,
		// the reply says so, and no second mail fires. Today this
		// arm is defensive only — every decision holds decideMu, and
		// the pending() gate above already 404s a decided row, so
		// DecideProposal cannot answer ErrNotPending here. Exactly-once
		// for the verdict mail rests on that gate and the mutex; this
		// arm keeps the handler correct if a second deciding surface
		// ever lands without the lock.
		fresh := true
		if _, err := q.led.DecideProposal(
			req.Context(),
			body.Member, body.Model, ledger.ProposalApproved, "", id,
			time.Now(),
		); err != nil {
			if !errors.Is(err, ledger.ErrNotPending) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			fresh = false
		}
		if fresh {
			// The mail reads merge's result, not this call's resolved
			// flags: on the already-blessed path the standing entry's
			// own policy is the blessing's, and the reply and the mail
			// must tell the member the same words.
			q.vm.approved(
				body.Member, result.EntryID, body.Model,
				result.Tier, result.Price,
			)
		}
		q.log.Info("model proposal approved",
			"member", body.Member, "model", body.Model, "as", id,
			"tier", tier,
			"price_in", price.InPer1k, "price_out", price.OutPer1k,
			"catalog_version", result.CatalogVersion)
		writeJSON(w, http.StatusOK, result)
	})
}

// approveResult is the approve call's reply: what was blessed, into
// what, and how it reaches the nodes — the watch republishes within
// its poll interval, no restart.
type approveResult struct {
	Approved       bool           `json:"approved"`
	AlreadyBlessed bool           `json:"already_blessed,omitempty"`
	Member         string         `json:"member"`
	Model          string         `json:"model"`
	EntryID        string         `json:"entry_id"`
	Tier           string         `json:"tier"`
	Price          protocol.Price `json:"price"`
	CatalogVersion int            `json:"catalog_version"`
	Note           string         `json:"note"`
}

func (q *proposalQueue) merge(
	w http.ResponseWriter,
	p *ledger.ModelProposal,
	id, tier string,
	price protocol.Price,
) (approveResult, bool) {
	doc, err := catalog.Load(q.path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return approveResult{}, false
	}
	if e := entryByID(doc, id); e != nil {
		// The cataloged entry's declared facts arbitrate (#540):
		// matching facts resolve the row, differing ones refuse
		// the merge.
		return declaredMerge(w, e, p, id, doc)
	}
	entry := catalog.DraftEntry(id, p.Quant, p.Context, tier, price)
	next := catalog.Document{
		Version: doc.Version + 1,
		Models:  append(doc.Models, entry),
	}
	if err := catalog.Validate(next); err != nil {
		// The draft passed the wire's shape and the founder's file
		// loaded clean, so a refusal here is a bug, not an input —
		// but the file is never written unvalidated.
		http.Error(w,
			"the merged catalog does not validate: "+err.Error(),
			http.StatusInternalServerError)
		return approveResult{}, false
	}
	b, err := json.MarshalIndent(next, "", " ")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return approveResult{}, false
	}
	mode := os.FileMode(0o644)
	if st, serr := os.Stat(q.path); serr == nil {
		mode = st.Mode().Perm()
	}
	if err := atomicfile.WriteMode(q.path, b, mode); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return approveResult{}, false
	}
	return approveResult{
		Approved:       true,
		Member:         p.Member,
		Model:          p.Model,
		EntryID:        id,
		Tier:           tier,
		Price:          price,
		CatalogVersion: next.Version,
		Note: "the catalog watch re-signs and republishes within its " +
			"poll interval — the proposing node serves after the next " +
			"catalog.update, no restart",
	}, true
}

// denyBody is the deny call's JSON: the member+model and the
// required reason — the honest no says why.
type denyBody struct {
	Member string `json:"member"`
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

func (q *proposalQueue) denyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body denyBody
		if !decodeBody(w, req, &body,
			"the deny call is one JSON object: member, model, reason",
		) {
			return
		}
		body.Member = strings.TrimSpace(body.Member)
		body.Model = strings.TrimSpace(body.Model)
		body.Reason = strings.TrimSpace(body.Reason)
		if body.Member == "" || body.Model == "" {
			http.Error(w, "deny needs member and model", http.StatusBadRequest)
			return
		}
		if body.Reason == "" {
			http.Error(w,
				"a deny carries its reason — the honest no says why",
				http.StatusBadRequest)
			return
		}
		q.decideMu.Lock()
		defer q.decideMu.Unlock()
		if _, ok := q.pending(req.Context(), w, body.Member, body.Model); !ok {
			return
		}
		if _, err := q.led.DecideProposal(
			req.Context(),
			body.Member, body.Model, ledger.ProposalDenied, body.Reason, "",
			time.Now(),
		); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// The verdict mail (#126): the honest no travels with its
		// reason. Advisory and best-effort — the denial above is
		// already recorded, and a failed send is one log line.
		q.vm.denied(body.Member, body.Model, body.Reason)
		q.log.Info("model proposal denied",
			"member", body.Member, "model", body.Model, "reason", body.Reason)
		writeJSON(w, http.StatusOK, map[string]any{
			"denied": true,
			"member": body.Member,
			"model":  body.Model,
			"reason": body.Reason,
		})
	})
}

func (q *proposalQueue) pending(
	ctx context.Context,
	w http.ResponseWriter,
	member, model string,
) (*ledger.ModelProposal, bool) {
	p, err := q.led.PendingProposal(ctx, member, model)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	if p == nil {
		http.Error(w,
			"no pending proposal for "+member+" / "+model,
			http.StatusNotFound)
		return nil, false
	}
	return p, true
}

func resolvePolicy(
	w http.ResponseWriter,
	body *approveBody,
	p *ledger.ModelProposal,
) (string, protocol.Price, bool) {
	defTier, defPrice := SuggestTierPrice(
		p.Quant, p.Context, p.Params, p.VRAMTotalMB,
	)
	tier := defTier
	if body.Tier != "" {
		if _, ok := catalog.TierOf(body.Tier); !ok {
			http.Error(w,
				body.Tier+" is not one of the tier table's classes (t1–t5)",
				http.StatusBadRequest)
			return "", protocol.Price{}, false
		}
		tier = body.Tier
	}
	price := defPrice
	if body.PriceIn != nil {
		if *body.PriceIn < 0 {
			http.Error(w,
				"price_in cannot be negative — groats per K-token never pay "+
					"members to spend",
				http.StatusBadRequest)
			return "", protocol.Price{}, false
		}
		price.InPer1k = *body.PriceIn
	}
	if body.PriceOut != nil {
		if *body.PriceOut < 0 {
			http.Error(w,
				"price_out cannot be negative — groats per K-token never pay "+
					"members to spend",
				http.StatusBadRequest)
			return "", protocol.Price{}, false
		}
		price.OutPer1k = *body.PriceOut
	}
	return tier, price, true
}

func entryByID(doc catalog.Document, id string) *protocol.ModelEntry {
	for i := range doc.Models {
		if doc.Models[i].ID == id {
			return &doc.Models[i]
		}
	}
	return nil
}

// SuggestTierPrice derives the approval defaults from the draft's
// declared facts (#540). Params stated: the weights read as the
// parameter count times the quant family's bits per parameter.
// Params unstated: the weights read as the stated serving-box VRAM.
// Neither stated: only the KV-cache allowance the context window
// drives. The tier is the smallest class whose band holds the
// total. A high-precision quant label climbs one class, as it
// always has — the q8 and floating-point families carry a fat KV
// and activation footprint on top of their heavier weights. The
// climb is a footprint policy, not a weights read: it fires on
// every fp label including the 4-bit ones, whose light weights
// understate the box's real footprint most, so the headroom
// matters more there, not less.
//
// The price reads the tier table's own column (the out half at
// twice the in half, scaled by the class), doubled for the
// high-precision families — the founder's ladder, kept. Defaults
// are a starting point, never a verdict: the founder overrides
// either by flag, and the assembly's price stays a catalog edit
// away. Deterministic by construction — the same draft always
// suggests the same policy.
func SuggestTierPrice(
	quant string,
	context, params, vramMiB int,
) (string, protocol.Price) {
	tier := catalog.SmallestTierFor(
		tierNeedMiB(quant, context, params, vramMiB),
	).ID
	price, _ := catalog.TierPrice(tier)
	if highPrecision(quant) {
		if tier != "t5" {
			tier = nextTier(tier)
		}
		price.InPer1k *= 2
		price.OutPer1k *= 2
	}
	return tier, price
}

// kvAllowanceBytesPerToken is the KV-cache allowance's factor:
// bytes of cache budgeted per context token, on top of the
// weights. The number is policy, generous on the same rule the
// tier table keeps — not every 14B is GQA, and the allowance must
// hold the fat-KV shapes a parameter count cannot see. At the
// DESIGN anchor's shape, a 14B-q4 at a 32k window, it adds 8 GiB
// of cache to the 7 GiB the declared params read; that 15 GiB
// need lands inside t2, one class under the anchor's old t3 — the
// measured-file weights read carried more than the params read
// does, and the founder's override stays the fine placement.
const kvAllowanceBytesPerToken = 262144 // 0.25 MiB per context token

// The derivation's input bounds. The wire's validation asks only
// for positive values (§11), so nothing upstream stops a proposal
// claiming a 2^45-token window or a 2^62-parameter count — and the
// arithmetic below would wrap past int64, which would steer the
// suggestion to the cheapest class. That failure direction is the
// one the catalog exists to catch, so the derivation clamps its
// own inputs, leaning on no transport constant: a claim far past
// anything the table can price (a 1M-token window, a four-trillion
// parameter draft, a petabyte of serving box) saturates to the
// table's generous top, never below the honest read.
const (
	maxContextTokens = 1 << 20
	maxParams        = int64(1) << 42
	maxVRAMMiB       = int64(1) << 30 // 1 PiB of serving box
)

func tierNeedMiB(quant string, context, params, vramMiB int) int64 {
	total := int64(0)
	if params > 0 {
		n := int64(params)
		if n > maxParams {
			n = maxParams
		}
		total += n * quantBitsPerParam(quant) / 8
	} else if vramMiB > 0 {
		m := int64(vramMiB)
		if m > maxVRAMMiB {
			m = maxVRAMMiB
		}
		total += m << 20
	}
	if context > maxContextTokens {
		context = maxContextTokens
	}
	if context > 0 {
		total += int64(context) * kvAllowanceBytesPerToken
	}
	return (total + (1 << 20) - 1) >> 20
}

// quantBitsPerParam maps a quant label's family to the bits one
// parameter of its weights occupies. The q families name their own
// width — the digit after the q ("q4_k_m", "iq3_xs", "iq1_s") —
// the fp4 and fp8 families store 4 and 8, and the 16-bit
// floating-point families (fp16, bf16, float) store 16. Anything
// unrecognized reads as the q4 family's 4, the label most drafts
// carry and the honest floor for the unknown.
func quantBitsPerParam(quant string) int64 {
	q := strings.ToLower(quant)
	if strings.Contains(q, "fp4") {
		return 4
	}
	if strings.Contains(q, "fp8") {
		return 8
	}
	for _, prefix := range []string{"fp", "bf", "f16", "float"} {
		if strings.Contains(q, prefix) {
			return 16
		}
	}
	for i := 0; i+1 < len(q); i++ {
		if q[i] == 'q' && q[i+1] >= '1' && q[i+1] <= '8' {
			return int64(q[i+1] - '0')
		}
	}
	return 4
}

func highPrecision(quant string) bool {
	q := strings.ToLower(quant)
	for _, prefix := range []string{"q8", "fp", "bf", "f16", "float"} {
		if strings.Contains(q, prefix) {
			return true
		}
	}
	return false
}

func nextTier(tier string) string {
	switch tier {
	case "t1":
		return "t2"
	case "t2":
		return "t3"
	case "t3":
		return "t4"
	}
	return "t5"
}

// writeJSON sends body as indented JSON under the given status.
// Every guildhall JSON response goes through here, so the content
// type is set in one place and the encode error is handled once.
// A failed encode means the client is already gone; there is nothing
// left to report.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}
