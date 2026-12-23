package relay

// The models endpoint (issue #45): GET /v1/models, the Book of
// Rates as an API, beside the chat endpoint. DESIGN's client-
// integration conventions govern it — the guild is an
// OpenAI-compatible provider, so every existing client (coding
// agents included) reads the model list and picks from it.
//
// What each entry carries, and why:
//
//   - The id is the manifest's id, verbatim — the routing
//     contract, boring on purpose (base model + quant; the -spot
//     suffix is reserved for the phase-1 queue class).
//   - The label leaks live state for clients that render it: how
//     many nodes are hot (connected and active, advertising the
//     model — a slot at a rung that claims no bytes counts as it
//     routes; a hash-verified slot's digest must attest; a fully
//     booked guild can read "N nodes hot" and still 404 at
//     dispatch, which wants a free slot too) and how many jobs the
//     hot nodes report queued.
//   - rank is present and stable: the founder's curation order,
//     so pickers and search keep a deterministic order and the
//     spot siblings of phase 1 have a slot to sort below their
//     interactive twins.
//   - Cost is published at groat face value — the manifest price,
//     no conversion, no hiding — in x-guild-* fields. Standard
//     clients ignore unknown fields (the OpenAI tolerance rule,
//     both ways); guild tooling reads the rates directly.
//   - The context window rides in x-guild-context, the manifest's
//     own number (#188): clients that map the list to model
//     definitions (pi's provider extension) need a window, and a
//     hard-coded one is exactly the drift the live list exists to
//     end.
//
// The list serves the served set (#179): the intersection of the
// Book of Rates with what connected nodes are serving right now —
// OpenAI semantics, "what can I call right now". A catalog entry
// with zero hot nodes is absent (routing would 404 it; advertising
// an unroutable model as plain-available was the lie the 404
// exposed), and a model the catalog does not list never appears
// (the guild never priced it — the router's own membership rule).
// Hot is the router's own hot, gate for gate: a slot counts when
// the router would route it hot (model advertised, digest attested
// at the hash rung — #44's gate, scoped to the rung that claims
// hashed bytes, exactly as judge applies it), and deliberately
// short of dispatchability (a fully booked guild lists its models
// and queues at dispatch). The full catalog still reaches members
// without this endpoint — §4's catalog.update carries the whole
// signed Book of Rates to every connected daemon, which is the
// surface members read to decide what to serve. This endpoint is
// the callable truth, not the brochure. No catalog configured: an
// empty list — an honest nothing.
//
// The shrink when a node disconnects is accepted behavior (#179):
// clients treat an unlisted model as uncalled, which is what they
// should have done anyway.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// modelsOwnedBy is the entries' owned_by: the guild itself — every
// catalog model is guild-approved by construction (the signed Book
// of Rates), so there is no finer owner to name.
const modelsOwnedBy = "inferguild"

// modelsList is the OpenAI list shape: object "list" wrapping the
// data array.
type modelsList struct {
	Object string        `json:"object"`
	Data   []modelObject `json:"data"`
}

// modelObject is one OpenAI model entry with the guild's additive
// extensions. The first four fields are the OpenAI contract; the
// rest are additive — standard clients ignore them, guild tooling
// reads them.
type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`

	Label string `json:"label"` // live state for clients that render it
	// Rank keeps the entry's catalog curation index even when
	// unserved siblings are omitted (#179), so ranks are stable
	// across served-set churn; spot sorts below interactive.
	Rank int `json:"rank"`

	// The rate details, at groat face value — the manifest price's
	// in and out halves, integer groats per 1,000 tokens.
	XGuildPriceInPer1k  int64 `json:"x-guild-price-in-per-1k"`
	XGuildPriceOutPer1k int64 `json:"x-guild-price-out-per-1k"`

	XGuildNodes int `json:"x-guild-nodes"` // nodes hot
	// jobs queued at the hot nodes
	XGuildQueueDepth int `json:"x-guild-queue-depth"`

	// XGuildMaxOutputTokens is the entry's output cap (#236): the
	// tokens one reply may spend, the catalog's own number so
	// clients send it as max_tokens instead of guessing. Zero: the
	// entry names none — the client falls back to its own constant.
	XGuildMaxOutputTokens int `json:"x-guild-max-output-tokens"`

	// XGuildReasoning marks a thinking model (#236): it spends
	// tokens in reasoning_content before it answers. False (absent,
	// the omitempty contract): a straight instruct model.
	XGuildReasoning bool `json:"x-guild-reasoning,omitempty"`

	// XGuildContext is the entry's catalog context window (#188):
	// the manifest's own number, so clients map a real window
	// instead of a guess. Zero: the entry names none — the client
	// falls back to its own default.
	XGuildContext int `json:"x-guild-context"`
}

// ModelsHandler serves GET /v1/models. Mount beside the chat
// endpoint; the guildhall's mux owns the paths. The same
// api-key gate guards both client-facing routes (#53, #133):
// the Book of Rates leaks live state, so it is no more public than
// the chat surface — and a member token opens neither, the account
// root's old OpenAI-surface job now the API key's.
func (r *Relay) ModelsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeHTTPError(
				w,
				http.StatusMethodNotAllowed,
				"invalid_request_error",
				"method_not_allowed",
				"GET /v1/models only",
			)
			return
		}
		if _, _, ok := r.authMember(w, req); !ok {
			return
		}
		r.serveModels(w)
	})
}

// serveModels renders the list: one read of the Book of Rates, one
// snapshot of the registry, and the intersection — an entry no hot
// node advertises is left out (#179). Nodes() deep-copies the
// registry once; hotNodes shares that snapshot, so a picker
// polling a wide catalog pays one copy per request, not one per
// model (the foyer's pulse reads its snapshot once for the same
// reason). rank stays the catalog curation index: omitting entries
// must not renumber the survivors, or every connect and disconnect
// would churn the order pickers sort by.
func (r *Relay) serveModels(w http.ResponseWriter) {
	var entries []protocol.ModelEntry
	if b := r.cfg.Billing; b != nil && b.Catalog != nil {
		entries = b.Catalog.Entries()
	}
	nodes := r.hub.Nodes()
	created := r.cfg.Now().Unix()
	data := make([]modelObject, 0, len(entries))
	for i, e := range entries {
		hot, queue := hotNodes(nodes, r.cfg.Billing, e.ID)
		if hot == 0 {
			continue // unserved: not callable right now (#179)
		}
		data = append(data, modelObject{
			ID:      e.ID,
			Object:  "model",
			Created: created,
			OwnedBy: modelsOwnedBy,
			Label: modelLabel(
				e.ID, hot, queue, e.Reasoning,
			),
			Rank:                  i,
			XGuildPriceInPer1k:    e.Price.InPer1k,
			XGuildPriceOutPer1k:   e.Price.OutPer1k,
			XGuildNodes:           hot,
			XGuildQueueDepth:      queue,
			XGuildMaxOutputTokens: e.MaxOutputTokens,
			XGuildReasoning:       e.Reasoning,
			XGuildContext:         e.Context,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(modelsList{Object: "list", Data: data})
}

// hotNodes counts the nodes hot for model over one registry
// snapshot — connected, active, advertising the model under the
// router's own hot rules. Hot is deliberately not dispatchability:
// the router also wants a free slot, assurance at the policy floor,
// a build above the entry floor, and a measured decode rate
// (judge in router.go), and this count serves none of those —
// a guild whose hot nodes are all booked reads "N nodes hot" and
// still 404s at dispatch. The label answers "who holds the model";
// the router answers "who can take a job".
//
// The one gate it shares with the router is the digest proof (#44),
// and it applies it gate for gate: a slot counts when its rung
// claims no bytes (declared, challenge — nothing to attest, and
// refusing it would hide a routable model from the served set,
// #179) or when its hash-verified claim names a digest the signed
// catalog confirms. The challenge mint is irrelevant to this gate:
// it upgrades declared to challenge only, never to hash, so the
// pre-mint rung decides membership exactly as the minted one does.
// EffectiveAssurance, not the raw wire word: an absent rung reads
// as hash-verified, the N−1 rule. A slot that fails the gate
// counts for nothing here, exactly as it routes for nothing
// (judge); unlike the routing path the refusal is not logged — a
// picker poll would spam the log for a state the operator already
// hears about at dispatch time.
func hotNodes(
	nodes []hub.Node,
	b *Billing,
	model string,
) (hot, queue int) {
	for _, n := range nodes {
		if !n.Connected || n.State != protocol.NodeStateActive ||
			n.Capacity == nil {
			continue
		}
		for _, ms := range n.Capacity.Models {
			if ms.ID != model {
				continue
			}
			if ms.EffectiveAssurance() == protocol.AssuranceHashVerified &&
				!catalogAdvertised(b, model, ms.Digest) {
				continue
			}
			hot++
			queue += n.Capacity.Queue.Depth
			break // one hot slot per node is all the label needs
		}
	}
	return hot, queue
}

// catalogAdvertised is attest without the log: the Book of Rates'
// word on one digest, for callers that ask in bulk (the models
// list) rather than at a dispatch they can name.
func catalogAdvertised(b *Billing, model, digest string) bool {
	if b == nil || b.Catalog == nil {
		return true
	}
	return b.Catalog.Advertised(model, digest)
}

// modelLabel renders one entry's client-facing label: the display
// name with the live state leaked in (DESIGN: "Labels leak live
// state" — `Qwen3 14B Q4 · 11 nodes hot · queue 0s`). The queue
// figure is the ads' own queue report, a job count, not seconds —
// the wire carries no wait estimate to render. A thinking model
// (#236) ends the label with "· thinks": the model reasons before
// answering, the fact the entry's reasoning flag names.
func modelLabel(id string, nodes, queue int, reasoning bool) string {
	var b strings.Builder
	b.WriteString(prettyModel(id))
	fmt.Fprintf(&b, " · %d node", nodes)
	if nodes != 1 {
		b.WriteByte('s')
	}
	fmt.Fprintf(&b, " hot · queue %d", queue)
	if reasoning {
		b.WriteString(" · thinks")
	}
	return b.String()
}

// prettyModel renders a manifest id as a display name: dashes to
// spaces, digit-led segments uppercased whole (sizes and quants —
// 14b, 8x7b, q4), word-led segments capitalized (qwen3 → Qwen3).
// Capitalization decodes the first rune whole, so a non-ASCII id
// garbles no bytes — the id stays the routing contract and the
// label stays valid JSON, whatever the founder named a model.
func prettyModel(id string) string {
	segs := strings.Split(id, "-")
	for i, s := range segs {
		if s == "" {
			continue
		}
		if s[0] >= '0' && s[0] <= '9' {
			segs[i] = strings.ToUpper(s)
			continue
		}
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size <= 1 {
			continue // nothing decodable to capitalize
		}
		segs[i] = strings.ToUpper(s[:size]) + s[size:]
	}
	return strings.Join(segs, " ")
}
