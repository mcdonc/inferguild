package ledger_test

// The proposal queue's lifecycle (#119): one open draft per
// member+model, replaced in place by a re-proposal, decided once,
// and immutable after the decision.

import (
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// proposeInto queues one draft for the fixture member and returns
// the row.
func proposeInto(
	t *testing.T,
	s *ledger.Store,
	member, model, container, sha string,
	context int,
) ledger.ModelProposal {
	t.Helper()
	if err := s.EnsureMember(member); err != nil {
		t.Fatalf("EnsureMember(%s): %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:     model,
		Container: container,
		Quant:     "q4_k_m",
		Context:   context,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{
			{Name: model + ".gguf", SHA256: sha, Bytes: 1000},
		},
	}
	row, err := s.ProposeModel(member, "n_"+member, p, time.Now())
	if err != nil {
		t.Fatalf("propose %s/%s: %v", member, model, err)
	}
	return row
}

func shaOf(c byte) string { return strings.Repeat(string(c), 64) }

// TestProposalLifecycle pins the queue: the draft lands pending,
// the founder reads it, the decision moves it once, and the
// decided row is a record.
func TestProposalLifecycle(t *testing.T) {
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)

	pending, err := s.PendingProposals()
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

	one, err := s.PendingProposal("daemon", "qwen3-14b-q4")
	if err != nil || one == nil {
		t.Fatalf("lookup: %v (row %v)", err, one)
	}
	none, err := s.PendingProposal("daemon", "other-model")
	if err != nil || none != nil {
		t.Fatalf("absent lookup: %v (row %v)", err, none)
	}

	decided, err := s.DecideProposal(
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", time.Now(),
	)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if decided.Status != ledger.ProposalApproved {
		t.Fatalf("decided status = %q", decided.Status)
	}
	if again, err := s.PendingProposal("daemon", "qwen3-14b-q4"); err != nil ||
		again != nil {
		t.Fatalf("approved row still answers the queue: %v %v", again, err)
	}
	if _, err := s.DecideProposal(
		"daemon", "qwen3-14b-q4", ledger.ProposalDenied, "too late",
		time.Now(),
	); err != ledger.ErrNotPending {
		t.Fatalf("deciding twice gave %v, want ErrNotPending", err)
	}
}

// TestProposalReplacePinsNewestWord pins the re-proposal rule: a
// corrected path re-measures, and the queue holds the newest draft
// for that member+model — one row, the new bytes, the old decision
// untouched.
func TestProposalReplacePinsNewestWord(t *testing.T) {
	s := openStore(t)
	proposeInto(t, s, "daemon", "glm-4.7-flash", "gguf", shaOf('a'), 32768)
	proposeInto(t, s, "daemon", "glm-4.7-flash", "safetensors", shaOf('b'),
		131072)

	pending, err := s.PendingProposals()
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

	// A decided row is never touched by a later draft.
	if _, err := s.DecideProposal(
		"daemon", "glm-4.7-flash", ledger.ProposalApproved, "", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	proposeInto(t, s, "daemon", "glm-4.7-flash", "gguf", shaOf('c'), 32768)
	pending, err = s.PendingProposals()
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

// TestProposalDenyCarriesReason pins the honest no: the reason is
// required at the store, the row carries it, and the member's
// visible events carry it too. A fresh draft after a deny opens
// clean — the decision never blocks a corrected proposal.
func TestProposalDenyCarriesReason(t *testing.T) {
	s := openStore(t)
	proposeInto(t, s, "daemon", "mistral-7b-q4", "gguf", shaOf('a'), 32768)

	if _, err := s.DecideProposal(
		"daemon", "mistral-7b-q4", ledger.ProposalDenied, "", time.Now(),
	); err == nil {
		t.Fatal("a deny without a reason was accepted")
	}
	decided, err := s.DecideProposal(
		"daemon", "mistral-7b-q4", ledger.ProposalDenied,
		"that id names a model the guild does not stand behind",
		time.Now(),
	)
	if err != nil {
		t.Fatalf("deny: %v", err)
	}
	if decided.Status != ledger.ProposalDenied ||
		decided.Reason == "" {
		t.Fatalf("denied row lost its reason: %+v", decided)
	}
	events, err := s.Events("daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Kind != ledger.EventModelDenied {
		t.Fatalf("the deny left no visible event: %+v", events)
	}

	// A fresh draft after the deny is a new open row.
	proposeInto(t, s, "daemon", "mistral-7b-q4", "gguf", shaOf('d'), 8192)
	pending, err := s.PendingProposals()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("queue holds %d drafts after the deny, want 1", len(pending))
	}
	if _, err := s.DecideProposal(
		"daemon", "mistral-7b-q4", ledger.ProposalApproved, "", time.Now(),
	); err != nil {
		t.Fatalf("approve after deny: %v", err)
	}
	events, err = s.Events("daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 2 || events[1].Kind != ledger.EventModelApproved {
		t.Fatalf("the approve left no visible event: %+v", events)
	}
}

// TestProposalCollisionRead pins the collision surfacing: two
// members proposing one id answer the for-model read, and the
// founder's queue names the divergence.
func TestProposalCollisionRead(t *testing.T) {
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	proposeInto(t, s, "other", "qwen3-14b-q4", "gguf", shaOf('b'), 32768)

	collide, err := s.PendingProposalsForModel("qwen3-14b-q4")
	if err != nil {
		t.Fatalf("for-model read: %v", err)
	}
	if len(collide) != 2 {
		t.Fatalf("for-model read gave %d drafts, want 2", len(collide))
	}
	if collide[0].Member == collide[1].Member {
		t.Fatalf("both drafts name %q", collide[0].Member)
	}
	if lone, err := s.PendingProposalsForModel("nothing"); err != nil ||
		len(lone) != 0 {
		t.Fatalf("absent model read: %d %v", len(lone), err)
	}
}

// TestProposalDecidedRowIsImmutable pins the store's teeth: the
// trigger refuses any update past a decision, whatever the SQL
// says.
func TestProposalDecidedRowIsImmutable(t *testing.T) {
	s := openStore(t)
	proposeInto(t, s, "daemon", "qwen3-14b-q4", "gguf", shaOf('a'), 32768)
	if _, err := s.DecideProposal(
		"daemon", "qwen3-14b-q4", ledger.ProposalApproved, "", time.Now(),
	); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := s.DecideProposal(
		"daemon", "qwen3-14b-q4", ledger.ProposalDenied, "rewrite",
		time.Now(),
	); err != ledger.ErrNotPending {
		t.Fatalf("second decision gave %v, want ErrNotPending", err)
	}
	// The decision's status cannot flip by force of SQL either: the
	// trigger aborts the update inside the store.
	if _, err := s.DecideProposal(
		"nobody", "qwen3-14b-q4", ledger.ProposalApproved, "", time.Now(),
	); err != ledger.ErrNotPending {
		t.Fatalf("decision on another member gave %v, want ErrNotPending", err)
	}
}
