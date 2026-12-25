package main

// The fleet view's hall half (#319): the handler over the registry
// snapshot (ungated here, the gate through its own test), the method
// refusal, the honest empty fleet, and the member gate on the
// production mount path.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/protocol"
)

// fleetSeed is a three-node fleet for the handler tests: node-1 is
// alice's, active, serving two models; node-2 is bob's, paused,
// serving one; node-3 is offline and unbound, serving nothing.
func fleetSeed() []hub.Node {
	seen := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	return []hub.Node{
		{
			ID: "node-1", Connected: true,
			State: protocol.NodeStateActive, LastSeen: seen,
			Capacity: &protocol.Capacity{Models: []protocol.ModelSlot{
				{ID: "mock-8b-q4", SlotsFree: 3},
				{ID: "other-model", SlotsFree: 3},
			}},
		},
		{
			ID: "node-2", Connected: true,
			State: protocol.NodeStatePaused, LastSeen: seen,
			Capacity: &protocol.Capacity{Models: []protocol.ModelSlot{
				{ID: "mock-8b-q4", SlotsFree: 0},
			}},
		},
		{
			ID: "node-3", Connected: false, State: hub.StateOffline,
		},
	}
}

// fleetBound binds node-1 to alice and node-2 to bob; node-3 is
// unbound and reads as "".
func fleetBound(nodeID string) string {
	switch nodeID {
	case "node-1":
		return "alice"
	case "node-2":
		return "bob"
	}
	return ""
}

// fleetCatalog is the Book of Rates the spine reads: two models, the
// second with no serving node.
func fleetCatalog() []string {
	return []string{"mock-8b-q4", "lonely-model"}
}

// TestFleetHandlerShape pins the snapshot's shape: every node with
// its member, state, and models, and the catalog spine whole.
func TestFleetHandlerShape(t *testing.T) {
	h := fleetHandler(
		func() []hub.Node { return fleetSeed() },
		fleetBound,
		fleetCatalog,
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fleet", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /fleet = %d, want 200", rec.Code)
	}
	var got struct {
		Nodes []struct {
			ID        string `json:"id"`
			Member    string `json:"member"`
			Connected bool   `json:"connected"`
			State     string `json:"state"`
			Models    []struct {
				ID        string `json:"id"`
				SlotsFree int    `json:"slots_free"`
			} `json:"models"`
		} `json:"nodes"`
		Catalog []string `json:"catalog"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v — %q", err, rec.Body.String())
	}
	if len(got.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3", len(got.Nodes))
	}
	n1 := got.Nodes[0]
	if n1.ID != "node-1" || n1.Member != "alice" || !n1.Connected ||
		n1.State != protocol.NodeStateActive {
		t.Fatalf("node-1 = %+v", n1)
	}
	if len(n1.Models) != 2 || n1.Models[0].ID != "mock-8b-q4" ||
		n1.Models[0].SlotsFree != 3 {
		t.Fatalf("node-1 models = %+v", n1.Models)
	}
	n3 := got.Nodes[2]
	if n3.Member != "" || n3.Connected ||
		n3.State != hub.StateOffline || len(n3.Models) != 0 {
		t.Fatalf("node-3 = %+v", n3)
	}
	if len(got.Catalog) != 2 || got.Catalog[1] != "lonely-model" {
		t.Fatalf("catalog = %+v", got.Catalog)
	}
}

// TestFleetHandlerMethod pins the refusal: anything but GET is a 405.
func TestFleetHandlerMethod(t *testing.T) {
	h := fleetHandler(
		func() []hub.Node { return nil },
		func(string) string { return "" },
		func() []string { return nil },
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /fleet = %d, want 405", rec.Code)
	}
}

// TestFleetHandlerEmpty pins the honest empty: no nodes and no
// catalog read as empty lists, not nulls.
func TestFleetHandlerEmpty(t *testing.T) {
	h := fleetHandler(
		func() []hub.Node { return nil },
		func(string) string { return "" },
		func() []string { return nil },
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fleet", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `"nodes":[]`) ||
		!strings.Contains(body, `"catalog":[]`) {
		t.Fatalf("empty fleet = %q, want empty lists", body)
	}
}

// TestFleetRouteIsMembersOnly pins the gate on the production mount
// path: no token or a bad token is a 401, and any member's token
// opens the guild-wide fleet.
func TestFleetRouteIsMembersOnly(t *testing.T) {
	if memberGateOf(nil) != nil {
		t.Error("memberGateOf(nil) is a gate, want nil (dev posture)")
	}
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember("ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(memberTokens, toks, led, "", -100, nil, 0,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	h := hub.New(hub.Config{})
	defer h.Close()

	mux := http.NewServeMux()
	mountFleetRoute(mux, h, msurf, credstore.NewNodeTokens(led), nil)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	adaToken := mustMemberToken(t, memberTokens, "ada")
	sc, _ := memberDo(t, srv, "", "GET", "/fleet", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("no-token GET /fleet = %d, want 401", sc)
	}
	sc, _ = memberDo(t, srv, "not-a-token", "GET", "/fleet", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("bad-token GET /fleet = %d, want 401", sc)
	}
	sc, body := memberDo(t, srv, adaToken, "GET", "/fleet", "")
	if sc != http.StatusOK {
		t.Fatalf("member GET /fleet = %d %s, want 200", sc, body)
	}
	var got struct {
		Nodes []json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode gated body: %v — %q", err, body)
	}
	if len(got.Nodes) != 0 {
		t.Fatalf("empty hub fleet = %d nodes, want 0", len(got.Nodes))
	}
}
