package main

// The member delist (#473): the hall-side tests. The fixture wires
// the same pieces main.go does — a ledger, a catalog file, the
// proposal queue, and a member surface — then mounts the founder's
// queue verbs behind no gate (the phase-0 posture, so the test can
// bless a draft) and the delist route behind the member token. The
// story each test tells is the member's: propose, bless, pull the
// entry back out, and watch the refusals hold the line for the
// entries that are not theirs.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberapi"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/protocol"
)

// delistHall is the delist fixture: the ledger, the catalog file,
// the queue, the member surface, and the test server that carries
// both the queue verbs (ungated) and the delist route (member
// token).
type delistHall struct {
	t            *testing.T
	led          *ledger.Store
	catPath      string
	srv          *httptest.Server
	memberTokens membertoken.Store
	q            *proposalQueue
}

func newDelistHall(t *testing.T) *delistHall {
	return newDelistHallWithFounder(t, "")
}

// newDelistHallWithFounder is the fixture with a --founder name on
// the member surface (#504): the founder's delist tests need the
// gate to know who the founder is.
func newDelistHallWithFounder(t *testing.T, founder string) *delistHall {
	ctx := context.Background()
	t.Helper()
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	// A seed catalog holding one entry the founder added by hand:
	// no proposal stands behind it, so no member can delist it.
	doc := catalog.Document{
		Version: 1,
		Models: []protocol.ModelEntry{{
			ID: "glm-4.7-flash", Quant: "q3_k_xl", Context: 131072,
			Price: protocol.Price{InPer1k: 3, OutPer1k: 6},
		}},
	}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if werr := os.WriteFile(catPath, b, 0o644); werr != nil {
		t.Fatalf("write catalog: %v", werr)
	}
	led, err := ledger.Open(ctx, filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("ensure daemon: %v", err)
	}
	// The founder gets no members row (#504): the first token the
	// documented bootstrap mints writes none, and the founder tests
	// must show the delist landing under exactly that token.
	q := proposalQueueOf(led, catPath, nil, nil, discardLogger())
	if q == nil {
		t.Fatal("the queue did not wire")
	}
	memberTokens := credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(
		memberTokens, apiKeys, led, founder, -100, nil, 0, nil, discardLogger())
	mux := http.NewServeMux()
	mountProposalRoutes(mux, q, nil)
	mountDelistRoute(mux, q, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &delistHall{
		t: t, led: led, catPath: catPath, srv: srv,
		memberTokens: memberTokens, q: q,
	}
}

// bless proposes the fixture's model and approves it through the
// queue's own route, so the entry lands in the catalog file with its
// provenance written the way main.go's wiring writes it. The entry
// belongs to the fixture's daemon member — the one the delist tests
// pull back out. as, when set, blesses under that namespaced id —
// the --as collision resolution.
func (h *delistHall) bless(as string) {
	const (
		member = "daemon"
		model  = "qwen3-14b-q4"
	)
	t := h.t
	t.Helper()
	ctx := t.Context()
	if err := h.led.EnsureMember(ctx, member); err != nil {
		t.Fatalf("ensure %s: %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:       model,
		Quant:       "q4_k_m",
		Context:     32768,
		Engine:      "llama.cpp",
		Params:      14000000000,
		VRAMTotalMB: 24576,
	}
	if _, _, err := h.led.ProposeModel(
		ctx, member, "n_"+member, p, p.Params, p.VRAMTotalMB, time.Now(),
	); err != nil {
		t.Fatalf("propose %s: %v", model, err)
	}
	body := map[string]string{"member": member, "model": model}
	if as != "" {
		body["as"] = as
	}
	sc, raw := h.post("/catalog/proposals/approve", body)
	if sc != http.StatusOK {
		t.Fatalf("approve %s: %d: %s", model, sc, raw)
	}
}

func (h *delistHall) post(path string, body any) (int, string) {
	t := h.t
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(
		h.srv.URL+path, "application/json", bytesReader(b),
	)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// delistAs posts the delist with member's token.
func (h *delistHall) delistAs(member, model string) (int, string) {
	t := h.t
	t.Helper()
	token := mustMemberToken(t, h.memberTokens, member)
	req, err := http.NewRequest(http.MethodPost,
		h.srv.URL+"/catalog/delist",
		bytesReader(mustJSON(t, map[string]string{"model": model})),
	)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("delist: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (h *delistHall) catalogDoc() catalog.Document {
	t := h.t
	t.Helper()
	doc, err := catalog.Load(h.catPath, nil)
	if err != nil {
		t.Fatalf("reload catalog: %v", err)
	}
	return doc
}

// handAddModel puts an entry in the catalog file by hand — the
// founder's own merge, with no proposal and no provenance behind
// it.
func (h *delistHall) handAddModel(id string) {
	t := h.t
	doc := h.catalogDoc()
	doc.Version++
	doc.Models = append(doc.Models, protocol.ModelEntry{
		ID: id, Quant: "q4_k_m", Context: 32768,
		Price: protocol.Price{InPer1k: 2, OutPer1k: 4},
	})
	b, _ := json.MarshalIndent(doc, "", " ")
	if werr := os.WriteFile(h.catPath, b, 0o644); werr != nil {
		t.Fatalf("write: %v", werr)
	}
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// TestDelistOwnModel: a member blesses a model, then pulls it back
// out. The entry leaves the file at version+1, the member's event
// list carries the delist, and the reply names the version.
func TestDelistOwnModel(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("delist: %d: %s", sc, raw)
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	// The seed catalog is version 1; the blessing merged at version
	// 2; the delist leaves it at version 3.
	if !res.Delisted || res.Member != "daemon" ||
		res.Model != "qwen3-14b-q4" || res.CatalogVersion != 3 {
		t.Fatalf("reply is wrong: %+v", res)
	}
	doc := h.catalogDoc()
	if doc.Version != 3 {
		t.Fatalf("catalog version %d, want 3", doc.Version)
	}
	if entryByID(doc, "qwen3-14b-q4") != nil {
		t.Fatal("the entry survived the delist")
	}
	// The founder's hand-added entry is untouched.
	if entryByID(doc, "glm-4.7-flash") == nil {
		t.Fatal("the delist took an entry that was not its own")
	}
	events, err := h.led.MemberEvents(t.Context(), "daemon")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	var sawDelist bool
	for _, e := range events {
		if e.Kind == ledger.EventModelDelisted &&
			e.Detail == "qwen3-14b-q4" {
			sawDelist = true
		}
	}
	if !sawDelist {
		t.Fatalf("no model_delisted event among %+v", events)
	}
}

// TestDelistNamespacedId: the --as collision resolution blesses
// under a fresh id. The provenance table records that id, so the
// member can still delist it — the case the proposal row alone
// could not answer.
// TestDelistHealsOldShapeFile pins the self-heal on the delist
// path (#563): the state file still carries the retired blocks,
// the delist loads it stripped, and the file the delist writes
// carries the stripped shape. The merge path's heal is pinned in
// proposals_test.go; this is the other write.
func TestDelistHealsOldShapeFile(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	// Corrupt the blessed file back to the old shape: the surviving
	// entry carries a retired files block, so the write's heal is
	// what the assertions below pin — not the removal of the
	// delisted entry.
	doc := h.catalogDoc()
	doc.Models[0].Files = []protocol.ModelFile{{
		Name:   "glm-4.7-flash.gguf",
		SHA256: strings.Repeat("9f2c", 16),
		Bytes:  1048576,
	}}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		h.t.Fatalf("marshal: %v", err)
	}
	if werr := os.WriteFile(h.catPath, b, 0o644); werr != nil {
		h.t.Fatalf("write old-shape catalog: %v", werr)
	}

	code, body := h.delistAs("daemon", "qwen3-14b-q4")
	if code != http.StatusOK {
		h.t.Fatalf("delist: %d: %s", code, body)
	}

	raw, err := os.ReadFile(h.catPath)
	if err != nil {
		h.t.Fatalf("read healed file: %v", err)
	}
	if bytes.Contains(raw, []byte("gguf")) ||
		bytes.Contains(raw, []byte(strings.Repeat("9f2c", 16))) {
		h.t.Fatalf("the retired block survived the write:\n%s", raw)
	}
	healed := h.catalogDoc()
	if healed.Version != 3 || len(healed.Models) != 1 {
		h.t.Fatalf(
			"healed = v%d with %d models, want v3 with 1",
			healed.Version, len(healed.Models),
		)
	}
}

func TestDelistNamespacedId(t *testing.T) {
	h := newDelistHall(t)
	h.bless("daemon/qwen3-14b-q4")

	sc, raw := h.delistAs("daemon", "daemon/qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("delist namespaced: %d: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "daemon/qwen3-14b-q4") != nil {
		t.Fatal("the namespaced entry survived the delist")
	}
}

// TestDelistPreProvenanceRefused: an entry blessed before the
// provenance table existed has no ownership row. The delist is
// refused — only the founder can remove such an entry, by hand
// edit. The fallback read that once answered it from the approved
// proposal is gone: a proposal row cannot tell whether its
// blessing produced the entry now in the book.
func TestDelistPreProvenanceRefused(t *testing.T) {
	h := newDelistHall(t)
	ctx := h.t.Context()
	// Decide the proposal directly with an empty entry id: the row
	// is approved, the provenance table stays empty — the shape a
	// pre-migration ledger holds.
	if err := h.led.EnsureMember(ctx, "daemon"); err != nil {
		h.t.Fatalf("ensure: %v", err)
	}
	p := &protocol.ModelPropose{
		Model: "qwen3-14b-q4", Quant: "q4_k_m",
		Context: 32768, Engine: "llama.cpp",
	}
	if _, _, err := h.led.ProposeModel(
		ctx, "daemon", "n_daemon", p, 0, 0, time.Now(),
	); err != nil {
		h.t.Fatalf("propose: %v", err)
	}
	if _, err := h.led.DecideProposal(
		ctx, "daemon", "qwen3-14b-q4", ledger.ProposalApproved, "",
		"", time.Now(),
	); err != nil {
		h.t.Fatalf("approve: %v", err)
	}
	// The founder puts the entry in the catalog file by hand (the
	// founder's own merge). There is still no provenance row.
	h.handAddModel("qwen3-14b-q4")

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusForbidden {
		t.Fatalf("pre-provenance delist: %d, want 403: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "qwen3-14b-q4") == nil {
		t.Fatal("the refused delist still removed the entry")
	}
}

// TestDelistStrangerRefused: a member with no proposal behind the
// entry is refused. The entry is in the book, but it is not theirs.
func TestDelistStrangerRefused(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")
	ctx := h.t.Context()
	if err := h.led.EnsureMember(ctx, "eve"); err != nil {
		h.t.Fatalf("ensure eve: %v", err)
	}

	sc, raw := h.delistAs("eve", "qwen3-14b-q4")
	if sc != http.StatusForbidden {
		t.Fatalf("stranger delist: %d, want 403: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "qwen3-14b-q4") == nil {
		t.Fatal("the stranger's refusal still removed the entry")
	}
}

// TestDelistHandAddedRefused: an entry the founder added by hand
// has no owner. No member — not even one with a blessed model of
// their own — can pull it. The refusal names the verb the founder
// runs (#504), so the sentence is an answer even when the founder
// is the one reading it.
func TestDelistHandAddedRefused(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	sc, raw := h.delistAs("daemon", "glm-4.7-flash")
	if sc != http.StatusForbidden {
		t.Fatalf("hand-added delist: %d, want 403: %s", sc, raw)
	}
	if !strings.Contains(raw, "guild catalog delist glm-4.7-flash") ||
		strings.Contains(raw, "ask the founder") {
		t.Fatalf("the refusal does not name the founder's verb: %s", raw)
	}
	if entryByID(h.catalogDoc(), "glm-4.7-flash") == nil {
		t.Fatal("the hand-added entry was removed")
	}
}

// TestDelistFounderPullsSeededEntry: the founder — the --founder
// name — delists the entry the hall booted with (#504). No proposal
// stands behind it, so no member owns it; the founder's pull lands
// anyway. The reply says the founder pulled it, the directive goes
// to every node in the hall rather than the founder's own, the
// member event lands under the founder's name, and the entry is
// gone at version+1.
func TestDelistFounderPullsSeededEntry(t *testing.T) {
	h := newDelistHallWithFounder(t, "founder")
	h.bless("")

	var allMember, memberScope string
	var allCalled, memberCalled bool
	h.q.dropAllNotifier = func(
		_ context.Context, model string,
	) (int, int, error) {
		allCalled, allMember = true, model
		return 4, 5, nil
	}
	h.q.dropNotifier = func(
		_ context.Context, member, model string,
	) (int, int, error) {
		memberCalled, memberScope = true, member+"/"+model
		return 1, 1, nil
	}

	sc, raw := h.delistAs("founder", "glm-4.7-flash")
	if sc != http.StatusOK {
		t.Fatalf("founder delist: %d: %s", sc, raw)
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	if !res.Founder || res.Member != "founder" || res.CatalogVersion != 3 {
		t.Fatalf("reply is wrong: %+v", res)
	}
	if !strings.Contains(res.Note, "as the founder") ||
		!strings.Contains(res.Note, "every connected node in the hall") {
		t.Fatalf("the note does not say the founder pulled it: %q", res.Note)
	}
	if res.Notified != 4 || res.Machines != 5 {
		t.Fatalf("the reply did not count the hall-wide fan-out: %+v", res)
	}
	if !allCalled || allMember != "glm-4.7-flash" {
		t.Fatalf("the hall-wide directive saw (%v, %q)", allCalled, allMember)
	}
	if memberCalled {
		t.Fatalf("the founder's pull fell to the member scope: %q",
			memberScope)
	}
	doc := h.catalogDoc()
	if doc.Version != 3 || entryByID(doc, "glm-4.7-flash") != nil {
		t.Fatalf("the seeded entry survived: version %d", doc.Version)
	}
	// The member's own entry is untouched: the founder pulled one
	// entry, not the book.
	if entryByID(doc, "qwen3-14b-q4") == nil {
		t.Fatal("the founder's pull took the member's entry too")
	}
	events, err := h.led.MemberEvents(t.Context(), "founder")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	var saw bool
	for _, e := range events {
		if e.Kind == ledger.EventModelDelisted &&
			e.Detail == "glm-4.7-flash" {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("no model_delisted event under the founder: %+v", events)
	}
}

// TestDelistCohortPullsSeededEntry: a founding-cohort member who is
// not the --founder name holds the same prerogative (#504): the
// cohort's mark in the ledger is the other half of the founder gate.
func TestDelistCohortPullsSeededEntry(t *testing.T) {
	h := newDelistHallWithFounder(t, "founder")
	ctx := t.Context()
	if err := h.led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("ensure ada: %v", err)
	}
	if err := h.led.Elevate(ctx, "ada", "the assembly's minutes"); err != nil {
		t.Fatalf("elevate ada: %v", err)
	}

	sc, raw := h.delistAs("ada", "glm-4.7-flash")
	if sc != http.StatusOK {
		t.Fatalf("cohort delist: %d: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "glm-4.7-flash") != nil {
		t.Fatal("the cohort's pull did not remove the entry")
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	if !res.Founder {
		t.Fatalf("the cohort's pull is not marked as the founder's: %+v", res)
	}
}

// TestDelistFounderPullsMembersEntryLeavesTrace: the founder pulls an
// entry a member proposed (#504). The member's provenance row goes,
// and the member's history shows the model leaving at the founder's
// hand — the pull is not silent for the owner.
func TestDelistFounderPullsMembersEntryLeavesTrace(t *testing.T) {
	h := newDelistHallWithFounder(t, "founder")
	h.bless("")

	sc, raw := h.delistAs("founder", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("founder pull of a member's entry: %d: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "qwen3-14b-q4") != nil {
		t.Fatal("the entry survived the founder's pull")
	}
	owned, err := h.led.OwnsCatalogEntry(t.Context(), "qwen3-14b-q4", "daemon")
	if err != nil || owned {
		t.Fatalf("ownership survived: %v (owned %v)", err, owned)
	}
	events, err := h.led.MemberEvents(t.Context(), "daemon")
	if err != nil {
		t.Fatalf("owner events: %v", err)
	}
	var traced bool
	for _, e := range events {
		if e.Kind == ledger.EventModelDelisted &&
			e.Detail == "qwen3-14b-q4 (pulled by the founder)" {
			traced = true
		}
	}
	if !traced {
		t.Fatalf("the owner's history lacks the founder's pull: %+v", events)
	}
}

// TestDelistFounderPullSendsNoFounderMail: the founder's pull of an
// unowned entry is no doorbell to themselves. A member's own delist
// still mails the founder once (#473).
func TestDelistFounderPullSendsNoFounderMail(t *testing.T) {
	newMailHall := func(
		t *testing.T, founder string,
	) (*delistHall, *fakeSender, *mailSenders) {
		h := newDelistHallWithFounder(t, founder)
		h.bless("")
		fake := &fakeSender{}
		ms := newMailSenders(discardLogger())
		h.q.fm = &founderMail{
			sender: fake, to: "founder@g.example", guild: "testguild",
			log: discardLogger(), senders: ms,
		}
		return h, fake, ms
	}

	memberHall, fake, ms := newMailHall(t, "founder")
	sc, raw := memberHall.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("member delist: %d: %s", sc, raw)
	}
	ms.stop(5 * time.Second)
	if fake.callCount() != 1 {
		t.Fatalf("the member's delist mailed the founder %d times, want 1",
			fake.callCount())
	}

	founderHall, fake, ms := newMailHall(t, "founder")
	sc, raw = founderHall.delistAs("founder", "glm-4.7-flash")
	if sc != http.StatusOK {
		t.Fatalf("founder pull: %d: %s", sc, raw)
	}
	ms.stop(5 * time.Second)
	if fake.callCount() != 0 {
		t.Fatalf("the founder's own pull mailed the founder %d times, want 0",
			fake.callCount())
	}
}

// TestDelistFounderWithoutHallNotifier: with no hall-wide notifier
// wired, the founder's pull still lands and never falls to the
// member scope — the counts read zero of zero, as the member path
// does with nothing wired.
func TestDelistFounderWithoutHallNotifier(t *testing.T) {
	h := newDelistHallWithFounder(t, "founder")
	var memberCalled bool
	h.q.dropNotifier = func(
		_ context.Context, member, model string,
	) (int, int, error) {
		memberCalled = true
		return 1, 1, nil
	}

	sc, raw := h.delistAs("founder", "glm-4.7-flash")
	if sc != http.StatusOK {
		t.Fatalf("founder delist: %d: %s", sc, raw)
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	if memberCalled || res.Notified != 0 || res.Machines != 0 {
		t.Fatalf("the founder's pull used the member scope: %+v", res)
	}
}

// TestDelistFounderGateReadFailure: the founder gate's ledger read
// fails, and the delist answers 500 rather than guess — neither
// pulling the entry on a maybe nor refusing the founder on a maybe.
func TestDelistFounderGateReadFailure(t *testing.T) {
	h := newDelistHallWithFounder(t, "founder")
	token := mustMemberToken(t, h.memberTokens, "ada")
	h.q.isFounder = func(context.Context, string) (bool, error) {
		return false, errors.New("ledger: closed")
	}
	req, err := http.NewRequest(http.MethodPost,
		h.srv.URL+"/catalog/delist",
		bytesReader(mustJSON(t, map[string]string{"model": "glm-4.7-flash"})),
	)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("delist: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("gate failure = %d, want 500: %s", resp.StatusCode, raw)
	}
	if entryByID(h.catalogDoc(), "glm-4.7-flash") == nil {
		t.Fatal("the refused delist still removed the entry")
	}
}

// TestDelistReAddedRefused: a member delists their own entry, the
// founder re-adds the same id by hand, and the member tries to
// delist it again. The re-added entry has no owner — the delist
// cleared the provenance — so it is refused. This is the ordinary
// delist-then-re-curate sequence.
func TestDelistReAddedRefused(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("first delist: %d: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "qwen3-14b-q4") != nil {
		t.Fatal("the first delist did not remove the entry")
	}

	// The founder re-adds the id by hand — their own curation.
	h.handAddModel("qwen3-14b-q4")

	sc, raw = h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusForbidden {
		t.Fatalf("re-added delist: %d, want 403: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "qwen3-14b-q4") == nil {
		t.Fatal("the refused delist still removed the re-added entry")
	}
}

// TestDelistNamespacedDoesNotOwnPlain: a member's blessing landed
// under a namespaced --as id. The founder adds the plain id by
// hand. The member tries to delist the plain id. The plain id has
// no provenance row — the blessing's row carries the namespaced id
// — so it is refused.
func TestDelistNamespacedDoesNotOwnPlain(t *testing.T) {
	h := newDelistHall(t)
	h.bless("daemon/qwen3-14b-q4")

	// The founder adds the plain id by hand.
	h.handAddModel("qwen3-14b-q4")

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusForbidden {
		t.Fatalf("namespaced-blessing delist: %d, want 403: %s", sc, raw)
	}
	if entryByID(h.catalogDoc(), "qwen3-14b-q4") == nil {
		t.Fatal("the refused delist still removed the plain entry")
	}
}

// TestDelistUnknownId: an id the book does not hold is a 404,
// whether or not the caller owns anything.
func TestDelistUnknownId(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	sc, _ := h.delistAs("daemon", "no-such-model")
	if sc != http.StatusNotFound {
		t.Fatalf("unknown id: %d, want 404", sc)
	}
}

// TestDelistNeedsToken: the route answers the member token like
// every member act. No token, no delist.
func TestDelistNeedsToken(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	req, err := http.NewRequest(http.MethodPost,
		h.srv.URL+"/catalog/delist",
		bytesReader(mustJSON(h.t, map[string]string{
			"model": "qwen3-14b-q4",
		})),
	)
	if err != nil {
		h.t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatalf("delist: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		body, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("tokenless delist: %d, want 401: %s",
			resp.StatusCode, body)
	}
}

// TestDelistShapeRefusals: the method and the body are checked
// before the file is touched.
func TestDelistShapeRefusals(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")
	token := mustMemberToken(h.t, h.memberTokens, "daemon")

	req, _ := http.NewRequest(http.MethodGet,
		h.srv.URL+"/catalog/delist", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		h.t.Fatalf("GET delist: %d, want 405", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodPost,
		h.srv.URL+"/catalog/delist",
		bytesReader(mustJSON(h.t, map[string]string{"model": "  "})))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = h.srv.Client().Do(req)
	if err != nil {
		h.t.Fatalf("blank model: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		h.t.Fatalf("blank model: %d, want 400", resp.StatusCode)
	}
}

// TestDelistNotifiesMemberNodes: the delist carries a model.drop
// directive to the member's connected nodes (#473). The reply counts
// the machines reached and the machines the member holds, and the
// notifier sees the member and the model.
func TestDelistNotifiesMemberNodes(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	var gotMember, gotModel string
	var called bool
	h.q.dropNotifier = func(
		_ context.Context, member, model string,
	) (int, int, error) {
		called = true
		gotMember, gotModel = member, model
		return 2, 3, nil
	}

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("delist: %d: %s", sc, raw)
	}
	if !called {
		t.Fatal("the notifier was never called")
	}
	if gotMember != "daemon" || gotModel != "qwen3-14b-q4" {
		t.Fatalf("notifier saw %q / %q", gotMember, gotModel)
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	if res.Notified != 2 || res.Machines != 3 {
		t.Fatalf("reply counts wrong: %+v", res)
	}
}

// TestDelistNotifierFailureNotesTheReply: when the directive cannot
// be sent — the member's nodes could not be listed — the delist
// still lands, and the reply says the directive was not sent rather
// than report a machine count that was never enumerated.
func TestDelistNotifierFailureNotesTheReply(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	h.q.dropNotifier = func(
		_ context.Context, member, model string,
	) (int, int, error) {
		return 0, 0, errors.New("store down")
	}

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("delist: %d: %s", sc, raw)
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	if !res.Delisted {
		t.Fatal("the delist did not land")
	}
	if !strings.Contains(res.Note, "could not be sent") {
		t.Fatalf("the reply does not note the directive failure: %q",
			res.Note)
	}
}

// TestDelistWithoutNotifierStillDelists: the directive is best
// effort. With no notifier wired (the dev loop's hubless shape), the
// delist still lands and the counts read zero of zero.
func TestDelistWithoutNotifierStillDelists(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("delist: %d: %s", sc, raw)
	}
	var res memberapi.DelistResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("reply: %v: %s", err, raw)
	}
	if !res.Delisted || res.Notified != 0 || res.Machines != 0 {
		t.Fatalf("reply is wrong: %+v", res)
	}
}

// TestDelistMethodNotAllowed pins the handler's own method guard.
// The route's method pattern already refuses a GET at the mux, so
// the guard is reached only when the handler is called directly —
// the test pins it there: a non-POST is refused with the Allow.
func TestDelistMethodNotAllowed(t *testing.T) {
	h := newDelistHall(t)
	req := httptest.NewRequest(http.MethodGet, "/catalog/delist", nil)
	rec := httptest.NewRecorder()
	h.q.delistHandler(rec, req, "daemon")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", allow)
	}
}

// TestDelistBadBody pins the decode guard: a body that is not one
// JSON object is refused before the catalog is touched.
func TestDelistBadBody(t *testing.T) {
	h := newDelistHall(t)
	token := mustMemberToken(t, h.memberTokens, "daemon")
	req, err := http.NewRequest(http.MethodPost,
		h.srv.URL+"/catalog/delist",
		bytesReader([]byte("{not json")),
	)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("delist: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad body = %d, want 400", resp.StatusCode)
	}
}

// TestDelistCatalogLoadRefusal pins the file read's refusal: when
// the catalog file cannot be read, the delist answers 500 and never
// touches the ledger.
func TestDelistCatalogLoadRefusal(t *testing.T) {
	h := newDelistHall(t)
	if werr := os.WriteFile(h.catPath, []byte("{not json"),
		0o644); werr != nil {
		t.Fatalf("corrupt: %v", werr)
	}
	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusInternalServerError {
		t.Fatalf("corrupt catalog = %d: %s, want 500", sc, raw)
	}
}

// TestWireModelDropNotifierInvokesTheHub pins the wiring: the
// queue's drop notifiers, once wired to a hub, send the directive
// through it — the member scope and the hall-wide one (#504). The
// hub holds no bindings, so the directive reaches zero of zero
// machines and reports no error.
func TestWireModelDropNotifierInvokesTheHub(t *testing.T) {
	h := newDelistHall(t)
	hubInstance := hub.New(hub.Config{Tokens: map[string]string{}})
	wireModelDropNotifier(h.q, hubInstance)
	reached, total, err := h.q.dropNotifier(
		context.Background(), "daemon", "qwen3-14b-q4",
	)
	if err != nil {
		t.Fatalf("the wired notifier errored: %v", err)
	}
	if reached != 0 || total != 0 {
		t.Fatalf("dropNotifier = (%d, %d), want (0, 0) — no nodes bound",
			reached, total)
	}
	reached, total, err = h.q.dropAllNotifier(
		context.Background(), "qwen3-14b-q4",
	)
	if err != nil {
		t.Fatalf("the wired hall-wide notifier errored: %v", err)
	}
	if reached != 0 || total != 0 {
		t.Fatalf("dropAllNotifier = (%d, %d), want (0, 0) — no nodes bound",
			reached, total)
	}
}
