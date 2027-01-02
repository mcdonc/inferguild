package main

// The read-side old-shape decode tests (#590): the fleet, the
// leaderboard, the catalog read, the invitation attestation in
// every state it carries, the invite confirm's JSON face, and the
// redeem mint. Same pattern as memberapi_legacy_test.go — frozen
// structs are hand-written copies of the reply shapes, served
// replies decode into them, and every field is asserted present
// and correctly valued.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/reliability"
	"github.com/mcdonc/inferguild/protocol"
)

// ----------------------------------------------------------------
// the frozen shapes

// oldFleet is GET /fleet's whole answer.
type oldFleet struct {
	Nodes   []oldFleetNode `json:"nodes"`
	Catalog []string       `json:"catalog"`
}

type oldFleetNode struct {
	ID        string          `json:"id"`
	Member    string          `json:"member"`
	Connected bool            `json:"connected"`
	State     string          `json:"state"`
	LastSeen  time.Time       `json:"last_seen"`
	Models    []oldFleetModel `json:"models"`
}

type oldFleetModel struct {
	ID        string `json:"id"`
	SlotsFree int    `json:"slots_free"`
}

// oldLeaderboard is GET /leaderboard's whole answer.
type oldLeaderboard struct {
	WindowDays            int                 `json:"window_days"`
	ReliabilityWindowDays int                 `json:"reliability_window_days"`
	Ranked                []oldLeaderboardRow `json:"ranked"`
	NotShown              int                 `json:"not_shown"`
}

type oldLeaderboardRow struct {
	Member      string          `json:"member"`
	Released    int64           `json:"released"`
	Reliability *oldReliability `json:"reliability"`
}

type oldReliability struct {
	UptimeBP    *int  `json:"uptime_bp"`
	Completed   int64 `json:"completed"`
	Interrupted int64 `json:"interrupted"`
}

// oldCatalogView is GET /catalog's whole answer.
type oldCatalogView struct {
	CatalogVersion int            `json:"catalog_version"`
	Signature      string         `json:"signature"`
	Catalog        oldCatalogBody `json:"catalog"`
}

type oldCatalogBody struct {
	Models []oldCatalogEntry `json:"models"`
}

// oldCatalogEntry is one catalog model as the member surface
// carries it. The retired fields stay, empty — tier_min (#577),
// files, and artifacts (#536) — exactly like the signed catalog's
// own frozen struct in internal/verify. The nested value shapes
// ride the protocol types, the precedent verify's old struct set.
type oldCatalogEntry struct {
	ID              string                  `json:"id"`
	Quant           string                  `json:"quant"`
	Context         int                     `json:"context"`
	Price           oldPrice                `json:"price"`
	TierMin         string                  `json:"tier_min"`
	Files           []protocol.ModelFile    `json:"files"`
	Artifacts       []protocol.ArtifactSet  `json:"artifacts,omitempty"`
	Rates           *oldEntryRates          `json:"rates,omitempty"`
	Challenge       *protocol.ChallengeSpec `json:"challenge,omitempty"`
	MaxOutputTokens int                     `json:"max_output_tokens,omitempty"`
	Reasoning       bool                    `json:"reasoning,omitempty"`
	TokSCeiling     float64                 `json:"tok_s_ceiling,omitempty"`
}

// oldEntryRates is the per-rung pricing's wire shape. The pre-#541
// rates.hash is gone from the live wire; the frozen copy keeps only
// what the shipped surface carries.
type oldEntryRates struct {
	Challenge *oldPrice `json:"challenge,omitempty"`
}

// oldAttestation is one invitation row as the invitation surface
// carries it — the draft, the minted code, and the granted mint's
// fingerprint in one shape.
type oldAttestation struct {
	ID         int64  `json:"id"`
	Invitee    string `json:"invitee"`
	Email      string `json:"email"`
	Reason     string `json:"reason"`
	Sponsor    string `json:"sponsor"`
	Cosigner   string `json:"cosigner,omitempty"`
	Status     string `json:"status"`
	Code       string `json:"code,omitempty"`
	SignupURL  string `json:"signup_url,omitempty"`
	Expires    string `json:"expires,omitempty"`
	Granted    bool   `json:"granted"`
	TokenHash  string `json:"token_hash,omitempty"`
	DraftedAt  string `json:"drafted_at"`
	CosignedAt string `json:"cosigned_at,omitempty"`
	MintedAt   string `json:"minted_at,omitempty"`
}

// oldInviteView is GET /invite/{code}'s JSON answer.
type oldInviteView struct {
	Invitee  string `json:"invitee"`
	Email    string `json:"email"`
	Sponsor  string `json:"sponsor"`
	Cosigner string `json:"cosigner,omitempty"`
	Reason   string `json:"reason"`
	Expires  string `json:"expires"`
}

// oldRedeemReply is POST /invite/{code}/redeem's answer.
type oldRedeemReply struct {
	Member string `json:"member"`
	Token  string `json:"token"`
}

// ----------------------------------------------------------------
// the tests

func TestLegacyFleetReply(t *testing.T) {
	seen := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	sc, body := legacyServe(t,
		fleetHandler(fleetSeed, fleetBound, fleetCatalog),
		http.MethodGet, "/fleet")
	if sc != http.StatusOK {
		t.Fatalf("fleet: %d: %s", sc, body)
	}
	var fleet oldFleet
	legacyUnmarshal(t, "fleet", body, &fleet)
	legacyKeys(t, body, fleet)
	if len(fleet.Nodes) != 3 {
		t.Fatalf("fleet holds %d nodes, want 3", len(fleet.Nodes))
	}
	n1, n2, n3 := fleet.Nodes[0], fleet.Nodes[1], fleet.Nodes[2]
	if n1.ID != "node-1" || n1.Member != "alice" || !n1.Connected ||
		n1.State != protocol.NodeStateActive ||
		!n1.LastSeen.Equal(seen) {
		t.Fatalf("old fleet node 1: %+v", n1)
	}
	if len(n1.Models) != 2 || n1.Models[0].ID != "mock-8b-q4" ||
		n1.Models[0].SlotsFree != 3 || n1.Models[1].ID != "other-model" ||
		n1.Models[1].SlotsFree != 3 {
		t.Fatalf("old fleet node 1 models: %+v", n1.Models)
	}
	if n2.ID != "node-2" || n2.Member != "bob" || !n2.Connected ||
		n2.State != protocol.NodeStatePaused ||
		!n2.LastSeen.Equal(seen) || len(n2.Models) != 1 ||
		n2.Models[0].ID != "mock-8b-q4" ||
		n2.Models[0].SlotsFree != 0 {
		t.Fatalf("old fleet node 2: %+v (%+v)", n2, n2.Models)
	}
	// The offline node: no binding, no capacity, no last-seen. The
	// zero time still travels — the field is not omitempty.
	if n3.ID != "node-3" || n3.Member != "" || n3.Connected ||
		n3.State != hub.StateOffline || !n3.LastSeen.IsZero() ||
		len(n3.Models) != 0 {
		t.Fatalf("old fleet node 3: %+v", n3)
	}
	if len(fleet.Catalog) != 2 || fleet.Catalog[0] != "mock-8b-q4" ||
		fleet.Catalog[1] != "lonely-model" {
		t.Fatalf("old fleet catalog: %+v", fleet.Catalog)
	}
}

func TestLegacyLeaderboardReply(t *testing.T) {
	ctx := context.Background()
	led := mustLedger(t)
	for _, m := range []string{"alice", "bob", "carol", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "carol", Groats: 30, Kind: "sweep",
	}); err != nil {
		t.Fatalf("append sweep: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "bob", Credit: ledger.BoxMember, Groats: 12,
		Kind: "gift",
	}); err != nil {
		t.Fatalf("append gift: %v", err)
	}
	// Alice's node advertised in the window: the reliability side
	// column reads it. The others never advertised: the column is
	// null, not zero.
	idm := identity.NewMap(map[string]string{"n_a": "ntok_a"})
	if err := idm.Bind(ctx, "n_a", "alice"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := led.ReliabilitySave(ctx, reliability.Bucket{
		Node: "n_a", Start: time.Now().Add(-time.Hour),
		AdvertisedMs: 1000, OfferedMs: 800,
		Completed: 5, Interrupted: 2, Transitions: 1,
	}); err != nil {
		t.Fatalf("reliability save: %v", err)
	}

	sc, body := legacyServe(t, leaderboardHandler(led, idm),
		http.MethodGet, "/leaderboard")
	if sc != http.StatusOK {
		t.Fatalf("leaderboard: %d: %s", sc, body)
	}
	var board oldLeaderboard
	legacyUnmarshal(t, "leaderboard", body, &board)
	legacyKeys(t, body, board)
	if board.WindowDays != 90 || board.ReliabilityWindowDays != 30 ||
		board.NotShown != 0 {
		t.Fatalf("old board head: %+v", board)
	}
	if len(board.Ranked) != 4 {
		t.Fatalf("old board ranks %d rows, want 4: %+v",
			len(board.Ranked), board.Ranked)
	}
	a, b, c, d := board.Ranked[0], board.Ranked[1], board.Ranked[2],
		board.Ranked[3]
	if a.Member != "alice" || a.Released != 30 ||
		a.Reliability == nil || a.Reliability.UptimeBP == nil ||
		*a.Reliability.UptimeBP != 8000 ||
		a.Reliability.Completed != 5 ||
		a.Reliability.Interrupted != 2 {
		t.Fatalf("old board row alice: %+v", a)
	}
	if b.Member != "bob" || b.Released != 12 || b.Reliability != nil {
		t.Fatalf("old board row bob: %+v", b)
	}
	// The tie at zero releases breaks by name: carol before dev.
	if c.Member != "carol" || c.Released != 0 ||
		c.Reliability != nil {
		t.Fatalf("old board row carol: %+v", c)
	}
	if d.Member != "dev" || d.Released != 0 || d.Reliability != nil {
		t.Fatalf("old board row dev: %+v", d)
	}
}

func TestLegacyCatalogView(t *testing.T) {
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.json")
	keyPath := filepath.Join(dir, "key.pem")
	doc := catalog.Document{
		Version: 7,
		Models: []protocol.ModelEntry{
			{
				ID: "mock-8b-q4", Quant: "q4_0", Context: 8192,
				Price:           protocol.Price{InPer1k: 1, OutPer1k: 2},
				MaxOutputTokens: 4096, Reasoning: true,
				TokSCeiling: 55.5,
			},
			{
				ID: "glm-4.7-flash", Quant: "q3_k_xl", Context: 131072,
				Price: protocol.Price{InPer1k: 3, OutPer1k: 6},
				Rates: &protocol.EntryRates{
					Challenge: &protocol.Price{InPer1k: 9, OutPer1k: 18},
				},
				// The challenge spec never reaches the wire: Sign
				// publishes the references-stripped view (#92), so
				// GET /catalog carries no challenge. The frozen
				// entry keeps the field for the day the hall ships
				// it again — the walk pins it then.
			},
		},
	}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	if err := os.WriteFile(catPath, b, 0o644); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
	if _, err := catalog.GenerateKey(keyPath); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	cat, err := catalog.Open(catalog.Config{
		Path: catPath, KeyPath: keyPath,
	})
	if err != nil {
		t.Fatalf("catalog service: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /catalog", catalogHandler(cat))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL + "/catalog")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var view oldCatalogView
	legacyUnmarshal(t, "catalog view", body, &view)
	legacyKeys(t, body, view)
	if view.CatalogVersion != 7 || view.Signature == "" {
		t.Fatalf("old catalog view head: %+v", view)
	}
	if len(view.Catalog.Models) != 2 {
		t.Fatalf("old catalog holds %d models, want 2",
			len(view.Catalog.Models))
	}
	m0, m1 := view.Catalog.Models[0], view.Catalog.Models[1]
	// The retired fields travel empty: tier_min present and empty,
	// files present and null, artifacts absent.
	if m0.ID != "mock-8b-q4" || m0.Quant != "q4_0" ||
		m0.Context != 8192 || m0.Price.InPer1k != 1 ||
		m0.Price.OutPer1k != 2 || m0.TierMin != "" ||
		len(m0.Files) != 0 || m0.MaxOutputTokens != 4096 ||
		!m0.Reasoning || m0.TokSCeiling != 55.5 ||
		m0.Rates != nil || m0.Challenge != nil {
		t.Fatalf("old catalog entry 0: %+v", m0)
	}
	if m1.ID != "glm-4.7-flash" || m1.Quant != "q3_k_xl" ||
		m1.Context != 131072 || m1.Price.InPer1k != 3 ||
		m1.Price.OutPer1k != 6 || m1.Rates == nil ||
		m1.Rates.Challenge == nil ||
		m1.Rates.Challenge.InPer1k != 9 ||
		m1.Rates.Challenge.OutPer1k != 18 || m1.Challenge != nil {
		t.Fatalf("old catalog entry 1: %+v", m1)
	}
}

func TestLegacyAttestationShapes(t *testing.T) {
	ctx := context.Background()
	srv, led, keys := inviteHall(t, generous(), "founder",
		&fakeSender{}, "founder", "ada", "brin")

	// The draft: the attestation before any signature lands.
	sc, body := memberDo(t, srv, keys["ada"], "POST", "/invitations",
		`{"invitee":"cy","email":"cy@example.com",`+
			`"reason":"climbing partner"}`)
	if sc != http.StatusCreated {
		t.Fatalf("draft: %d %s", sc, body)
	}
	var draft oldAttestation
	legacyUnmarshal(t, "draft", []byte(body), &draft)
	legacyKeys(t, []byte(body), draft)
	checkOldDraft(t, draft)

	// The pending queue and the single row carry the same shape.
	sc, body = memberDo(t, srv, keys["ada"], "GET",
		"/invitations/pending", "")
	if sc != http.StatusOK {
		t.Fatalf("pending: %d %s", sc, body)
	}
	var pending []oldAttestation
	legacyUnmarshal(t, "pending", []byte(body), &pending)
	legacyKeys(t, []byte(body), pending)
	if len(pending) != 1 {
		t.Fatalf("pending queue holds %d drafts, want 1",
			len(pending))
	}
	checkOldDraft(t, pending[0])

	sc, body = memberDo(t, srv, keys["ada"], "GET", "/invitations/1",
		"")
	if sc != http.StatusOK {
		t.Fatalf("show: %d %s", sc, body)
	}
	var shown oldAttestation
	legacyUnmarshal(t, "show", []byte(body), &shown)
	legacyKeys(t, []byte(body), shown)
	checkOldDraft(t, shown)

	// The cosign: the code mints, the signup URL joins, and the
	// mint stamps land. The cosigner is the second signature.
	sc, body = memberDo(t, srv, keys["brin"], "POST",
		"/invitations/1/cosign", `{}`)
	if sc != http.StatusOK {
		t.Fatalf("cosign: %d %s", sc, body)
	}
	var minted oldAttestation
	legacyUnmarshal(t, "cosign", []byte(body), &minted)
	legacyKeys(t, []byte(body), minted)
	checkOldMinted(t, minted)

	// The founder reads the whole chain, the minted row and all.
	sc, body = memberDo(t, srv, keys["founder"], "GET",
		"/invitations", "")
	if sc != http.StatusOK {
		t.Fatalf("list: %d %s", sc, body)
	}
	var chain []oldAttestation
	legacyUnmarshal(t, "chain", []byte(body), &chain)
	legacyKeys(t, []byte(body), chain)
	if len(chain) != 1 {
		t.Fatalf("chain holds %d rows, want 1", len(chain))
	}
	checkOldMinted(t, chain[0])

	// The grant: the minted token's fingerprint joins the row.
	if err := led.GrantInvitation(ctx, 1, "aa64"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	sc, body = memberDo(t, srv, keys["founder"], "GET", "/invitations/1",
		"")
	if sc != http.StatusOK {
		t.Fatalf("granted show: %d %s", sc, body)
	}
	var granted oldAttestation
	legacyUnmarshal(t, "granted", []byte(body), &granted)
	legacyKeys(t, []byte(body), granted)
	checkOldMinted(t, granted)
	if !granted.Granted || granted.TokenHash != "aa64" {
		t.Fatalf("old granted attestation: %+v", granted)
	}
}

// checkOldDraft asserts the attestation's pre-signature shape: the
// attested fields verbatim, and nothing the mint adds.
func checkOldDraft(t *testing.T, a oldAttestation) {
	t.Helper()
	if a.ID != 1 || a.Invitee != "cy" ||
		a.Email != "cy@example.com" ||
		a.Reason != "climbing partner" || a.Sponsor != "ada" ||
		a.Cosigner != "" || a.Status != ledger.StatusDrafted ||
		a.Code != "" || a.SignupURL != "" || a.Expires != "" ||
		a.Granted || a.TokenHash != "" || a.DraftedAt == "" ||
		a.CosignedAt != "" || a.MintedAt != "" {
		t.Fatalf("old draft attestation: %+v", a)
	}
}

// checkOldMinted asserts the attestation's minted shape: the code,
// the signup URL, and the mint's stamps present. The grant's
// fingerprint is the grant's addition — checked where the grant
// lands, not here.
func checkOldMinted(t *testing.T, a oldAttestation) {
	t.Helper()
	if a.ID != 1 || a.Invitee != "cy" ||
		a.Email != "cy@example.com" ||
		a.Reason != "climbing partner" || a.Sponsor != "ada" ||
		a.Cosigner != "brin" || a.Status != ledger.StatusMinted ||
		!strings.HasPrefix(a.Code, "inv_") ||
		a.SignupURL != "http://hall.example/signup/"+a.Code ||
		a.Expires == "" || a.DraftedAt == "" ||
		a.CosignedAt == "" || a.MintedAt == "" {
		t.Fatalf("old minted attestation: %+v", a)
	}
}

func TestLegacyInviteView(t *testing.T) {
	srv, _, keys := inviteHall(t, generous(), "founder",
		&fakeSender{}, "founder", "ada", "brin")

	sc, body := memberDo(t, srv, keys["ada"], "POST", "/invitations",
		`{"invitee":"cy","email":"cy@example.com",`+
			`"reason":"climbing partner"}`)
	if sc != http.StatusCreated {
		t.Fatalf("draft: %d %s", sc, body)
	}
	sc, body = memberDo(t, srv, keys["brin"], "POST",
		"/invitations/1/cosign", `{}`)
	if sc != http.StatusOK {
		t.Fatalf("cosign: %d %s", sc, body)
	}
	var minted oldAttestation
	legacyUnmarshal(t, "cosign", []byte(body), &minted)

	// The attestation as JSON: the CLI's join reads it here. No
	// Accept header, so the handler answers JSON, not the page.
	sc, body = memberDo(t, srv, "", "GET", "/invite/"+minted.Code, "")
	if sc != http.StatusOK {
		t.Fatalf("invite view: %d %s", sc, body)
	}
	var view oldInviteView
	legacyUnmarshal(t, "invite view", []byte(body), &view)
	legacyKeys(t, []byte(body), view)
	if view.Invitee != "cy" || view.Email != "cy@example.com" ||
		view.Sponsor != "ada" || view.Cosigner != "brin" ||
		view.Reason != "climbing partner" || view.Expires == "" {
		t.Fatalf("old invite view: %+v", view)
	}
}

func TestLegacyRedeemReply(t *testing.T) {
	srv, led, _, _ := memberHall(t)
	inv := mintedInvitation(t, led, "cy", "inv_REDEEM2345")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("redeem: %d %s", sc, body)
	}
	var reply oldRedeemReply
	legacyUnmarshal(t, "redeem", []byte(body), &reply)
	legacyKeys(t, []byte(body), reply)
	if reply.Member != "cy" ||
		!strings.HasPrefix(reply.Token, membertoken.Prefix) {
		t.Fatalf("old redeem reply: %+v", reply)
	}
}
