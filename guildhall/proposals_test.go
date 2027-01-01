package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

type surface struct {
	led     *ledger.Store
	cat     *catalog.Service
	catPath string
	pubPath string
	srv     *httptest.Server
	t       *testing.T
	q       *proposalQueue
	intake  func(nodeID string, p *protocol.ModelPropose)
}

func newSurface(t *testing.T) *surface {
	ctx := context.Background()
	t.Helper()
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	doc := catalog.Document{
		Version: 1,
		Models: []protocol.ModelEntry{
			{
				ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
				Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
				TierMin: "t1",
			},
			{
				ID: "glm-4.7-flash", Quant: "q3_k_xl", Context: 131072,
				Price:   protocol.Price{InPer1k: 3, OutPer1k: 6},
				TierMin: "t2",
			},
		},
	}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if werr := os.WriteFile(catPath, b, 0o644); werr != nil {
		t.Fatalf("write catalog: %v", werr)
	}
	pubPEM, err := catalog.GenerateKey(keyPath)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	pubPath := filepath.Join(dir, "pub.pem")
	if werr := os.WriteFile(pubPath, pubPEM, 0o644); werr != nil {
		t.Fatalf("write public half: %v", werr)
	}
	led, err := ledger.Open(ctx, filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember(ctx, "daemon"); err != nil {
		t.Fatalf("ensure member: %v", err)
	}
	catSvc, err := catalog.Open(catalog.Config{
		Path: catPath, KeyPath: keyPath,
	})
	if err != nil {
		t.Fatalf("catalog service: %v", err)
	}
	q := proposalQueueOf(led, catPath, nil, nil, discardLogger())
	if q == nil {
		t.Fatal("the queue did not wire")
	}
	nodes := identity.NewMap(map[string]string{
		"n_bound":  "ntok_bound",
		"n_daemon": "ntok_daemon",
	})
	if err := nodes.Bind(ctx, "n_daemon", "daemon"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	mux := http.NewServeMux()
	mountProposalRoutes(mux, q, nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	log := discardLogger()
	return &surface{
		led: led, cat: catSvc, catPath: catPath, pubPath: pubPath,
		srv: srv, t: t, q: q,
		intake: proposalIntakeOf(nodes, led, log, nil),
	}
}

// propose queues a declared draft (#540): the stated facts alone —
// quant, context window, parameter count, serving-box VRAM. No
// container, no files; the queue holds facts, never a measured set.
func (s *surface) propose(
	member, model, quant string,
	contextWindow, params, vramMiB int,
) {
	s.t.Helper()
	ctx := s.t.Context()
	if err := s.led.EnsureMember(ctx, member); err != nil {
		s.t.Fatalf("ensure %s: %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:       model,
		Quant:       quant,
		Context:     contextWindow,
		Params:      params,
		VRAMTotalMB: vramMiB,
		Engine:      "llama.cpp",
	}
	if _, _, err := s.led.ProposeModel(ctx,
		member, "n_"+member, p, p.Params, p.VRAMTotalMB, time.Now(),
	); err != nil {
		s.t.Fatalf("propose %s: %v", model, err)
	}
}

// listProposals GETs the proposal queue, the one route the suite
// reads.
func (s *surface) listProposals() (int, []byte) {
	s.t.Helper()
	path := "/catalog/proposals"
	resp, err := http.Get(s.srv.URL + path)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func (s *surface) post(path string, body any) (int, []byte) {
	s.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		s.t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(
		s.srv.URL+path, "application/json", bytes.NewReader(b),
	)
	if err != nil {
		s.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestApproveLoop(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768, 14000000000, 24576)

	status, body := s.listProposals()
	if status != http.StatusOK {
		t.Fatalf("list: %d: %s", status, body)
	}
	var views []proposalView
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("list body: %v: %s", err, body)
	}
	if len(views) != 1 {
		t.Fatalf("queue holds %d drafts, want 1", len(views))
	}
	v := views[0]
	if v.Member != "daemon" || v.Model != "qwen3-14b-q4" ||
		v.Quant != "q4_k_m" || v.Context != 32768 ||
		v.Params != 14000000000 || v.VRAMTotalMB != 24576 ||
		v.Engine != "llama.cpp" {
		t.Fatalf("the draft's facts are not pre-filled: %+v", v)
	}
	if v.SuggestedTier == "" || v.SuggestedPrice.InPer1k == 0 {
		t.Fatalf("the derived defaults are not spelled: %+v", v)
	}

	status, body = s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	var result approveResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("approve body: %v: %s", err, body)
	}
	if !result.Approved || result.CatalogVersion != 2 {
		t.Fatalf("approve result is wrong: %+v", result)
	}

	b, err := os.ReadFile(s.catPath)
	if err != nil {
		t.Fatalf("read catalog file: %v", err)
	}
	var doc catalog.Document
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("catalog file is not a document: %v", err)
	}
	if doc.Version != 2 || len(doc.Models) != 3 {
		t.Fatalf("file has version %d and %d models, want 2 and 3",
			doc.Version, len(doc.Models))
	}
	var blessed *protocol.ModelEntry
	for i := range doc.Models {
		if doc.Models[i].ID == "qwen3-14b-q4" {
			blessed = &doc.Models[i]
		}
	}
	if blessed == nil {
		t.Fatal("the blessed entry is not in the file")
	}
	// The entry is the draft's declared facts with the founder's
	// policy (#540): no artifact set, no files, no bytes anywhere.
	if blessed.Quant != "q4_k_m" || blessed.Context != 32768 ||
		len(blessed.Artifacts) != 0 || len(blessed.Files) != 0 {
		t.Fatalf("the blessed entry is not the declared shape: %+v", blessed)
	}
	if blessed.TierMin != v.SuggestedTier ||
		blessed.Price != v.SuggestedPrice {
		t.Fatalf("the entry is not at the derived policy: %+v", blessed)
	}

	if _, err := s.cat.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	ver, body2, sig := s.cat.Snapshot()
	if ver != 2 {
		t.Fatalf("published version = %d, want 2", ver)
	}
	signed := catalog.Signed{Version: ver, Catalog: body2, Signature: sig}
	pub, err := catalog.LoadPublicKey(s.pubPath)
	if err != nil {
		t.Fatalf("read public key: %v", err)
	}
	if err := catalog.Verify(signed, pub); err != nil {
		t.Fatalf("the republished catalog does not verify: %v", err)
	}
}

// TestApproveHealsOldShapeFile pins the self-heal (#563): the state
// file still carries the retired blocks, the merge loads it
// stripped, and the file it writes carries the stripped shape. The
// file heals on the first write, no founder hand-edit required.
func TestApproveHealsOldShapeFile(t *testing.T) {
	s := newSurface(t)
	old := catalog.Document{
		Version: 9,
		Models: []protocol.ModelEntry{{
			ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
			Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			TierMin: "t1",
			Files: []protocol.ModelFile{{
				Name:   "mock-8b-q4.gguf",
				SHA256: strings.Repeat("9f2c", 16),
				Bytes:  1048576,
			}},
		}},
	}
	b, err := json.MarshalIndent(old, "", " ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if werr := os.WriteFile(s.catPath, b, 0o644); werr != nil {
		t.Fatalf("write old-shape catalog: %v", werr)
	}

	s.propose("daemon", "glm-4.7-flash", "q3_k_xl", 131072, 0, 0)
	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}

	raw, err := os.ReadFile(s.catPath)
	if err != nil {
		t.Fatalf("read healed file: %v", err)
	}
	if bytes.Contains(raw, []byte("gguf")) ||
		bytes.Contains(raw, []byte(strings.Repeat("9f2c", 16))) {
		t.Fatalf("the retired block survived the write:\n%s", raw)
	}
	doc, err := catalog.Load(s.catPath, nil)
	if err != nil {
		t.Fatalf("the healed file does not load: %v", err)
	}
	if doc.Version != 10 || len(doc.Models) != 2 {
		t.Fatalf(
			"healed = v%d with %d models, want v10 with 2",
			doc.Version, len(doc.Models),
		)
	}
	for _, m := range doc.Models {
		if len(m.Files) != 0 || len(m.Artifacts) != 0 {
			t.Fatalf("entry %s carries bytes: %+v", m.ID, m)
		}
	}
}

func TestApproveExplicitPolicy(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768, 14000000000, 24576)

	in, out := int64(7), int64(14)
	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
		"tier": "t3", "price_in": in, "price_out": out,
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	d, err := catalog.Load(s.catPath, nil)
	if err != nil {
		t.Fatalf("reload file: %v", err)
	}
	for i := range d.Models {
		if d.Models[i].ID == "qwen3-14b-q4" {
			if d.Models[i].TierMin != "t3" ||
				d.Models[i].Price.InPer1k != in ||
				d.Models[i].Price.OutPer1k != out {
				t.Fatalf("the explicit policy did not land: %+v", d.Models[i])
			}
			return
		}
	}
	t.Fatal("the blessed entry is missing")
}

// TestApproveAlreadyBlessed pins the merge's idempotent re-run
// (#540): a draft whose declared facts match the cataloged entry's
// resolves as already blessed — the standing entry's own policy
// stands, whatever bytes it may still carry from an older shape.
// The queue shows no conflict for the matching facts.
func TestApproveAlreadyBlessed(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	// The fixture's glm-4.7-flash entry still carries an artifact
	// set from the old measured shape; the facts arbitrate, not the
	// bytes.
	s.propose("daemon", "glm-4.7-flash", "q3_k_xl", 131072, 0, 0)

	_, body := s.listProposals()
	var views []proposalView
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("list body: %v: %s", err, body)
	}
	if len(views) != 1 || len(views[0].Conflicts) != 0 {
		t.Fatalf("matching facts show conflicts: %+v", views)
	}

	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	var result approveResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("approve body: %v", err)
	}
	if !result.AlreadyBlessed {
		t.Fatalf("matching facts did not read as already blessed: %+v", result)
	}
	if again, _ := s.led.PendingProposal(ctx,
		"daemon", "glm-4.7-flash",
	); again != nil {
		t.Fatal("the queue row was not resolved")
	}
}

func TestCollisionRefuses(t *testing.T) {
	s := newSurface(t)
	// The cataloged glm-4.7-flash states q3_k_xl at 131072; a draft
	// with a different quant claims facts the entry does not hold.
	s.propose("daemon", "glm-4.7-flash", "q8_0", 131072, 0, 0)

	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
	})
	if status != http.StatusConflict {
		t.Fatalf("approve over a divergent cataloged id: %d: %s",
			status, body)
	}
	if !strings.Contains(string(body), "declared facts differ") {
		t.Fatalf("the conflict does not name the facts: %s", body)
	}

	status, body = s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
		"as": "glm-4.7-flash-bd",
	})
	if status != http.StatusOK {
		t.Fatalf("approve --as: %d: %s", status, body)
	}
	d, err := catalog.Load(s.catPath, nil)
	if err != nil {
		t.Fatalf("reload file: %v", err)
	}
	found := false
	for i := range d.Models {
		if d.Models[i].ID == "glm-4.7-flash-bd" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the namespaced entry is missing: %+v", d.Models)
	}
}

func TestQueueShowsCollision(t *testing.T) {
	s := newSurface(t)
	// The cataloged glm-4.7-flash states q3_k_xl; each rival draft
	// diverges from it and from the other, and each view names both
	// conflicts.
	s.propose("daemon", "glm-4.7-flash", "q8_0", 131072, 0, 0)
	s.propose("other", "glm-4.7-flash", "q4_k_m", 131072, 0, 0)

	_, body := s.listProposals()
	var views []proposalView
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("list body: %v: %s", err, body)
	}
	if len(views) != 2 {
		t.Fatalf("queue holds %d drafts, want 2", len(views))
	}
	for i := range views {
		if len(views[i].Conflicts) != 2 {
			t.Fatalf("draft %s does not see both conflicts: %+v",
				views[i].Member, views[i])
		}
	}
}

func TestDenyPins(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	s.propose("daemon", "mistral-7b-q4", "q4_k_m", 32768, 7000000000, 16384)

	status, body := s.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon", "model": "mistral-7b-q4",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("deny without a reason: %d: %s", status, body)
	}
	status, body = s.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon",
		"model":  "mistral-7b-q4",
		"reason": "that id names a model the guild does not stand behind",
	})
	if status != http.StatusOK {
		t.Fatalf("deny: %d: %s", status, body)
	}
	if _, pending := s.led.PendingProposal(ctx,
		"daemon", "mistral-7b-q4",
	); pending != nil {
		t.Fatal("the denied draft is still in the queue")
	}
	events, err := s.led.Events(ctx, "daemon")
	if err != nil || len(events) != 1 {
		t.Fatalf("events: %v %+v", err, events)
	}
	if events[0].Kind != ledger.EventModelDenied {
		t.Fatalf("event kind = %q, want model_denied", events[0].Kind)
	}

	doc, err := catalog.Load(s.catPath, nil)
	if err != nil || doc.Version != 1 || len(doc.Models) != 2 {
		t.Fatalf("a deny edited the catalog: %v %d %d",
			err, doc.Version, len(doc.Models))
	}
}

func TestIntakeAttributes(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	// The frame carries the declared facts only (#541): the wire
	// sub-issue removed the byte contract, and the row writes the
	// empty shape on its own.
	p := &protocol.ModelPropose{
		Model:       "qwen3-14b-q4",
		Quant:       "q4_k_m",
		Context:     32768,
		Engine:      "llama.cpp",
		Params:      14000000000,
		VRAMTotalMB: 24576,
	}
	// The intake hands off to its own goroutine (the read-loop
	// contract), so the tests wait out the drain.
	waitFor := func(want int) []ledger.ModelProposal {
		t.Helper()
		var pending []ledger.ModelProposal
		testutil.Poll(
			t,
			fmt.Sprintf("%d pending proposals", want),
			2*time.Second,
			func() bool {
				pending, _ = s.led.PendingProposals(ctx)
				return len(pending) == want
			},
		)
		return pending
	}

	s.intake("n_ghost", p)
	// The window in which an unbound draft would have queued.
	time.Sleep(100 * time.Millisecond)
	pending, _ := s.led.PendingProposals(ctx)
	if len(pending) != 0 {
		t.Fatalf("an unbound draft queued under %q", pending[0].Member)
	}
	s.intake("n_daemon", p)
	pending = waitFor(1)
	if len(pending) != 1 || pending[0].Member != "daemon" {
		t.Fatalf("the bound draft is wrong: %+v", pending)
	}
	row := pending[0]
	if row.Container != "" || len(row.Files) != 0 {
		t.Fatalf("the row kept the measured bytes: %+v", row)
	}
	if row.Quant != "q4_k_m" || row.Context != 32768 ||
		row.Params != 14000000000 || row.VRAMTotalMB != 24576 {
		t.Fatalf("the row lost the declared facts: %+v", row)
	}
}

// TestIntakeCarriesTheDeclaredFacts pins #539's hall half: the
// declared facts ride the frame from the daemon lane, and the row
// the queue holds is the member's word — params and VRAM, zero
// when the frame does not state them (an old daemon's shape).
func TestIntakeCarriesTheDeclaredFacts(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	waitFor := func(want int) []ledger.ModelProposal {
		t.Helper()
		var pending []ledger.ModelProposal
		testutil.Poll(
			t,
			fmt.Sprintf("%d pending proposals", want),
			2*time.Second,
			func() bool {
				pending, _ = s.led.PendingProposals(ctx)
				return len(pending) == want
			},
		)
		return pending
	}

	stated := &protocol.ModelPropose{
		Model:       "qwen3-14b-q4",
		Quant:       "q4_k_m",
		Context:     32768,
		Engine:      "llama.cpp",
		Params:      14,
		VRAMTotalMB: 24576,
	}
	s.intake("n_daemon", stated)
	pending := waitFor(1)
	if pending[0].Params != 14 || pending[0].VRAMTotalMB != 24576 {
		t.Fatalf("the row lost the declared facts: %+v", pending[0])
	}

	// An old daemon's frame carries neither field; the row holds
	// zero, the honest unstated value.
	legacy := &protocol.ModelPropose{
		Model:   "qwen3-32b-q4",
		Quant:   "q4_k_m",
		Context: 32768,
		Engine:  "llama.cpp",
	}
	s.intake("n_daemon", legacy)
	pending = waitFor(2)
	byModel := map[string]ledger.ModelProposal{}
	for _, row := range pending {
		byModel[row.Model] = row
	}
	if row := byModel["qwen3-32b-q4"]; row.Params != 0 ||
		row.VRAMTotalMB != 0 {
		t.Fatalf("the legacy frame's row invented facts: %+v", row)
	}
}

// TestDraftChangedDeclaredFacts pins #538's doorbell half: a
// re-send whose parameter count or serving-box VRAM changed is a
// new draft, so the founder notice rings again. Identical facts
// are the member's same word, and the notice stays silent — the
// #523 gate extended to the declared facts the row now holds.
func TestDraftChangedDeclaredFacts(t *testing.T) {
	draft := func(params, vram int) *ledger.ModelProposal {
		return &ledger.ModelProposal{
			Node: "n_daemon", Quant: "q4_k_m",
			Context: 32768, Engine: "llama.cpp", Params: params,
			VRAMTotalMB: vram,
		}
	}
	if draftChanged(draft(0, 0), draft(0, 0)) {
		t.Fatal("identical drafts answered as changed")
	}
	if !draftChanged(draft(7000000000, 49152), draft(14000000000, 49152)) {
		t.Fatal("a changed parameter count answered as the same word")
	}
	if !draftChanged(draft(7000000000, 24576), draft(7000000000, 49152)) {
		t.Fatal("a changed VRAM answered as the same word")
	}
}

// TestQuantBitsPerParam pins the family table: the q label names
// its own width, the floating-point families store 16, and an
// unrecognized label reads as the q4 floor.
func TestQuantBitsPerParam(t *testing.T) {
	for _, tc := range []struct {
		quant string
		want  int64
	}{
		{"q4_k_m", 4}, {"q8_0", 8}, {"iq3_xs", 3}, {"iq1_s", 1},
		{"fp16", 16}, {"bf16", 16},
		// The fp4 and fp8 families store their own width — nvfp4
		// is a blessed container format, mxfp4 and fp8 real labels
		// a member's --quant can carry (#546 review).
		{"nvfp4", 4}, {"mxfp4", 4}, {"fp8", 8},
		{"exl3-v3", 4}, // unrecognized: the q4 floor
	} {
		if got := quantBitsPerParam(tc.quant); got != tc.want {
			t.Fatalf("quantBitsPerParam(%q) = %d, want %d",
				tc.quant, got, tc.want)
		}
	}
}

// TestSuggestTierPrice pins the derivation from the declared
// facts (#540): the weights read from the parameter count and the
// quant family's bits per parameter, or from the stated VRAM when
// the count is unstated, plus the KV allowance the window drives.
func TestSuggestTierPrice(t *testing.T) {

	// A 14B-q4 at the anchor's 32k window: 7 GiB of weights plus
	// the 8 GiB allowance — 15 GiB, t2's top edge.
	tier, price := SuggestTierPrice("q4_k_m", 32768, 14000000000, 0)
	if tier != "t2" || price.InPer1k != 2 || price.OutPer1k != 4 {
		t.Fatalf("14B-q4 at 32k suggests %s %+v, want t2 2:4", tier, price)
	}

	// A 32B-q4 at 32k: 16 GiB of weights plus 8 — past t3's floor.
	tier, price = SuggestTierPrice("q4_k_m", 32768, 32000000000, 0)
	if tier != "t3" || price.InPer1k != 3 || price.OutPer1k != 6 {
		t.Fatalf("32B-q4 at 32k suggests %s %+v, want t3 3:6", tier, price)
	}

	// Params unstated: the stated serving-box VRAM is the weights.
	if a, _ := SuggestTierPrice("q4_k_m", 8192, 0, 8192); a != "t2" {
		t.Fatalf("8 GiB box at 8k tier = %s, want t2", a)
	}
	// Neither stated: the allowance alone.
	if a, _ := SuggestTierPrice("q4_k_m", 8192, 0, 0); a != "t1" {
		t.Fatalf("facts unstated tier = %s, want t1", a)
	}

	// The high-precision families climb one class and double the
	// price: a 14B-q8 at 8k reads 14 GiB of weights (t2), a
	// 14B-fp16 at 32k reads 28 (t4) — each lands one class up, at
	// the band's column doubled.
	for _, tc := range []struct {
		quant           string
		context         int
		wantTier        string
		wantIn, wantOut int64
	}{
		{"q8_0", 8192, "t3", 4, 8},
		{"fp16", 32768, "t5", 8, 16},
	} {
		tier, price = SuggestTierPrice(tc.quant, tc.context, 14000000000, 0)
		if tier != tc.wantTier || price.InPer1k != tc.wantIn ||
			price.OutPer1k != tc.wantOut {
			t.Fatalf("%s at %dk suggests %s %+v, want %s %d:%d",
				tc.quant, tc.context/1024, tier, price,
				tc.wantTier, tc.wantIn, tc.wantOut)
		}
	}

	// A 20B-mxfp4 at 32k: the fp4 family reads 4 bits, so the
	// weights are 10 GiB and the 17.3 GiB total lands in t3 — the
	// high-precision climb lifts it to t4 at t3's column doubled.
	tier, price = SuggestTierPrice("mxfp4", 32768, 20000000000, 0)
	if tier != "t4" || price.InPer1k != 6 || price.OutPer1k != 12 {
		t.Fatalf("20B-mxfp4 suggests %s %+v, want t4 6:12", tier, price)
	}

	// A 120B-q4 and its q8 sibling at a 128k window: the top of
	// the table, the climb with no class above it.
	tier, price = SuggestTierPrice("q4_k_m", 131072, 120000000000, 0)
	if tier != "t5" || price.InPer1k != 6 || price.OutPer1k != 12 {
		t.Fatalf("120B-q4 suggests %s %+v, want t5 6:12", tier, price)
	}
	tier, price = SuggestTierPrice("q8_0", 131072, 120000000000, 0)
	if tier != "t5" || price.InPer1k != 12 || price.OutPer1k != 24 {
		t.Fatalf("120B-q8 suggests %s %+v, want t5 12:24", tier, price)
	}

	// Absurd claims saturate at the table's top, never below the
	// honest read.
	for _, tc := range []struct {
		name    string
		context int
		params  int
		vram    int
	}{
		{"context", 1 << 45, 14000000000, 0},
		{"params", 32768, 1 << 62, 0},
		{"vram", 32768, 0, 1 << 40},
	} {
		tier, price = SuggestTierPrice("q4_k_m", tc.context, tc.params, tc.vram)
		if tier != "t5" || price.InPer1k != 6 || price.OutPer1k != 12 {
			t.Fatalf("an absurd %s suggests %s %+v, want t5 6:12",
				tc.name, tier, price)
		}
	}
}

func TestProposalRoutesFounderGated(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	dir := t.TempDir()
	memberTokens, err := membertoken.CreateFile(
		filepath.Join(dir, "member-tokens.json"),
	)
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	if err := s.led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember(ada): %v", err)
	}
	adaToken, err := memberTokens.Issue(ctx, "ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}
	founderKey, err := memberTokens.Issue(ctx, "founder")
	if err != nil {
		t.Fatalf("Issue(founder): %v", err)
	}
	msurf := memberWiringOf(memberTokens, nil, s.led, "founder", -100,
		nil, 0, nil, discardLogger())
	mux := http.NewServeMux()
	mountProposalRoutes(mux, s.q, founderGateOf(msurf))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	sc, _, err := proposalGateGet(srv, "")
	if err != nil || sc != http.StatusUnauthorized {
		t.Fatalf("keyless read: %d, %v, want 401", sc, err)
	}

	sc, _, err = proposalGateGet(srv, adaToken)
	if err != nil || sc != http.StatusForbidden {
		t.Fatalf("plain-member read: %d, %v, want 403", sc, err)
	}

	sc, body, err := proposalGateGet(srv, founderKey)
	if err != nil || sc != http.StatusOK {
		t.Fatalf("founder read: %d, %v, want 200", sc, err)
	}
	if !strings.HasPrefix(body, "[") {
		t.Fatalf("founder read lost the queue: %s", body)
	}
}

func proposalGateGet(
	srv *httptest.Server, key string,
) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/catalog/proposals", nil)
	if err != nil {
		return 0, "", err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(b), err
}

// TestDeclaredFactsDifferConflict pins both compares the queue
// runs on declared facts (#540): against another member's draft of
// the same id, and against the catalog's own entry after the
// first blessing lands.
func TestDeclaredFactsDifferConflict(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-32b-q4", "q4_k_m", 32768, 32000000000, 0)
	s.propose("other", "qwen3-32b-q4", "q8_0", 32768, 32000000000, 0)

	// Two pending declared drafts of one id compare their stated
	// facts — the only facts they carry — and each sees the
	// divergence.
	_, body := s.listProposals()
	var views []proposalView
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("list body: %v: %s", err, body)
	}
	if len(views) != 2 {
		t.Fatalf("queue holds %d drafts, want 2", len(views))
	}
	for i := range views {
		if len(views[i].Conflicts) != 1 ||
			!strings.Contains(views[i].Conflicts[0], "declared facts") {
			t.Fatalf("draft %s does not see the divergence: %+v",
				views[i].Member, views[i])
		}
	}

	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-32b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	// The blessed entry is file-less with the daemon's facts, so
	// the divergent draft now conflicts with the catalog itself.
	_, body = s.listProposals()
	views = nil
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("post-approve list body: %v: %s", err, body)
	}
	if len(views) != 1 || len(views[0].Conflicts) != 1 ||
		!strings.Contains(views[0].Conflicts[0], "declared facts") {
		t.Fatalf("the divergent draft misses the catalog conflict: %+v", views)
	}
	status, body = s.post("/catalog/proposals/approve", map[string]any{
		"member": "other", "model": "qwen3-32b-q4",
	})
	if status != http.StatusConflict ||
		!strings.Contains(string(body), "declared facts differ") {
		t.Fatalf("approve over divergent facts: %d: %s", status, body)
	}
}
