package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// The proposal surface's fault arms (#443): the intake's refusals,
// the queue routes' guards, and the tier suggestion's clamps.

// blockingStore holds every lookup until its gate opens.
type blockingStore struct {
	gate chan struct{}
}

func (b *blockingStore) Lookup(context.Context, string) (
	string, string, bool, error,
) {
	<-b.gate
	return "", "", false, nil
}

func (b *blockingStore) Mint(context.Context, string, string) error {
	return nil
}

func (b *blockingStore) Revoke(context.Context, string) error { return nil }

func (b *blockingStore) Bind(context.Context, string, string) error {
	return nil
}

func (b *blockingStore) Matches(
	context.Context, string, string,
) (string, bool, error) {
	return "", false, nil
}

func (b *blockingStore) RevokeMember(
	context.Context, string,
) (int, error) {
	return 0, nil
}

func (b *blockingStore) List(context.Context) (
	[]identity.Binding, error,
) {
	return nil, nil
}

func TestProposalIntakeDropsWhenBackedUp(t *testing.T) {
	s := newSurface(t)
	// The worker blocks on the first lookup: the arrivals fill, and
	// the next draft is dropped, loudly.
	block := &blockingStore{gate: make(chan struct{})}
	intake := proposalIntakeOf(block, s.led, discardLogger(), nil)
	p := &protocol.ModelPropose{
		Model: "m-x", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
		Params: 7000000000, VRAMTotalMB: 8192,
	}
	for i := 0; i < intakeBuffer+4; i++ {
		intake("n_blocked", p)
	}
	close(block.gate)
}

func TestProposalIntakeRefusesAtEachStore(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	nodes := identity.NewMap(map[string]string{
		"n_daemon": "ntok_daemon",
	})
	if err := nodes.Bind(ctx, "n_daemon", "daemon"); err != nil {
		t.Fatal(err)
	}
	p := &protocol.ModelPropose{
		Model: "m-y", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
	}

	// A canceled context fails the node lookup.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	intakeOne(cctx, nodes, s.led, discardLogger(), nil,
		"n_daemon", p)

	// The member ensure fails: a trigger refuses the insert.
	if _, err := s.led.DB().Exec(
		`CREATE TRIGGER no_p_member BEFORE INSERT ON members
		WHEN NEW.name = 'daemon'
		BEGIN SELECT RAISE(ABORT, 'fault: no member'); END`,
	); err != nil {
		t.Fatal(err)
	}
	intakeOne(ctx, nodes, s.led, discardLogger(), nil,
		"n_daemon", p)
	if _, err := s.led.DB().Exec(`DROP TRIGGER no_p_member`); err != nil {
		t.Fatal(err)
	}

	// The queue write fails: a trigger refuses the insert.
	if _, err := s.led.DB().Exec(
		`CREATE TRIGGER no_p_row BEFORE INSERT ON model_proposals
		BEGIN SELECT RAISE(ABORT, 'fault: no proposal'); END`,
	); err != nil {
		t.Fatal(err)
	}
	intakeOne(ctx, nodes, s.led, discardLogger(), nil,
		"n_daemon", p)
	if _, err := s.led.DB().Exec(`DROP TRIGGER no_p_row`); err != nil {
		t.Fatal(err)
	}
}

func TestProposalRoutesGuardTheirMethods(t *testing.T) {
	s := newSurface(t)
	for _, tc := range []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{"list POST", http.MethodPost, "/catalog/proposals", 405},
		{"approve GET", http.MethodGet, "/catalog/proposals/approve", 405},
		{"deny GET", http.MethodGet, "/catalog/proposals/deny", 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(
				tc.method, s.srv.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestProposalApproveBodyRefusals(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-a1", "q4_0", 8192, 7000000000, 0)
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"not json", "not json", 400},
		{"missing member", `{"model": "m-a1"}`, 400},
		{"missing model", `{"member": "daemon"}`, 400},
		{"bad tier", `{"member": "daemon", "model": "m-a1",
			"tier": "t9"}`, 400},
		{"negative price in", `{"member": "daemon", "model": "m-a1",
			"price_in": -1}`, 400},
		{"negative price out", `{"member": "daemon", "model": "m-a1",
			"price_out": -1}`, 400},
		{"unknown member", `{"member": "ghost", "model": "m-a1"}`, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost,
				s.srv.URL+"/catalog/proposals/approve",
				bytes.NewReader([]byte(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestProposalDenyBodyRefusals(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-d1", "q4_0", 8192, 0, 0)
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"not json", "not json", 400},
		{"missing member", `{"model": "m-d1"}`, 400},
		{"missing model", `{"member": "daemon"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost,
				s.srv.URL+"/catalog/proposals/deny",
				bytes.NewReader([]byte(tc.body)))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

func TestProposalReadsSurviveFaults(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-f1", "q4_0", 8192, 0, 0)
	// The queue read fails.
	if _, err := s.led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE model_proposals",
	); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.listProposals(); code != 500 {
		t.Fatalf("list status %d, want 500", code)
	}
	if code, _ := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "m-f1"}); code != 500 {
		t.Fatalf("approve status %d, want 500", code)
	}
	if code, _ := s.post("/catalog/proposals/deny",
		map[string]any{"member": "daemon", "model": "m-f1",
			"reason": "the store would not answer"}); code != 500 {
		t.Fatalf("deny status %d, want 500", code)
	}
}

func TestProposalListSurvivesACorruptCatalog(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-f2", "q4_0", 8192, 0, 0)
	if err := os.WriteFile(s.catPath, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(s.srv.URL + "/catalog/proposals")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("list status %d, want 500", resp.StatusCode)
	}
	// The approve merge reads the same file: the corruption refuses
	// the blessing too.
	code, body := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "m-f2"})
	if code != 500 {
		t.Fatalf("approve status %d, want 500 (%s)", code, body)
	}
}

// TestMergeRefusesAnUnvalidatedTier pins the merge's last guard:
// the file is never written unvalidated. The HTTP surface cannot
// reach the arm — the resolve gate admits only table classes — so
// the test calls the merge directly with a tier the table does
// not hold.
func TestMergeRefusesAnUnvalidatedTier(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-v1", "q4_0", 8192, 0, 0)
	p, err := s.led.PendingProposal(context.Background(), "daemon", "m-v1")
	if err != nil || p == nil {
		t.Fatalf("pending: %v, %v", p, err)
	}
	rr := httptest.NewRecorder()
	if _, ok := s.q.merge(rr, p, "m-v1", "t9", protocol.Price{}); ok {
		t.Fatal("a tier off the table merged")
	}
	if rr.Code != http.StatusInternalServerError ||
		!strings.Contains(rr.Body.String(), "does not validate") {
		t.Fatalf("merge status %d: %s", rr.Code, rr.Body)
	}
}

func TestProposalApproveSurvivesAFaultedWrite(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-w1", "q4_0", 8192, 0, 0)
	// The catalog file's directory refuses the atomic write.
	dir := filepath.Dir(s.catPath)
	old, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, old.Mode().Perm()) })
	if code, _ := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "m-w1"}); code != 500 {
		t.Fatalf("approve status %d, want 500", code)
	}
}

// TestProposalApproveConflictNamesTheFacts pins the merge's
// refusal (#540): the cataloged entry's declared facts arbitrate,
// and a draft stating different ones is refused with the
// deny-or-namespace remedies named.
func TestProposalApproveConflictNamesTheFacts(t *testing.T) {
	s := newSurface(t)
	// A standing catalog entry with declared facts the draft will
	// not match.
	entry := protocol.ModelEntry{
		ID: "m-raw", Quant: "q4_0", Context: 8192,
		Price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
		TierMin: "t1",
	}
	doc, err := catalog.Load(s.catPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc.Models = append(doc.Models, entry)
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.catPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	s.propose("daemon", "m-raw", "q8_0", 8192, 0, 0)
	code, body := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "m-raw"})
	if code != 409 {
		t.Fatalf("status %d, want 409", code)
	}
	if !bytes.Contains(body, []byte("declared facts differ")) {
		t.Fatalf("reply %s", body)
	}
}

func TestSuggestTierPriceClampsAbsurdClaims(t *testing.T) {
	// A negative parameter count reads as unstated: the stated VRAM
	// would carry the weights, and absent both, the allowance alone.
	if a, _ := SuggestTierPrice("q4_0", 8192, -5, 0); a != "t1" {
		t.Fatalf("a negative param count tier = %s, want t1", a)
	}
	// The high-precision bump rides each band: an 8 GiB box lifts
	// t2 to t3, a 12 GiB box plus a 32k window lifts t3 to t4, and
	// the top stays put.
	got, _ := SuggestTierPrice("q8_0", 8192, 0, 8192)
	if got != "t3" {
		t.Fatalf("tier %s, want t3", got)
	}
	got, _ = SuggestTierPrice("fp16", 32768, 0, 12288)
	if got != "t4" {
		t.Fatalf("tier %s, want t4", got)
	}
	// A claim past the table's top stays at t5, bump and all —
	// and the price doubles with it.
	tier, price := SuggestTierPrice("q8_0", 32768, 1<<40, 0)
	if tier != "t5" || price.InPer1k != 12 || price.OutPer1k != 24 {
		t.Fatalf("tier %s price %+v, want t5 12:24", tier, price)
	}
}

func TestProposalDenySurvivesAFaultedDecide(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-d2", "q4_0", 8192, 0, 0)
	// The decision write fails: a trigger refuses the update.
	if _, err := s.led.DB().Exec(
		`CREATE TRIGGER no_decide BEFORE UPDATE ON model_proposals
		BEGIN SELECT RAISE(ABORT, 'fault: no decide'); END`,
	); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.post("/catalog/proposals/deny",
		map[string]any{"member": "daemon", "model": "m-d2",
			"reason": "the ledger would not take it"}); code != 500 {
		t.Fatalf("deny status %d, want 500", code)
	}
}

func TestProposalDenyHandlerGuardsItsOwnMethod(t *testing.T) {
	s := newSurface(t)
	// Mounted through the method-scoped patterns the mux answers
	// 405 itself; the handler's own guard still stands for any
	// caller that mounts it bare.
	req, err := http.NewRequest(http.MethodGet, "/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.q.denyHandler().ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code %d, want 405", rr.Code)
	}
}

func TestProposalIntakeSurvivesStoreFaults(t *testing.T) {
	ctx := context.Background()
	s := newSurface(t)
	nodes := identity.NewMap(map[string]string{
		"n_daemon": "ntok_daemon",
	})
	if err := nodes.Bind(ctx, "n_daemon", "daemon"); err != nil {
		t.Fatal(err)
	}
	p := &protocol.ModelPropose{
		Model: "m-z", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
	}
	// The queue write faults: a trigger refuses the insert.
	if _, err := s.led.DB().Exec(`CREATE TRIGGER no_q
		BEFORE INSERT ON model_proposals
		BEGIN SELECT RAISE(ABORT, 'fault: no proposal'); END`); err != nil {
		t.Fatal(err)
	}
	intakeOne(ctx, nodes, s.led, discardLogger(), nil, "n_daemon", p)
	// The node store's read faults: the ledger-backed store's
	// table is gone.
	ledNodes := credstore.NewNodeTokens(s.led)
	if err := ledNodes.Mint(ctx, "n_daemon", "tok_daemon"); err != nil {
		t.Fatal(err)
	}
	if err := ledNodes.Bind(ctx, "n_daemon", "daemon"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE node_tokens"); err != nil {
		t.Fatal(err)
	}
	intakeOne(ctx, ledNodes, s.led, discardLogger(), nil, "n_daemon", p)
}

func TestProposalHandlersGuardTheirOwnMethods(t *testing.T) {
	s := newSurface(t)
	for _, h := range []struct {
		name   string
		method string
		fn     func() http.Handler
	}{
		{"list", http.MethodPost, s.q.listHandler},
		{"approve", http.MethodGet, s.q.approveHandler},
	} {
		req, _ := http.NewRequest(h.method, "/x", nil)
		rr := httptest.NewRecorder()
		h.fn().ServeHTTP(rr, req)
		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: %d %s", h.name, rr.Code, rr.Body)
		}
	}
}
