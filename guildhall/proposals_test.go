package main

// The proposal surface's loop (#119): draft → queue → approve →
// re-sign → republish. The bless path is pinned end to end against
// a real catalog service, a real ledger, and a real key; the
// collision, the deny, and the intake are pinned beside it.

import (
	"bytes"
	"encoding/json"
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
	"github.com/mcdonc/inferguild/protocol"
)

// hexOf is a well-formed sha256 field value, one letter repeated.
func hexOf(c byte) string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = c
	}
	return string(b)
}

// surface is the test's wired hall: the queue, its routes, the
// ledger, the catalog service over the founder's file, and the key
// paths the fixtures wrote.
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

// newSurface boots the fixtures: a catalog file with one
// files-carrying entry (mock-8b-q4) and one artifact-set entry
// (glm-4.7-flash, for the collision tests), a signing key, a
// ledger, and the queue mounted behind httptest.
func newSurface(t *testing.T) *surface {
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
	led, err := ledger.Open(filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	if err := led.EnsureMember("daemon"); err != nil {
		t.Fatalf("ensure member: %v", err)
	}
	catSvc, err := catalog.Open(catalog.Config{
		Path: catPath, KeyPath: keyPath,
	})
	if err != nil {
		t.Fatalf("catalog service: %v", err)
	}
	q := proposalQueueOf(led, catPath, nil, discardLogger())
	if q == nil {
		t.Fatal("the queue did not wire")
	}
	nodes := identity.NewMap(map[string]string{
		"n_bound":  "ntok_bound",
		"n_daemon": "ntok_daemon",
	})
	if err := nodes.Bind("n_daemon", "daemon"); err != nil {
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

// propose queues a draft the way the intake does, so the surface
// tests stay focused on the decisions.
func (s *surface) propose(
	member, model, container string,
	c byte, ctx, size int,
) {
	s.t.Helper()
	if err := s.led.EnsureMember(member); err != nil {
		s.t.Fatalf("ensure %s: %v", member, err)
	}
	p := &protocol.ModelPropose{
		Model:     model,
		Container: container,
		Quant:     "q4_k_m",
		Context:   ctx,
		Engine:    "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: model + ".gguf", SHA256: hexOf(c), Bytes: int64(size),
		}},
	}
	if _, err := s.led.ProposeModel(
		member, "n_"+member, p, time.Now(),
	); err != nil {
		s.t.Fatalf("propose %s: %v", model, err)
	}
}

// get calls the queue's list.
func (s *surface) get(path string) (int, []byte) {
	s.t.Helper()
	resp, err := http.Get(s.srv.URL + path)
	if err != nil {
		s.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// post calls one of the decision routes with a JSON body.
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

// discardLogger is the queue's quiet log for tests.
func discardLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// TestApproveLoop pins the whole blessing: the queued draft's list
// view carries every technical field; the approve call with no
// policy flags takes the derived defaults; the founder's file
// gains the entry at a new version; the service reloads, re-signs,
// and the daemon-side signature check passes against the published
// snapshot; and the blessed digest is the proposal's own — the
// self-fulfilling half.
func TestApproveLoop(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-14b-q4", "gguf", 'c', 32768, 1000)

	status, body := s.get("/catalog/proposals")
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

	// The founder's file gained the entry at version 2, artifacts
	// only, at the derived policy.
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

	// The hall re-signs: the service's snapshot verifies under the
	// pinned key, and the digest is the proposal's own — the node
	// re-hashes to the same bytes and serves.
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

// TestApproveExplicitPolicy pins the founder's two fields: a given
// tier and price land in the entry verbatim.
func TestApproveExplicitPolicy(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-14b-q4", "gguf", 'c', 32768, 1000)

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

// TestApproveAlreadyBlessed pins the same-bytes fast path: a
// proposal whose digest the catalog already carries resolves the
// queue row without touching the file.
func TestApproveAlreadyBlessed(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "glm-4.7-flash", "gguf", 'b', 131072, 200)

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
	if again, _ := s.led.PendingProposal(
		"daemon", "glm-4.7-flash",
	); again != nil {
		t.Fatal("the queue row was not resolved")
	}
}

// TestCollisionRefuses pins the §11 conflict rule: a proposal
// against a cataloged id with different bytes refuses the approval
// with the divergence named, and --as is the resolution.
func TestCollisionRefuses(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "glm-4.7-flash", "gguf", 'f', 131072, 1000)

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

	// The namespaced resolution blesses under the fresh id.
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

// TestQueueShowsCollision pins the founder-visible half: two
// drafts of one id with divergent digests name each other in the
// list view, and a draft against a cataloged id names the catalog.
func TestQueueShowsCollision(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "glm-4.7-flash", "gguf", 'f', 131072, 1000)
	s.propose("other", "glm-4.7-flash", "gguf", '7', 131072, 1000)

	_, body := s.get("/catalog/proposals")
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

// TestDenyPins pins the honest no: no reason is a 400, a reason
// decides the row and records the event, and a deny is never a
// catalog edit.
func TestDenyPins(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "mistral-7b-q4", "gguf", 'd', 32768, 1000)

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
	if _, pending := s.led.PendingProposal(
		"daemon", "mistral-7b-q4",
	); pending != nil {
		t.Fatal("the denied draft is still in the queue")
	}
	events, err := s.led.Events("daemon")
	if err != nil || len(events) != 1 {
		t.Fatalf("events: %v %+v", err, events)
	}
	if events[0].Kind != ledger.EventModelDenied {
		t.Fatalf("event kind = %q, want model_denied", events[0].Kind)
	}
	// The catalog file is untouched by a deny.
	doc, err := catalog.Load(s.catPath)
	if err != nil || doc.Version != 1 || len(doc.Models) != 2 {
		t.Fatalf("a deny edited the catalog: %v %d %d",
			err, doc.Version, len(doc.Models))
	}
}

// TestIntakeAttributes pins the intake: a bound node's draft lands
// in the queue under its member; an unbound node's draft is
// refused — nothing to attribute, nothing to queue.
func TestIntakeAttributes(t *testing.T) {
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
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pending, _ := s.led.PendingProposals()
			if len(pending) == want {
				return pending
			}
			time.Sleep(5 * time.Millisecond)
		}
		pending, _ := s.led.PendingProposals()
		return pending
	}

	s.intake("n_ghost", p)
	time.Sleep(100 * time.Millisecond)
	pending, _ := s.led.PendingProposals()
	if len(pending) != 0 {
		t.Fatalf("an unbound draft queued under %q", pending[0].Member)
	}
	s.intake("n_daemon", p)
	pending = waitFor(1)
	if len(pending) != 1 || pending[0].Member != "daemon" {
		t.Fatalf("the bound draft is wrong: %+v", pending)
	}
}

// giB is a test's GiB in bytes.
func giB(n int64) int64 { return n << 30 }

// fileOf is one shard line with a well-formed hash.
func fileOf(name string, bytes int64) protocol.ModelFile {
	return protocol.ModelFile{Name: name, SHA256: hexOf('e'), Bytes: bytes}
}

// TestSuggestTierPrice pins the derived defaults: the tier is the
// smallest class whose VRAM band holds the files' byte total plus
// the context window's cache allowance; the price is the tier
// table's column, doubled for the high-precision quants.
func TestSuggestTierPrice(t *testing.T) {
	// DESIGN's anchor: a 14B-q4 draft, ~9 GiB of weights at a 32k
	// window, lands in t3's 16–24 GB band — the cache allowance is
	// what puts it there (the weights alone stay inside t2), so this
	// case pins the allowance's factor.
	weights := giB(9)
	tier, price := SuggestTierPrice("q4_k_m", 32768,
		[]protocol.ModelFile{fileOf("m-14b.gguf", weights)})
	if tier != "t3" || price.InPer1k != 3 || price.OutPer1k != 6 {
		t.Fatalf("14B-q4 at 32k suggests %s %+v, want t3 3:6", tier, price)
	}

	// The same weights at an 8k window still fit t2: the window
	// drives the allowance, and the allowance moves the band.
	if a, _ := SuggestTierPrice("q4_k_m", 8192,
		[]protocol.ModelFile{fileOf("m-14b.gguf", weights)}); a != "t2" {
		t.Fatalf("14B-q4 at 8k tier = %s, want t2", a)
	}

	// A multi-file safetensors draft sums its shards: a 32B-q4
	// across three shards is ~18 GiB of weights and lands in t4 —
	// not in the class one shard would pick.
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

	// High-precision quants climb one class on the same bytes, as
	// today, and the price doubles with the climb.
	for _, q := range []string{"q8_0", "fp16"} {
		tier, price = SuggestTierPrice(q, 8192,
			[]protocol.ModelFile{fileOf("m-7b.safetensors", giB(4))})
		if tier != "t2" || price.InPer1k != 2 || price.OutPer1k != 4 {
			t.Fatalf("%s at 8k suggests %s %+v, want t2 2:4", q, tier, price)
		}
	}

	// The table's generous top: a 64-GiB need is t5's own, and a
	// high-precision label past the ceiling keeps the tier but
	// still doubles the price (today's cap, kept).
	big := []protocol.ModelFile{fileOf("m-120b.gguf", giB(64))}
	tier, price = SuggestTierPrice("q4_k_m", 131072, big)
	if tier != "t5" || price.InPer1k != 6 || price.OutPer1k != 12 {
		t.Fatalf("120B-q4 suggests %s %+v, want t5 6:12", tier, price)
	}
	tier, price = SuggestTierPrice("q8_0", 131072, big)
	if tier != "t5" || price.InPer1k != 12 || price.OutPer1k != 24 {
		t.Fatalf("120B-q8 suggests %s %+v, want t5 12:24", tier, price)
	}

	// The clamp: the wire's claims carry no ceiling of their own,
	// and the arithmetic wraps past int64 — a wrapped need would
	// steer the suggestion to the cheapest class, the exact cheat
	// the catalog exists to catch. An absurd claim saturates to the
	// table's generous top instead.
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

// TestProposalRoutesFounderGated pins #191's move: the queue verbs
// answer the founder gate when a key store stands — no key is the
// member surface's 401, a plain member's key is the fixed 403, and
// the founder's key reads the queue. The gate is the only change;
// the handlers themselves are pinned above, mounted ungated as the
// dev loop still mounts them.
func TestProposalRoutesFounderGated(t *testing.T) {
	s := newSurface(t)
	dir := t.TempDir()
	memberTokens, err := membertoken.CreateFile(
		filepath.Join(dir, "member-tokens.json"),
	)
	if err != nil {
		t.Fatalf("membertoken.CreateFile: %v", err)
	}
	if err := s.led.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember(ada): %v", err)
	}
	adaToken, err := memberTokens.Issue("ada")
	if err != nil {
		t.Fatalf("Issue(ada): %v", err)
	}
	founderKey, err := memberTokens.Issue("founder")
	if err != nil {
		t.Fatalf("Issue(founder): %v", err)
	}
	msurf := memberWiringOf(memberTokens, nil, s.led, nil, "founder", -100,
		nil, discardLogger())
	mux := http.NewServeMux()
	mountProposalRoutes(mux, s.q, founderGateOf(msurf))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// No key: the member surface's own 401.
	sc, _, err := proposalGateGet(srv, "")
	if err != nil || sc != http.StatusUnauthorized {
		t.Fatalf("keyless read: %d, %v, want 401", sc, err)
	}
	// A plain member's key: the fixed 403.
	sc, _, err = proposalGateGet(srv, adaToken)
	if err != nil || sc != http.StatusForbidden {
		t.Fatalf("plain-member read: %d, %v, want 403", sc, err)
	}
	// The founder's key reads the queue.
	sc, body, err := proposalGateGet(srv, founderKey)
	if err != nil || sc != http.StatusOK {
		t.Fatalf("founder read: %d, %v, want 200", sc, err)
	}
	if !strings.HasPrefix(body, "[") {
		t.Fatalf("founder read lost the queue: %s", body)
	}
}

// proposalGateGet reads the queue once with an optional bearer.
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
