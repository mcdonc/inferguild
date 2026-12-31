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

func hexOf(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return string(b)
}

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
				Files: []protocol.ModelFile{{
					Name: "mock-8b-q4.gguf", SHA256: hexOf('a'), Bytes: 124,
					URL: "http://127.0.0.1:8080/w/mock-8b-q4.gguf",
				}},
			},
			{
				ID: "glm-4.7-flash", Quant: "q3_k_xl", Context: 131072,
				Price:   protocol.Price{InPer1k: 3, OutPer1k: 6},
				TierMin: "t2",
				Artifacts: []protocol.ArtifactSet{{
					Format: "gguf",
					Files: []protocol.ModelFile{{
						Name:   "glm-4.7-flash.gguf",
						SHA256: hexOf('b'),
						Bytes:  200,
					}},
				}},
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

func (s *surface) propose(
	member, model string,
	c byte, contextWindow, size int,
) {
	s.t.Helper()
	ctx := s.t.Context()
	if err := s.led.EnsureMember(ctx, member); err != nil {
		s.t.Fatalf("ensure %s: %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:     model,
		Container: "gguf",
		Quant:     "q4_k_m",
		Context:   contextWindow,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: model + ".gguf", SHA256: hexOf(c), Bytes: int64(size),
		}},
	}
	if _, _, err := s.led.ProposeModel(ctx,
		member, "n_"+member, p, 0, 0, time.Now(),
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
	s.propose("daemon", "qwen3-14b-q4", 'c', 32768, 1000)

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
		v.Container != "gguf" || v.Quant != "q4_k_m" ||
		v.Context != 32768 || v.Engine != "llama.cpp" ||
		len(v.Files) != 1 || v.Digest == "" {
		t.Fatalf("the draft's fields are not pre-filled: %+v", v)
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
	if len(blessed.Artifacts) != 1 ||
		blessed.Artifacts[0].Format != "gguf" ||
		blessed.Artifacts[0].Files[0].SHA256 != hexOf('c') {
		t.Fatalf("the blessed entry lost the measured set: %+v", blessed)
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
	fd, _ := catalog.FilesDigest(blessed.Artifacts[0].Files)
	if !s.cat.Advertised("qwen3-14b-q4", fd) {
		t.Fatal("the attestation gate does not recognize the blessed digest")
	}
}

func TestApproveExplicitPolicy(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-14b-q4", 'c', 32768, 1000)

	in, out := int64(7), int64(14)
	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
		"tier": "t3", "price_in": in, "price_out": out,
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	d, err := catalog.Load(s.catPath)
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

func TestApproveAlreadyBlessed(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	s.propose("daemon", "glm-4.7-flash", 'b', 131072, 200)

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
		t.Fatalf("same bytes did not read as already blessed: %+v", result)
	}
	if again, _ := s.led.PendingProposal(ctx,
		"daemon", "glm-4.7-flash",
	); again != nil {
		t.Fatal("the queue row was not resolved")
	}
}

func TestCollisionRefuses(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "glm-4.7-flash", 'f', 131072, 1000)

	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
	})
	if status != http.StatusConflict {
		t.Fatalf("approve over a divergent cataloged id: %d: %s",
			status, body)
	}
	catalogedDigest, _ := catalog.FilesDigest([]protocol.ModelFile{{
		Name: "glm-4.7-flash.gguf", SHA256: hexOf('b'), Bytes: 200,
	}})
	proposedDigest, _ := catalog.FilesDigest([]protocol.ModelFile{{
		Name: "glm-4.7-flash.gguf", SHA256: hexOf('f'), Bytes: 1000,
	}})
	if !strings.Contains(string(body), catalogedDigest) ||
		!strings.Contains(string(body), proposedDigest) {
		t.Fatalf("the conflict does not name both digests: %s", body)
	}

	status, body = s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
		"as": "glm-4.7-flash-bd",
	})
	if status != http.StatusOK {
		t.Fatalf("approve --as: %d: %s", status, body)
	}
	d, err := catalog.Load(s.catPath)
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
	s.propose("daemon", "glm-4.7-flash", 'f', 131072, 1000)
	s.propose("other", "glm-4.7-flash", '7', 131072, 1000)

	_, body := s.listProposals()
	var views []proposalView
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("list body: %v: %s", err, body)
	}
	if len(views) != 2 {
		t.Fatalf("queue holds %d drafts, want 2", len(views))
	}
	for i := range views {
		if len(views[i].Conflicts) < 2 {
			t.Fatalf("draft %s does not see both conflicts: %+v",
				views[i].Member, views[i])
		}
	}
}

func TestDenyPins(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	s.propose("daemon", "mistral-7b-q4", 'd', 32768, 1000)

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

	doc, err := catalog.Load(s.catPath)
	if err != nil || doc.Version != 1 || len(doc.Models) != 2 {
		t.Fatalf("a deny edited the catalog: %v %d %d",
			err, doc.Version, len(doc.Models))
	}
}

func TestIntakeAttributes(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	p := &protocol.ModelPropose{
		Model:     "qwen3-14b-q4",
		Container: "gguf",
		Quant:     "q4_k_m",
		Context:   32768,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "qwen3-14b-q4.gguf", SHA256: hexOf('c'), Bytes: 1000,
		}},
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

func giB(n int64) int64 { return n << 30 }

// TestDraftChangedDeclaredFacts pins #538's doorbell half: a
// re-send whose parameter count or serving-box VRAM changed is a
// new draft, so the founder notice rings again. Identical facts
// are the member's same word, and the notice stays silent — the
// #523 gate extended to the declared facts the row now holds.
func TestDraftChangedDeclaredFacts(t *testing.T) {
	draft := func(params, vram int) *ledger.ModelProposal {
		return &ledger.ModelProposal{
			Node: "n_daemon", Container: "gguf", Quant: "q4_k_m",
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

func fileOf(name string, bytes int64) protocol.ModelFile {
	return protocol.ModelFile{Name: name, SHA256: hexOf('e'), Bytes: bytes}
}

func TestSuggestTierPrice(t *testing.T) {

	weights := giB(9)
	tier, price := SuggestTierPrice("q4_k_m", 32768,
		[]protocol.ModelFile{fileOf("m-14b.gguf", weights)})
	if tier != "t3" || price.InPer1k != 3 || price.OutPer1k != 6 {
		t.Fatalf("14B-q4 at 32k suggests %s %+v, want t3 3:6", tier, price)
	}

	if a, _ := SuggestTierPrice("q4_k_m", 8192,
		[]protocol.ModelFile{fileOf("m-14b.gguf", weights)}); a != "t2" {
		t.Fatalf("14B-q4 at 8k tier = %s, want t2", a)
	}

	shards := []protocol.ModelFile{
		fileOf("m-32b-00001-of-00003.safetensors", giB(6)),
		fileOf("m-32b-00002-of-00003.safetensors", giB(6)),
		fileOf("m-32b-00003-of-00003.safetensors", giB(6)),
	}
	tier, price = SuggestTierPrice("q4_k_m", 32768, shards)
	if tier != "t4" || price.InPer1k != 4 || price.OutPer1k != 8 {
		t.Fatalf("32B-q4 across 3 shards suggests %s %+v, want t4 4:8",
			tier, price)
	}

	for _, q := range []string{"q8_0", "fp16"} {
		tier, price = SuggestTierPrice(q, 8192,
			[]protocol.ModelFile{fileOf("m-7b.safetensors", giB(4))})
		if tier != "t2" || price.InPer1k != 2 || price.OutPer1k != 4 {
			t.Fatalf("%s at 8k suggests %s %+v, want t2 2:4", q, tier, price)
		}
	}

	big := []protocol.ModelFile{fileOf("m-120b.gguf", giB(64))}
	tier, price = SuggestTierPrice("q4_k_m", 131072, big)
	if tier != "t5" || price.InPer1k != 6 || price.OutPer1k != 12 {
		t.Fatalf("120B-q4 suggests %s %+v, want t5 6:12", tier, price)
	}
	tier, price = SuggestTierPrice("q8_0", 131072, big)
	if tier != "t5" || price.InPer1k != 12 || price.OutPer1k != 24 {
		t.Fatalf("120B-q8 suggests %s %+v, want t5 12:24", tier, price)
	}

	tier, price = SuggestTierPrice("q4_k_m", 1<<45,
		[]protocol.ModelFile{fileOf("m-14b.gguf", weights)})
	if tier != "t5" || price.InPer1k != 6 || price.OutPer1k != 12 {
		t.Fatalf("an absurd context suggests %s %+v, want t5 6:12", tier, price)
	}
	tier, price = SuggestTierPrice("q4_k_m", 32768,
		[]protocol.ModelFile{fileOf("m-huge.gguf", int64(1)<<62)})
	if tier != "t5" || price.InPer1k != 6 || price.OutPer1k != 12 {
		t.Fatalf("an absurd byte total suggests %s %+v, want t5 6:12", tier, price)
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
		nil, 0, discardLogger())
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

// proposeDeclared queues a declared (appliance) draft (#481): no
// container, no files, the stated quant and context alone.
func (s *surface) proposeDeclared(
	member, model, quant string, contextWindow int,
) {
	s.t.Helper()
	ctx := s.t.Context()
	if err := s.led.EnsureMember(ctx, member); err != nil {
		s.t.Fatalf("ensure %s: %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:   model,
		Quant:   quant,
		Context: contextWindow,
		Engine:  "olares-router",
	}
	if _, _, err := s.led.ProposeModel(ctx,
		member, "n_"+member, p, 0, 0, time.Now(),
	); err != nil {
		s.t.Fatalf("propose %s: %v", model, err)
	}
}

// TestDeclaredProposalLoop pins the appliance lane's hall-side
// life (#481): the queue view shows the file-less shape, the
// approve blesses a file-less entry, the re-approve of the same
// declared facts resolves as already blessed, and the deny still
// removes a row.
func TestDeclaredProposalLoop(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	s.proposeDeclared("daemon", "qwen3-32b-q4", "q4_k_m", 32768)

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
	if !v.Declared || v.Container != "" || len(v.Files) != 0 ||
		v.Digest != "" || v.Quant != "q4_k_m" || v.Context != 32768 ||
		v.Engine != "olares-router" {
		t.Fatalf("the declared draft's shape is not the file-less one: %+v", v)
	}
	if v.SuggestedTier == "" || v.SuggestedPrice.InPer1k == 0 {
		t.Fatalf("a declared draft still derives policy: %+v", v)
	}
	if len(v.Conflicts) != 0 {
		t.Fatalf("an empty catalog conflicts with nothing: %+v", v)
	}

	status, body = s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-32b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	var result approveResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("approve body: %v", err)
	}
	if !result.Approved || result.AlreadyBlessed ||
		result.EntryID != "qwen3-32b-q4" {
		t.Fatalf("the declared approve did not bless: %+v", result)
	}
	d, err := catalog.Load(s.catPath)
	if err != nil {
		t.Fatalf("reload file: %v", err)
	}
	found := false
	for i := range d.Models {
		if d.Models[i].ID != "qwen3-32b-q4" {
			continue
		}
		found = true
		if d.Models[i].Quant != "q4_k_m" ||
			d.Models[i].Context != 32768 ||
			len(d.Models[i].Artifacts) != 0 ||
			len(d.Models[i].Files) != 0 {
			t.Fatalf("the blessed entry is not file-less: %+v", d.Models[i])
		}
	}
	if !found {
		t.Fatalf("the declared entry is missing: %+v", d.Models)
	}

	// A declared draft of the same facts re-proposes nothing new:
	// the queue shows no conflict against the file-less entry it
	// matches, and the re-approve resolves the row as already
	// blessed, the lane's idempotent re-run.
	s.proposeDeclared("daemon", "qwen3-32b-q4", "q4_k_m", 32768)
	_, body = s.listProposals()
	views = nil
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("re-list body: %v: %s", err, body)
	}
	if len(views) != 1 || len(views[0].Conflicts) != 0 {
		t.Fatalf("the matching re-proposal shows conflicts: %+v", views)
	}
	status, body = s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "qwen3-32b-q4",
	})
	if status != http.StatusOK {
		t.Fatalf("re-approve: %d: %s", status, body)
	}
	result = approveResult{}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("re-approve body: %v", err)
	}
	if !result.AlreadyBlessed ||
		!strings.Contains(result.Note, "declared shape") {
		t.Fatalf("same facts did not read as already blessed: %+v", result)
	}
	if again, _ := s.led.PendingProposal(ctx,
		"daemon", "qwen3-32b-q4",
	); again != nil {
		t.Fatal("the queue row was not resolved")
	}

	// The deny still removes a declared row.
	s.proposeDeclared("daemon", "qwen3-14b-q4", "q4_k_m", 16384)
	status, body = s.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon", "model": "qwen3-14b-q4",
		"reason": "not on the box",
	})
	if status != http.StatusOK {
		t.Fatalf("deny: %d: %s", status, body)
	}
	if again, _ := s.led.PendingProposal(ctx,
		"daemon", "qwen3-14b-q4",
	); again != nil {
		t.Fatal("the denied declared row stayed in the queue")
	}
}

// TestDeclaredDraftCannotMatchArtifacts pins the byte floor's
// answer to the declared lane: an entry that blesses an artifact
// set is a bytes contract, and a draft that claims none can
// neither match it nor approve over it (#481, #147).
func TestDeclaredDraftCannotMatchArtifacts(t *testing.T) {
	s := newSurface(t)
	s.proposeDeclared("daemon", "glm-4.7-flash", "q3_k_xl", 131072)

	_, body := s.listProposals()
	var views []proposalView
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("list body: %v: %s", err, body)
	}
	if len(views) != 1 || len(views[0].Conflicts) != 1 ||
		!strings.Contains(views[0].Conflicts[0], "bytes contract") {
		t.Fatalf("the declared draft does not see its conflict: %+v", views)
	}

	status, body := s.post("/catalog/proposals/approve", map[string]any{
		"member": "daemon", "model": "glm-4.7-flash",
	})
	if status != http.StatusConflict ||
		!strings.Contains(string(body), "bytes contract") {
		t.Fatalf("approve over artifacts: %d: %s", status, body)
	}
}

// TestDeclaredFactsDifferConflict pins both compares the queue
// runs on declared facts: against the catalog's file-less entry
// and against another member's declared draft of the same id.
func TestDeclaredFactsDifferConflict(t *testing.T) {
	s := newSurface(t)
	s.proposeDeclared("daemon", "qwen3-32b-q4", "q4_k_m", 32768)
	s.proposeDeclared("other", "qwen3-32b-q4", "q8_0", 32768)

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

// TestQueueShowsMixedLaneCollision pins the queue's answer to a
// declared draft and a measured draft of one id (#481): one
// claims bytes and the other claims none, and each view says so
// — the digest compare alone cannot, with one side carrying no
// digest.
func TestQueueShowsMixedLaneCollision(t *testing.T) {
	s := newSurface(t)
	s.proposeDeclared("daemon", "qwen3-32b-q4", "q4_k_m", 32768)
	s.propose("other", "qwen3-32b-q4", 'c', 32768, 1000)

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
			!strings.Contains(views[i].Conflicts[0], "cannot both bless") {
			t.Fatalf("draft %s does not see the lane collision: %+v",
				views[i].Member, views[i])
		}
	}
}
