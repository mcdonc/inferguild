package main

import (
	"context"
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

func fleetBound(_ context.Context, nodeID string) string {
	switch nodeID {
	case "node-1":
		return "alice"
	case "node-2":
		return "bob"
	}
	return ""
}

func fleetCatalog() []string {
	return []string{"mock-8b-q4", "lonely-model"}
}

func TestFleetHandlerShape(t *testing.T) {
	h := fleetHandler(
		fleetSeed,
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

func TestFleetHandlerMethod(t *testing.T) {
	h := fleetHandler(
		func() []hub.Node { return nil },
		func(context.Context, string) string { return "" },
		func() []string { return nil },
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/fleet", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /fleet = %d, want 405", rec.Code)
	}
}

func TestFleetHandlerEmpty(t *testing.T) {
	h := fleetHandler(
		func() []hub.Node { return nil },
		func(context.Context, string) string { return "" },
		func() []string { return nil },
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fleet", nil))
	body := rec.Body.String()
	if !strings.Contains(body, `"nodes": []`) ||
		!strings.Contains(body, `"catalog": []`) {
		t.Fatalf("empty fleet = %q, want empty lists", body)
	}
}

func TestFleetRouteIsMembersOnly(t *testing.T) {
	ctx := context.Background()
	if memberGateOf(nil) != nil {
		t.Error("memberGateOf(nil) is a gate, want nil (dev posture)")
	}
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer led.Close()
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(memberTokens, toks, led, "", -100, nil, 0, nil,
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
