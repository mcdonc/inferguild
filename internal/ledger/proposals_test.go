package ledger_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

func proposeInto(
	t *testing.T,
	s *ledger.Store,
	member, model, container, sha string,
	contextWindow int,
) ledger.ModelProposal {
	ctx := context.Background()
	t.Helper()
	if err := s.EnsureMember(ctx, member); err != nil {
		t.Fatalf("EnsureMember(%s): %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:     model,
		Container: container,
		Quant:     "q4_k_m",
		Context:   contextWindow,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{
			{Name: model + ".gguf", SHA256: sha, Bytes: 1000},
		},
	}
	row, _, err := s.ProposeModel(ctx, member, "n_"+member, p, 0, 0,
		time.Now())
	if err != nil {
		t.Fatalf("propose %s/%s: %v", member, model, err)
	}
	return row
}

func shaOf(c byte) string { return strings.Repeat(string(c), 64) }

func TestProposalLifecycle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)

	pending, err := s.PendingProposals(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("queue holds %d drafts, want 1", len(pending))
	}
	if pending[0].Status != ledger.ProposalPending ||
		pending[0].Member != "daemon" ||
		pending[0].Model != "qwen3-14b-q4" ||
		pending[0].Container != "gguf" ||
		pending[0].Context != 32768 ||
		len(pending[0].Files) != 1 {
		t.Fatalf("queued draft is wrong: %+v", pending[0])
	}

	one, err := s.PendingProposal(ctx, "daemon", "qwen3-14b-q4")
	if err != nil || one == nil {
		t.Fatalf("lookup: %v (row %v)", err, one)
	}
	none, err := s.PendingProposal(ctx, "daemon", "other-model")
	if err != nil || none != nil {
		t.Fatalf("absent lookup: %v (row %v)", err, none)
	}

	decided, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", "", time.Now(),
	)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if decided.Status != ledger.ProposalApproved {
		t.Fatalf("decided status = %q", decided.Status)
	}
	if again, err := s.PendingProposal(
		ctx,
		"daemon",
		"qwen3-14b-q4",
	); err != nil || again != nil {
		t.Fatalf("approved row still answers the queue: %v %v", again, err)
	}
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalDenied, "too late", "",
		time.Now(),
	); !errors.Is(err, ledger.ErrNotPending) {
		t.Fatalf("deciding twice gave %v, want ErrNotPending", err)
	}
}

// TestProposalDeclaredFacts pins #538: the row carries the two
// declared facts the tier suggestion reads — parameter count and
// serving-box VRAM. Every reader answers them, a re-send that
// changes either answers the old facts beside the new (the
// doorbell's changed-draft gate, #523), and the decision keeps
// them on the record. Zero is the honest unstated value, never a
// default the hall invented.
func TestProposalDeclaredFacts(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	frame := func() *protocol.ModelPropose {
		return &protocol.ModelPropose{
			Model: "qwen3-14b-q4", Container: "gguf", Quant: "q4_k_m",
			Context: 32768, Engine: "llama.cpp",
			Files: []protocol.ModelFile{{
				Name: "qwen3-14b-q4.gguf", SHA256: shaOf('a'), Bytes: 1000,
			}},
		}
	}

	wrote, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(), 14000000000, 49152, time.Now())
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if replaced != nil {
		t.Fatalf("a fresh draft replaced %v, want nil", replaced)
	}
	if wrote.Params != 14000000000 || wrote.VRAMTotalMB != 49152 {
		t.Fatalf("the written row = %d params, %d MB; want 14e9 and 49152",
			wrote.Params, wrote.VRAMTotalMB)
	}

	// Every queue reader answers the facts.
	one, err := s.PendingProposal(ctx, "daemon", "qwen3-14b-q4")
	if err != nil || one == nil {
		t.Fatalf("PendingProposal: %v (row %v)", err, one)
	}
	if one.Params != 14000000000 || one.VRAMTotalMB != 49152 {
		t.Fatalf("the single read = %d params, %d MB", one.Params,
			one.VRAMTotalMB)
	}
	list, err := s.PendingProposals(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("PendingProposals: %d rows, %v", len(list), err)
	}
	if list[0].Params != 14000000000 || list[0].VRAMTotalMB != 49152 {
		t.Fatalf("the queue read = %d params, %d MB", list[0].Params,
			list[0].VRAMTotalMB)
	}
	forModel, err := s.PendingProposalsForModel(ctx, "qwen3-14b-q4")
	if err != nil || len(forModel) != 1 {
		t.Fatalf("PendingProposalsForModel: %d rows, %v", len(forModel), err)
	}
	if forModel[0].Params != 14000000000 || forModel[0].VRAMTotalMB != 49152 {
		t.Fatalf("the collision read = %d params, %d MB", forModel[0].Params,
			forModel[0].VRAMTotalMB)
	}

	// An identical re-send — same facts — answers the standing row
	// unchanged: the member's same word arriving again.
	same, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(), 14000000000, 49152, time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("re-send: %v", err)
	}
	if replaced == nil || replaced.Params != 14000000000 ||
		replaced.VRAMTotalMB != 49152 || same.Params != 14000000000 ||
		same.VRAMTotalMB != 49152 {
		t.Fatalf("the identical re-send moved the facts:\nstanding %+v\nwritten  %+v",
			replaced, same)
	}

	// A re-send with a new parameter count answers the old fact
	// beside the new — a changed draft for the doorbell.
	recounted, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(), 7000000000, 49152, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatalf("re-proposed params: %v", err)
	}
	if recounted.Params != 7000000000 || replaced == nil ||
		replaced.Params != 14000000000 {
		t.Fatalf("the params change did not replace in place: %d vs %v",
			recounted.Params, replaced.Params)
	}

	// A re-send with new VRAM does the same.
	reboxed, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(), 7000000000, 98304, time.Now().Add(3*time.Second))
	if err != nil {
		t.Fatalf("re-proposed vram: %v", err)
	}
	if reboxed.VRAMTotalMB != 98304 || replaced == nil ||
		replaced.VRAMTotalMB != 49152 || replaced.Params != 7000000000 {
		t.Fatalf("the vram change did not replace in place: %d vs %v",
			reboxed.VRAMTotalMB, replaced.VRAMTotalMB)
	}

	// The decision keeps the newest facts on the record, and the
	// member's tab read carries them too.
	decided, err := s.DecideProposal(ctx, "daemon", "qwen3-14b-q4",
		ledger.ProposalApproved, "", "", time.Now())
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if decided.Params != 7000000000 || decided.VRAMTotalMB != 98304 {
		t.Fatalf("the decided record = %d params, %d MB; want the newest word",
			decided.Params, decided.VRAMTotalMB)
	}
	forMember, err := s.ProposalsFor(ctx, "daemon")
	if err != nil || len(forMember) != 1 {
		t.Fatalf("ProposalsFor: %d rows, %v", len(forMember), err)
	}
	if forMember[0].Params != 7000000000 ||
		forMember[0].VRAMTotalMB != 98304 {
		t.Fatalf("the tab read = %d params, %d MB", forMember[0].Params,
			forMember[0].VRAMTotalMB)
	}
}

func TestProposalReplacePinsNewestWord(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "glm-4.7-flash", "gguf", shaOf('a'), 32768)
	proposeInto(t, s, "daemon", "glm-4.7-flash", "safetensors", shaOf('b'),
		131072)

	pending, err := s.PendingProposals(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("queue holds %d drafts, want 1 (the replace)", len(pending))
	}
	if pending[0].Container != "safetensors" ||
		pending[0].Context != 131072 ||
		pending[0].Files[0].SHA256 != shaOf('b') {
		t.Fatalf("the replaced draft kept the old word: %+v", pending[0])
	}

	if _, err := s.DecideProposal(ctx,
		"daemon", "glm-4.7-flash", ledger.ProposalApproved, "", "", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	proposeInto(t, s, "daemon", "glm-4.7-flash", "gguf", shaOf('c'), 32768)
	pending, err = s.PendingProposals(ctx)
	if err != nil {
		t.Fatalf("list after re-propose: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("queue holds %d drafts after the decision, want 1", len(pending))
	}
	if pending[0].Files[0].SHA256 != shaOf('c') {
		t.Fatalf("the fresh draft is wrong: %+v", pending[0])
	}
}

// TestProposalReplacedRow pins the replaced-row answer #523's
// doorbell gate runs on: a fresh draft replaces nothing, a re-send
// answers the standing row it overwrote, and a re-proposal after a
// decision opens fresh again — the decided row is a record, not a
// standing draft.
func TestProposalReplacedRow(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	frame := func(sha string, size int64) *protocol.ModelPropose {
		return &protocol.ModelPropose{
			Model: "qwen3-14b-q4", Container: "gguf", Quant: "q4_k_m",
			Context: 32768, Engine: "llama.cpp",
			Files: []protocol.ModelFile{
				{Name: "qwen3-14b-q4.gguf", SHA256: sha, Bytes: size},
			},
		}
	}

	written, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(shaOf('a'), 1000), 0, 0, time.Now())
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if replaced != nil {
		t.Fatalf("a fresh draft replaced %v, want nil", replaced)
	}
	if written.Status != ledger.ProposalPending {
		t.Fatalf("the written draft is %q, want pending", written.Status)
	}

	// The identical re-send replaces the standing row with the
	// same content — the same word arriving again.
	again, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(shaOf('a'), 1000), 0, 0, time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("re-propose: %v", err)
	}
	if replaced == nil {
		t.Fatal("the re-send replaced nothing — the standing draft is gone")
	}
	if replaced.ID != written.ID || again.ID != written.ID {
		t.Fatalf("the replace moved the row: standing %d, written %d, want %d",
			replaced.ID, again.ID, written.ID)
	}
	if !slices.Equal(replaced.Files, again.Files) ||
		replaced.Node != again.Node || replaced.Quant != again.Quant {
		t.Fatalf("the identical re-send changed content:\nstanding %+v\nwritten  %+v",
			replaced, again)
	}

	// The re-measured set replaces the standing row and answers the
	// old content beside the new.
	changed, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(shaOf('b'), 2000), 0, 0, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatalf("re-measure: %v", err)
	}
	if replaced == nil || replaced.Files[0].SHA256 != shaOf('a') {
		t.Fatalf("the changed re-send's replaced row lost the old set: %v", replaced)
	}
	if changed.Files[0].SHA256 != shaOf('b') || changed.Files[0].Bytes != 2000 {
		t.Fatalf("the written row kept the old set: %+v", changed)
	}

	// A decision closes the draft; a re-proposal after it opens
	// fresh, and the decided row is not the replaced row.
	if _, err := s.DecideProposal(ctx, "daemon", "qwen3-14b-q4",
		ledger.ProposalApproved, "", "", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon",
		frame(shaOf('c'), 3000), 0, 0, time.Now().Add(3*time.Second)); err != nil {
		t.Fatalf("re-propose after decision: %v", err)
	} else if replaced != nil {
		t.Fatalf("the re-proposal after a decision replaced %v, want nil", replaced)
	}
}

// TestProposalHealsAnUndecodableStandingRow pins the recovery path
// #524's review asked for: a pending row whose files JSON cannot be
// decoded is unknowable content — it answers as no standing draft,
// and the member's next re-send heals it with the newest word. The
// write must not abort on the standing read, or neither of the
// daemon's two re-send paths (PROTOCOL §11) could ever recover the
// row.
func TestProposalHealsAnUndecodableStandingRow(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	p := &protocol.ModelPropose{
		Model: "qwen3-14b-q4", Container: "gguf", Quant: "q4_k_m",
		Context: 32768, Engine: "llama.cpp",
		Files: []protocol.ModelFile{
			{Name: "qwen3-14b-q4.gguf", SHA256: shaOf('a'), Bytes: 1000},
		},
	}
	if _, _, err := s.ProposeModel(ctx, "daemon", "n_daemon", p,
		0, 0, time.Now()); err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx,
		"UPDATE model_proposals SET files = 'not json'"); err != nil {
		t.Fatalf("corrupt: %v", err)
	}

	written, replaced, err := s.ProposeModel(ctx, "daemon", "n_daemon", p,
		0, 0, time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("the re-send did not heal the standing row: %v", err)
	}
	if replaced != nil {
		t.Fatalf("the undecodable row answered as standing: %v", replaced)
	}
	if written.Files[0].SHA256 != shaOf('a') {
		t.Fatalf("the healed row is wrong: %+v", written)
	}
	standing, err := s.PendingProposal(ctx, "daemon", "qwen3-14b-q4")
	if err != nil || standing == nil ||
		standing.Files[0].SHA256 != shaOf('a') {
		t.Fatalf("the queue did not converge on the healed row: %v, %v",
			standing, err)
	}
}

// TestProposalDenyCarriesReason pins the honest no: the reason is
// required at the store, the row carries it, and the member's
// visible events carry it too. A fresh draft after a deny opens
// clean — the decision never blocks a corrected proposal.
func TestProposalDenyCarriesReason(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "mistral-7b-q4", "gguf", shaOf('a'), 32768)

	if _, err := s.DecideProposal(ctx,
		"daemon", "mistral-7b-q4", ledger.ProposalDenied, "", "", time.Now(),
	); err == nil {
		t.Fatal("a deny without a reason was accepted")
	}
	decided, err := s.DecideProposal(ctx,
		"daemon", "mistral-7b-q4", ledger.ProposalDenied,
		"that id names a model the guild does not stand behind", "",
		time.Now(),
	)
	if err != nil {
		t.Fatalf("deny: %v", err)
	}
	if decided.Status != ledger.ProposalDenied ||
		decided.Reason == "" {
		t.Fatalf("denied row lost its reason: %+v", decided)
	}
	events, err := s.Events(ctx, "daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Kind != ledger.EventModelDenied {
		t.Fatalf("the deny left no visible event: %+v", events)
	}

	proposeInto(t, s, "daemon", "mistral-7b-q4", "gguf", shaOf('d'), 8192)
	pending, err := s.PendingProposals(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("queue holds %d drafts after the deny, want 1", len(pending))
	}
	if _, err := s.DecideProposal(ctx,
		"daemon", "mistral-7b-q4", ledger.ProposalApproved, "", "", time.Now(),
	); err != nil {
		t.Fatalf("approve after deny: %v", err)
	}
	events, err = s.Events(ctx, "daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 2 || events[1].Kind != ledger.EventModelApproved {
		t.Fatalf("the approve left no visible event: %+v", events)
	}
}

func TestProposalCollisionRead(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	proposeInto(t, s, "other", "qwen3-14b-q4", "gguf", shaOf('b'), 32768)

	collide, err := s.PendingProposalsForModel(ctx, "qwen3-14b-q4")
	if err != nil {
		t.Fatalf("for-model read: %v", err)
	}
	if len(collide) != 2 {
		t.Fatalf("for-model read gave %d drafts, want 2", len(collide))
	}
	if collide[0].Member == collide[1].Member {
		t.Fatalf("both drafts name %q", collide[0].Member)
	}
	if lone, err := s.PendingProposalsForModel(ctx, "nothing"); err != nil ||
		len(lone) != 0 {
		t.Fatalf("absent model read: %d %v", len(lone), err)
	}
}

func TestProposalDecidedRowIsImmutable(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", "", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalDenied, "rewrite", "",
		time.Now(),
	); !errors.Is(err, ledger.ErrNotPending) {
		t.Fatalf("second decision gave %v, want ErrNotPending", err)
	}

	if _, err := s.DecideProposal(ctx,
		"nobody", "qwen3-14b-q4", ledger.ProposalApproved, "", "", time.Now(),
	); !errors.Is(err, ledger.ErrNotPending) {
		t.Fatalf("decision on another member gave %v, want ErrNotPending", err)
	}
}

// TestCatalogOwnershipProvenance: the blessing's provenance rides
// the decision. The entry id the approval chose — the model's own
// or a namespaced --as id — answers "their own model", and only
// for the member whose blessing put it there.
func TestCatalogOwnershipProvenance(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)

	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "",
		"daemon/qwen3-14b-q4", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	own, err := s.OwnsCatalogEntry(ctx, "daemon/qwen3-14b-q4", "daemon")
	if err != nil || !own {
		t.Fatalf("owner lookup: %v (own %v)", err, own)
	}
	// The namespaced id answers from the provenance table. The
	// proposal's own id has no provenance row — the blessing
	// landed under the namespaced id — so it answers false. The
	// fallback that once answered it from the approved proposal
	// is gone: a proposal row cannot tell whether its blessing
	// produced the entry now in the book.
	own, err = s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "daemon")
	if err != nil || own {
		t.Fatalf("the proposal's own id should have no owner now: %v (own %v)",
			err, own)
	}
	own, err = s.OwnsCatalogEntry(ctx, "daemon/qwen3-14b-q4", "stranger")
	if err != nil || own {
		t.Fatalf("a stranger owns the entry: %v (own %v)", err, own)
	}
}

// TestCatalogOwnershipNoProvenanceNoOwner: an entry with no
// provenance row has no owner — not even the member who proposed
// it. This is the shape of an entry blessed before the provenance
// table existed, and of an entry the founder adds by hand. Only
// the founder can remove those.
func TestCatalogOwnershipNoProvenanceNoOwner(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)

	// An empty entry id records no provenance: the shape a
	// pre-migration ledger holds.
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", "",
		time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	own, err := s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "daemon")
	if err != nil || own {
		t.Fatalf("an entry with no provenance row should have no owner: %v (own %v)",
			err, own)
	}
	own, err = s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "stranger")
	if err != nil || own {
		t.Fatalf("a stranger owns the unowned entry: %v (own %v)",
			err, own)
	}
}

// TestRecordModelDelisted: the delist records itself in the
// member's visible events, beside the blessing and the honest no.
func TestRecordModelDelisted(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := s.RecordModelDelisted(
		ctx, "daemon", "qwen3-14b-q4", false, time.Now(),
	); err != nil {
		t.Fatalf("record: %v", err)
	}
	events, err := s.MemberEvents(ctx, "daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 ||
		events[0].Kind != ledger.EventModelDelisted ||
		events[0].Detail != "qwen3-14b-q4" ||
		events[0].Member != "daemon" {
		t.Fatalf("the delist event is wrong: %+v", events)
	}
}

// TestDelistClearsOwnership: a delist deletes the entry's
// provenance rows. If the founder re-adds the same id later, it is
// a fresh entry with no owner, and the member who delisted it
// before cannot delist it again.
func TestDelistClearsOwnership(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "",
		"qwen3-14b-q4", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	own, err := s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "daemon")
	if err != nil || !own {
		t.Fatalf("precondition: %v (own %v)", err, own)
	}

	if err := s.RecordModelDelisted(
		ctx, "daemon", "qwen3-14b-q4", false, time.Now(),
	); err != nil {
		t.Fatalf("delist: %v", err)
	}
	own, err = s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "daemon")
	if err != nil || own {
		t.Fatalf("the delist should clear ownership: %v (own %v)",
			err, own)
	}
}

// TestRecordModelDelistedEnsuresMember: the founder's first token
// (guildhall token issue) writes no members row, and the events
// table refers to members (#504). The record ensures the row itself,
// so a delist under that token lands instead of failing the foreign
// key after the catalog write.
func TestRecordModelDelistedEnsuresMember(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.RecordModelDelisted(
		ctx, "founder", "glm-4.7-flash", true, time.Now(),
	); err != nil {
		t.Fatalf("record under a member with no row: %v", err)
	}
	events, err := s.MemberEvents(ctx, "founder")
	if err != nil || len(events) != 1 {
		t.Fatalf("the founder's event did not land: %v %+v", err, events)
	}
}

// TestRecordModelDelistedFounderLeavesTraceOnOwner: the founder
// pulls an entry a member proposed (#504). The owner's history
// carries the delist too, saying who pulled it; the owner's
// provenance row is gone either way.
func TestRecordModelDelistedFounderLeavesTraceOnOwner(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "",
		"qwen3-14b-q4", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := s.RecordModelDelisted(
		ctx, "founder", "qwen3-14b-q4", true, time.Now(),
	); err != nil {
		t.Fatalf("the founder's pull: %v", err)
	}
	ownerEvents, err := s.MemberEvents(ctx, "daemon")
	if err != nil {
		t.Fatalf("owner events: %v", err)
	}
	var traced bool
	for _, e := range ownerEvents {
		if e.Kind == ledger.EventModelDelisted &&
			e.Detail == "qwen3-14b-q4 (pulled by the founder)" {
			traced = true
		}
	}
	if !traced {
		t.Fatalf("the owner's history lacks the founder's pull: %+v",
			ownerEvents)
	}
	founderEvents, err := s.MemberEvents(ctx, "founder")
	if err != nil || len(founderEvents) != 1 ||
		founderEvents[0].Detail != "qwen3-14b-q4" {
		t.Fatalf("the founder's own event is wrong: %v %+v",
			err, founderEvents)
	}
	own, err := s.OwnsCatalogEntry(ctx, "qwen3-14b-q4", "daemon")
	if err != nil || own {
		t.Fatalf("the pull should clear ownership: %v (own %v)", err, own)
	}
}

// TestRecordModelDelistedFounderIsOwner: the founder flag is set and
// the actor is also the entry's owner. The owner's trace is the
// actor's own event; no second event is written for the same name.
func TestRecordModelDelistedFounderIsOwner(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	if _, err := s.DecideProposal(ctx,
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "",
		"qwen3-14b-q4", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := s.RecordModelDelisted(
		ctx, "daemon", "qwen3-14b-q4", true, time.Now(),
	); err != nil {
		t.Fatalf("record: %v", err)
	}
	events, err := s.MemberEvents(ctx, "daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	var delists int
	for _, e := range events {
		if e.Kind == ledger.EventModelDelisted {
			delists++
		}
	}
	if delists != 1 {
		t.Fatalf("%d delist events for the owner-as-actor, want 1: %+v",
			delists, events)
	}
}
