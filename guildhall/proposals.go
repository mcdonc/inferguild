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
// defaults derived from the draft's measured set — the files' byte
// total, the window's cache allowance, the quant family — so
// "guild catalog approve <member> <model>" is the whole
// ceremony. No technical field is founder-typed.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		for in := range arrivals {
			intakeOne(nodes, led, log, fm, in.nodeID, in.p)
		}
	}()
	return func(nodeID string, p *protocol.ModelPropose) {
		select {
		case arrivals <- intakeArrival{nodeID: nodeID, p: p}:
		default:
			log.Error(
				"model proposal dropped; the intake is backed up — the hall "+
					"never queued it, and the daemon re-sends identical bytes "+
					"only at its next restart or byte change (PROTOCOL §11)",
				"node_id", nodeID, "model", p.Model,
			)
		}
	}
}

// intakeOne queues one arrived draft: the ledger half of the
// intake, run off the read goroutine.
func intakeOne(
	nodes identity.Store,
	led *ledger.Store,
	log *slog.Logger,
	fm *founderMail,
	nodeID string,
	p *protocol.ModelPropose,
) {
	_, member, ok := nodes.Lookup(nodeID)
	if !ok || member == "" {
		log.Error(
			"model proposal refused; node has no member binding",
			"node_id", nodeID, "model", p.Model,
		)
		return
	}
	if err := led.EnsureMember(member); err != nil {
		log.Error("model proposal refused", "member", member, "err", err)
		return
	}
	if _, err := led.ProposeModel(member, nodeID, p, time.Now()); err != nil {
		log.Error(
			"model proposal queue failed",
			"member", member, "node", nodeID, "model", p.Model, "err", err,
		)
		return
	}
	log.Info(
		"model proposal queued",
		"member", member, "node", nodeID, "model", p.Model,
		"container", p.Container, "quant", p.Quant, "context", p.Context,
		"files", len(p.Files),
	)
	// The doorbell (#121): the draft is durable, so the mail is
	// advisory — a failed or absent notice costs a delayed
	// blessing, never a lost draft.
	fm.proposed(member, nodeID, p)
}

// mountProposalRoutes registers the founder's queue surface on
// the guildhall's mux: the founder reads the queue, approves, and
// denies. #191 moves the gate off network locality: when a member
// key store is open, every route mounts behind founderGateOf —
// the founder's member token and the founding-cohort mark decide who
// may act, and a deployment may expose the hall past localhost
// without exposing the queue. A nil gate (no key store, the dev
// loop's --auth=false) keeps the phase-0 posture: the routes stand
// unauthenticated, for the lanes and the local hall.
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

// wireProposalIntake mounts the hub's OnProposal callback when the
// queue exists — the hub cannot be built before the intake's store
// exists, and a hall without the queue drops proposals by the
// ignore rule instead.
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

// proposalQueueOf builds the queue from the boot state, nil when
// the hall holds no ledger or no catalog — the shapes that hold no
// Book of Rates to bless into.
func proposalQueueOf(
	led *ledger.Store,
	catPath string,
	vm *verdictMail,
	log *slog.Logger,
) *proposalQueue {
	if led == nil || catPath == "" {
		return nil
	}
	return &proposalQueue{led: led, path: catPath, vm: vm, log: log}
}

// proposalNote is the boot line's proposal segment (#119): the
// routes that are actually mounted, named — "listening" is a fact,
// not a hope.
func proposalNote(mounted bool) string {
	if !mounted {
		return ""
	}
	return "; model proposals at GET /catalog/proposals (queue), POST " +
		"/catalog/proposals/approve and /deny (guild catalog ...)"
}

// proposalView is the wire shape of one queued draft: every
// technical field pre-filled, the derived defaults spelled, and
// the conflicts the queue can see named — an id the catalog
// already holds with different bytes, or a second member's draft
// of the same id.
type proposalView struct {
	Member         string               `json:"member"`
	Node           string               `json:"node"`
	Model          string               `json:"model"`
	Container      string               `json:"container"`
	Quant          string               `json:"quant"`
	Context        int                  `json:"context"`
	Engine         string               `json:"engine"`
	Files          []protocol.ModelFile `json:"files"`
	Digest         string               `json:"digest"`
	ProposedAt     string               `json:"proposed_at"`
	SuggestedTier  string               `json:"suggested_tier"`
	SuggestedPrice protocol.Price       `json:"suggested_price"`
	Conflicts      []string             `json:"conflicts,omitempty"`
}

// listHandler serves GET /catalog/proposals: every open draft,
// oldest first.
func (q *proposalQueue) listHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		pending, err := q.led.PendingProposals()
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
			out = append(out, q.viewOf(&pending[i], doc))
		}
		writeJSON(w, http.StatusOK, out)
	})
}

// viewOf builds one draft's founder-facing view.
func (q *proposalQueue) viewOf(
	p *ledger.ModelProposal,
	doc catalog.Document,
) proposalView {
	digest, _ := catalog.FilesDigest(p.Files)
	tier, price := SuggestTierPrice(p.Quant, p.Context, p.Files)
	v := proposalView{
		Member:         p.Member,
		Node:           p.Node,
		Model:          p.Model,
		Container:      p.Container,
		Quant:          p.Quant,
		Context:        p.Context,
		Engine:         p.Engine,
		Files:          p.Files,
		Digest:         digest,
		ProposedAt:     p.ProposedAt,
		SuggestedTier:  tier,
		SuggestedPrice: price,
	}
	if e := entryByID(doc, p.Model); e != nil {
		if other, ok := containerDigest(e, p.Container); !ok ||
			!strings.EqualFold(other, digest) {
			v.Conflicts = append(v.Conflicts,
				"the catalog already holds "+p.Model+" with different bytes — "+
					"approval resolves by deny, or by --as a namespaced id")
		}
	}
	others, err := q.led.PendingProposalsForModel(p.Model)
	if err == nil {
		for i := range others {
			o := &others[i]
			if o.Member == p.Member {
				continue
			}
			if od, ok := catalog.FilesDigest(o.Files); ok &&
				!strings.EqualFold(od, digest) {
				v.Conflicts = append(v.Conflicts,
					o.Member+" proposes the same id with different bytes — "+
						"the digests cannot both bless")
			}
		}
	}
	return v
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

// approveHandler serves POST /catalog/proposals/approve: the
// founder's one line. The draft merges into the founder's catalog
// file (a new version — the watch re-signs and republishes), the
// queue records the blessing, and the member's visible events
// carry it. The only fields this call supplies are tier and price;
// everything else was measured on the member's machine.
func (q *proposalQueue) approveHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body approveBody
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).
			Decode(&body); err != nil {
			http.Error(w,
				"the approve call is one JSON object: member, model, and "+
					"optionally tier, price_in, price_out, as",
				http.StatusBadRequest)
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
		p, ok := q.pending(w, body.Member, body.Model)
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
			body.Member, body.Model, ledger.ProposalApproved, "", time.Now(),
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

// merge writes the blessed entry into the founder's file and
// returns the reply. The two refusals: a catalog already holding
// the id with different bytes (the §11 conflict — namespaced id or
// deny, never a silent overwrite), and a founder file that will
// not load. The same-bytes case is the blessing already standing —
// approved with already_blessed set, the queue row resolved by the
// caller.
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
	digest, _ := catalog.FilesDigest(p.Files)
	if e := entryByID(doc, id); e != nil {
		known, ok := containerDigest(e, p.Container)
		if ok && strings.EqualFold(known, digest) {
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
				Note: "the catalog already carries these bytes; the " +
					"queue row is resolved",
			}, true
		}
		if !ok {
			known = "no " + p.Container + " artifact set"
		}
		http.Error(w,
			fmt.Sprintf(
				"catalog conflict on %s: the cataloged entry holds %s, the "+
					"proposal measures %s — deny the proposal or bless it as "+
					"a namespaced id (--as)",
				id, known, digest,
			),
			http.StatusConflict)
		return approveResult{}, false
	}
	entry := catalog.DraftEntry(ledgerProposalOf(p), tier, price)
	entry.ID = id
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

// denyHandler serves POST /catalog/proposals/deny: the draft leaves
// the queue, the ledger records the no with its reason, and the
// member's visible events carry it (#126's verdict mail rides the
// same record). The node's model stays unrouted — nothing in the
// catalog, nothing advertised — and the member sees that honest
// state in guild status.
func (q *proposalQueue) denyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var body denyBody
		if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).
			Decode(&body); err != nil {
			http.Error(w,
				"the deny call is one JSON object: member, model, reason",
				http.StatusBadRequest)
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
		if _, ok := q.pending(w, body.Member, body.Model); !ok {
			return
		}
		if _, err := q.led.DecideProposal(
			body.Member, body.Model, ledger.ProposalDenied, body.Reason,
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

// pending fetches the open draft a decision names, mapping the
// queue's empty answer to 404.
func (q *proposalQueue) pending(
	w http.ResponseWriter,
	member, model string,
) (*ledger.ModelProposal, bool) {
	p, err := q.led.PendingProposal(member, model)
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

// resolvePolicy reads the founder's two fields against the draft's
// measured set: an absent tier takes the derived default, a given
// tier must be one of the table's classes, and an absent price half
// takes the derived one. The draft is the only technical input —
// and it was measured, not typed.
func resolvePolicy(
	w http.ResponseWriter,
	body *approveBody,
	p *ledger.ModelProposal,
) (string, protocol.Price, bool) {
	defTier, defPrice := SuggestTierPrice(p.Quant, p.Context, p.Files)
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

// ledgerProposalOf unwraps a queue row back into the wire draft it
// queued — the shape DraftEntry reads.
func ledgerProposalOf(p *ledger.ModelProposal) *protocol.ModelPropose {
	return &protocol.ModelPropose{
		Model:     p.Model,
		Container: p.Container,
		Quant:     p.Quant,
		Context:   p.Context,
		Engine:    p.Engine,
		Files:     p.Files,
	}
}

// entryByID returns the doc's entry with that id, nil when absent.
func entryByID(doc catalog.Document, id string) *protocol.ModelEntry {
	for i := range doc.Models {
		if doc.Models[i].ID == id {
			return &doc.Models[i]
		}
	}
	return nil
}

// containerDigest returns the entry's artifact-set digest for that
// container format; ok false when the entry holds no set in it.
func containerDigest(
	e *protocol.ModelEntry,
	container string,
) (string, bool) {
	for i := range e.Artifacts {
		if e.Artifacts[i].Format == container {
			return catalog.FilesDigest(e.Artifacts[i].Files)
		}
	}
	return "", false
}

// SuggestTierPrice derives the approval defaults from the draft's
// measured set. The bytes decide the band: the files' byte total
// (summed across shards — the draft carries measured facts, #119,
// not claims to trust) plus a KV-cache allowance the context
// window drives, and the tier is the smallest class whose band
// holds the total. A high-precision quant label climbs one class,
// as it always has — the q8 and floating-point families carry a
// fat KV and activation footprint on top of their heavier weights,
// and the measured bytes already say the same thing.
//
// The price reads the tier table's own column (the out half at
// twice the in half, scaled by the class), doubled for the
// high-precision families — the founder's ladder, kept, now with
// no hiding place outside the table. Defaults are a starting
// point, never a verdict: the founder overrides either by flag,
// and the assembly's price stays a catalog edit away.
// Deterministic by construction — the same draft always suggests
// the same policy.
func SuggestTierPrice(
	quant string,
	context int,
	files []protocol.ModelFile,
) (string, protocol.Price) {
	tier := catalog.SmallestTierFor(tierNeedMiB(files, context)).ID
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
// weights. The number is policy, pinned by DESIGN's own anchor —
// a 14B-q4 (~9 GiB of weights) in t3's 16–24 GB band — not by
// taste: at the anchor's 32k window the allowance adds 8 GiB, and
// 17 GiB lands inside t3 and past t2's ceiling. It is generous on
// purpose, the way placement already thinks and the way the tier
// table stays generous: not every 14B is GQA, and the allowance
// must hold the fat-KV shapes the byte total cannot see.
const kvAllowanceBytesPerToken = 262144 // 0.25 MiB per context token

// The derivation's input bounds. The wire's validation asks only
// for positive values (§11), so nothing upstream stops a proposal
// claiming a 2^45-token window or a 2^62-byte shard — and the
// arithmetic below wraps past int64, which would steer the
// suggestion to the cheapest class. That failure direction is the
// one the catalog exists to catch, so the derivation clamps its
// own inputs and its own running total, leaning on no transport
// constant: a claim far past anything the table can price (a
// 1M-token window, a 1 TiB shard, a petabyte of shards) saturates
// to the table's generous top, never below the honest read.
const (
	maxContextTokens = 1 << 20
	maxShardBytes    = int64(1) << 40
	maxWeightsBytes  = int64(1) << 50
)

// tierNeedMiB folds the draft into one VRAM need, in MiB: the
// weights' byte total plus the window's cache allowance, rounded
// up — the band fit wants the ceiling comparison, and a fraction
// of a MiB is still a MiB the card must find.
func tierNeedMiB(files []protocol.ModelFile, context int) int64 {
	total := int64(0)
	for i := range files {
		b := files[i].Bytes
		if b < 0 {
			b = 0
		}
		if b > maxShardBytes {
			b = maxShardBytes
		}
		total += b
		if total > maxWeightsBytes {
			total = maxWeightsBytes
		}
	}
	if context > maxContextTokens {
		context = maxContextTokens
	}
	if context > 0 {
		total += int64(context) * kvAllowanceBytesPerToken
	}
	return (total + (1 << 20) - 1) >> 20
}

// highPrecision reports whether a quant label carries a
// high-precision marker — the 8-bit and floating-point families
// whose weights roughly double the low-bit quants' footprint. The
// read is a substring scan for the family markers ("q8_0", "fp16"
// match; "q4_k_m" and "ud-q3-k-xl" do not), not a token grammar —
// quant labels are informal, and a marker anywhere in one means
// the fat class.
func highPrecision(quant string) bool {
	q := strings.ToLower(quant)
	for _, prefix := range []string{"q8", "fp", "bf", "f16", "float"} {
		if strings.Contains(q, prefix) {
			return true
		}
	}
	return false
}

// nextTier climbs the tier table one class, capped at t5.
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

// writeJSON answers one small JSON body at status.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(body)
}
