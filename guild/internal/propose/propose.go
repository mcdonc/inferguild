// Package propose is the daemon's half of the catalog intake
// (PROTOCOL.md §11, issue #119): a model the member's engine serves
// but the Book of Rates does not carry is drafted here and sent as
// one model.propose, member-authenticated, to the hall. The founder
// blesses or refuses it; the draft carries none of the signature's
// authority.
//
// One lane (#539): the draft carries the declared facts — model id,
// quant, context, parameter count, serving-box VRAM — and nothing
// measured. No weight file's bytes are ever read; the hashing
// machinery is gone. The claimed quant and context come from the
// member's config and ride verbatim; the runtime gates police the
// claim, and the founder's queue renders the whole draft for the
// human decision.
//
// The trigger is the accepted catalog: when it links, and again
// whenever a catalog.update lands, every configured lane whose id
// the catalog does not carry is drafted and sent — unless this run
// already proposed those exact facts. A denied proposal (the
// catalog still missing the id) re-drafts only when the facts
// change: the honest no is not a resend loop.
package propose

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/mcdonc/inferguild/protocol"
)

// Lane is one configured model's proposal lane: the declared facts
// the proposal carries (#539). Params is the model's parameter
// count, stated in the engine config; VRAMTotalMB rides in from the
// proposer's source (the declared gpu's value, or the OS probe's
// measurement) and is filled per draft.
type Lane struct {
	ID string
	// Quant and Context are the claimed serving facts (§11): the
	// proposal carries them verbatim, and the lane without them
	// refuses — the hall cannot draft the entry without them.
	Quant   string
	Context int
	// Params is the model's parameter count, the member's declared
	// declared fact (#536). Zero claims nothing.
	Params int
}

// Sender sends one frame to the guildhall — the dialer's Propose.
type Sender func(*protocol.ModelPropose) error

// Cataloged reports the accepted catalog's entry for the id, and
// whether it carries one — verify.Store's read of its acceptance
// snapshot. The entry's claimed quant and context are the collapse
// guard's comparison (#206): an id cataloged at a different serving
// config is a collapsed variant, not a duplicate to skip silently.
type Cataloged func(model string) (protocol.ModelEntry, bool)

// VRAM answers the serving box's VRAM in MB for the proposal frame:
// the declared gpu's vram_total_mb when the config carries one, the
// OS probe's measurement when it does not (#536). Zero is the
// honest unstated value.
type VRAM func() int

// Proposer drafts and sends proposals. One scan at a time;
// CatalogChanged is the poke the store's acceptance calls.
type Proposer struct {
	lanes     []Lane
	engine    string // the engine family the proposal names
	cataloged Cataloged
	vram      VRAM
	send      Sender
	log       *slog.Logger

	mu      sync.Mutex
	running bool
	// proposed maps model id → the declared facts last proposed, the
	// resend guard: identical facts are already in the founder's
	// queue (or refused), and re-sending them on every catalog
	// update would churn both ends for nothing.
	proposed map[string]string
}

// Config tunes a Proposer. Cataloged, Send, and VRAM are required;
// a nil VRAM answers zero — the honest unstated value.
type Config struct {
	Lanes     []Lane
	Engine    string // the identity's family, e.g. "llama.cpp"
	Cataloged Cataloged
	Send      Sender
	VRAM      VRAM
	Log       *slog.Logger // default: discard
}

// New builds a Proposer.
func New(cfg Config) *Proposer {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Proposer{
		lanes:     cfg.Lanes,
		engine:    cfg.Engine,
		cataloged: cfg.Cataloged,
		vram:      cfg.VRAM,
		send:      cfg.Send,
		log:       cfg.Log,
		proposed:  make(map[string]string),
	}
}

// CatalogChanged reacts to an accepted catalog: every configured
// lane whose id is missing from it is drafted and proposed. The
// scan runs off the caller's goroutine (the hub's read loop cannot
// wait out the draft's send) and one scan at a time — a poke
// landing mid-scan is absorbed. The lanes read Cataloged live per
// lane: an id that became cataloged mid-scan is skipped, and the
// next accepted catalog pokes again for the rest.
func (p *Proposer) CatalogChanged() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.mu.Unlock()
	go func() {
		defer func() {
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
		}()
		p.scan()
	}()
}

func (p *Proposer) scan() {
	// The VRAM is one serving box's fact, sampled once per scan:
	// the probe re-runs its bounded commands per call, and a
	// per-lane sample would spend one exec per uncataloged lane
	// answering the same number. A sample that flakes between scans
	// changes the resend digest and re-proposes — the founder's
	// queue learns the new word, which is the honest reading of a
	// fact that changed.
	var vram int
	if p.vram != nil {
		vram = p.vram()
	}
	for i := range p.lanes {
		lane := &p.lanes[i]
		if entry, ok := p.cataloged(lane.ID); ok {
			// Collapse guard (#206): the id is in the Book of
			// Rates, so this lane is not proposed. Report a
			// variant that collapsed onto it instead of skipping
			// in silence.
			p.reportCollapse(entry, lane)
			continue
		}
		if lane.Quant == "" || lane.Context <= 0 {
			p.log.Info(
				"model not proposed; the claimed serving facts are missing",
				"model", lane.ID,
				"reason",
				"a proposal carries quant and context verbatim (§11) — "+
					"name quant and context in the engine config",
			)
			continue
		}
		prop := &protocol.ModelPropose{
			Model:       lane.ID,
			Quant:       lane.Quant,
			Context:     lane.Context,
			Engine:      p.engine,
			Params:      lane.Params,
			VRAMTotalMB: vram,
		}
		if err := protocol.ValidateModelPropose(prop); err != nil {
			// Near-unreachable: the builder enforces the shape the
			// validator checks — a negative count or an empty word
			// still refuses here — and the wire never carries an
			// unchecked frame.
			p.log.Info("model not proposed; the draft is malformed",
				"model", lane.ID, "err", err)
			continue
		}
		digest := declaredDigest(lane, vram, p.engine)
		p.mu.Lock()
		seen := p.proposed[lane.ID]
		p.mu.Unlock()
		if seen == digest {
			continue // the same draft is already queued or decided
		}
		if err := p.send(prop); err != nil {
			// Offline, or the hall refused: the next accepted
			// catalog re-proposes. Nothing is remembered — the
			// guard must not swallow an unsent draft.
			p.log.Info("model proposal not sent", "model", lane.ID, "err", err)
			continue
		}
		p.mu.Lock()
		p.proposed[lane.ID] = digest
		p.mu.Unlock()
		p.log.Info(
			"model proposed to the guildhall",
			"model", lane.ID,
			"quant", lane.Quant, "context", lane.Context,
			"params", lane.Params, "vram_total_mb", vram,
			"declared", true,
		)
	}
}

// declaredDigest is the resend guard's key: the declared facts the
// draft carries — model, quant, context, params, VRAM, and the
// engine family (#539). When any of them changes the digest
// changes, and the lane proposes again.
func declaredDigest(lane *Lane, vram int, engine string) string {
	return fmt.Sprintf("declared:%s:%s:%d:%d:%d:%s",
		lane.ID, lane.Quant, lane.Context, lane.Params, vram, engine)
}

func (p *Proposer) reportCollapse(entry protocol.ModelEntry, lane *Lane) {
	quantDiffers := lane.Quant != "" && entry.Quant != "" &&
		!strings.EqualFold(lane.Quant, entry.Quant)
	contextDiffers := lane.Context > 0 && entry.Context > 0 &&
		lane.Context != entry.Context
	if !quantDiffers && !contextDiffers {
		return
	}
	p.log.Info(
		"model not proposed; the id is cataloged at a different serving config",
		"model", lane.ID,
		"cataloged_quant", entry.Quant,
		"cataloged_context", entry.Context,
		"lane_quant", lane.Quant,
		"lane_context", lane.Context,
		"reason", "rename the model id so it carries "+
			"this variant's serving facts",
	)
}
