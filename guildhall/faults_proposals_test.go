package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
		Model: "m-x", Container: "gguf", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "m-x.gguf", SHA256: strings.Repeat("ab", 32), Bytes: 1,
		}},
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
		Model: "m-y", Container: "gguf", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "m-y.gguf", SHA256: strings.Repeat("cd", 32), Bytes: 1,
		}},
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
	s.propose("daemon", "m-a1", 'a', 8192, 200)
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
	s.propose("daemon", "m-d1", 'd', 8192, 200)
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
	s.propose("daemon", "m-f1", 'f', 8192, 200)
	// The queue read fails.
	if _, err := s.led.DB().Exec(
		"PRAGMA foreign_keys=OFF; DROP TABLE model_proposals",
	); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.get("/catalog/proposals"); code != 500 {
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
	s.propose("daemon", "m-f2", 'e', 8192, 200)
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

func TestProposalApproveRefusesNonHexDrafts(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-w1", 'w', 8192, 200)
	// A draft whose sha256 is not hex fails the merged catalog's
	// validation: the file is never written unvalidated.
	if code, _ := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "m-w1"}); code != 500 {
		t.Fatalf("approve status %d, want 500", code)
	}
}

func TestProposalApproveSurvivesAFaultedWrite(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-w1", 'a', 8192, 200)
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

func TestProposalApproveConflictNamesTheContainer(t *testing.T) {
	s := newSurface(t)
	// A standing catalog entry with no gguf artifact set: the
	// conflict reply names the missing container.
	entry := protocol.ModelEntry{
		ID: "m-raw", Quant: "q4_0", Context: 8192,
		Price:        protocol.Price{InPer1k: 1, OutPer1k: 2},
		TierMin:      "t1",
		AssuranceMin: protocol.AssuranceHashVerified,
		Files: []protocol.ModelFile{{
			Name: "m-raw.gguf", SHA256: strings.Repeat("ef", 32),
			Bytes: 1, URL: "https://weights/m-raw.gguf",
		}},
	}
	doc, err := catalog.Load(s.catPath)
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
	s.propose("daemon", "m-raw", 'r', 8192, 200)
	code, body := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "m-raw"})
	if code != 409 {
		t.Fatalf("status %d, want 409", code)
	}
	if !bytes.Contains(body, []byte("no gguf artifact set")) {
		t.Fatalf("reply %s", body)
	}
}

func TestSuggestTierPriceClampsAbsurdClaims(t *testing.T) {
	// A negative shard counts as zero; a petabyte of shards and a
	// 2^45-token window saturate at the table's top.
	files := []protocol.ModelFile{
		{Name: "a", Bytes: -1},
		{Name: "b", Bytes: int64(1) << 41},
		{Name: "c", Bytes: int64(1) << 41},
	}
	tier, price := SuggestTierPrice("q4_0", int(1)<<23, files)
	if tier == "" || price.InPer1k < 0 {
		t.Fatalf("tier %s price %+v", tier, price)
	}
	// The high-precision bump rides each band: a 12 GiB draft lifts
	// t2 to t3, a 22 GiB draft t3 to t4, and the top stays put.
	files = []protocol.ModelFile{{Name: "a", Bytes: 10 << 30}}
	got, _ := SuggestTierPrice("q8_0", 8192, files)
	if got != "t3" {
		t.Fatalf("tier %s, want t3", got)
	}
	files = []protocol.ModelFile{{Name: "a", Bytes: 20 << 30}}
	got, _ = SuggestTierPrice("fp16", 8192, files)
	if got != "t4" {
		t.Fatalf("tier %s, want t4", got)
	}
	// A big claim lands at the top with no bump above it.
	files = []protocol.ModelFile{{Name: "a", Bytes: int64(1) << 41}}
	got, _ = SuggestTierPrice("q8_0", 8192, files)
	if got != "t5" {
		t.Fatalf("tier %s, want t5", got)
	}
	// A draft past the table's top stays at t5, bump and all.
	files = []protocol.ModelFile{{Name: "a", Bytes: 1}}
	got, _ = SuggestTierPrice("q8_0", 131072, files)
	if got != "t5" {
		t.Fatalf("tier %s, want t5", got)
	}
	// A petabyte of clamped shards caps the running total.
	files = make([]protocol.ModelFile, 1100)
	for i := range files {
		files[i] = protocol.ModelFile{
			Name: fmt.Sprintf("s%d", i), Bytes: int64(1) << 41,
		}
	}
	got, _ = SuggestTierPrice("q4_0", 8192, files)
	if got != "t5" {
		t.Fatalf("tier %s, want t5", got)
	}
}

func TestProposalDenySurvivesAFaultedDecide(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "m-d2", 'b', 8192, 200)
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
		Model: "m-z", Container: "gguf", Quant: "q4_0",
		Context: 8192, Engine: "llama.cpp",
		Files: []protocol.ModelFile{{
			Name: "m-z.gguf", SHA256: strings.Repeat("ef", 32),
			Bytes: 1,
		}},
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
