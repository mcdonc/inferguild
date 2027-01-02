package main

// The member surface's old-shape decode tests (#590): the member
// REST surface's counterpart to the signed catalog's legacy pin
// (guild/internal/verify/verify_legacy_test.go). If the hall drops
// or renames a field that a shipped CLI reads, the new hall ships
// and breaks old CLIs in silence unless a test says otherwise.
//
// The pattern, per route: a test-only frozen struct — a
// hand-written copy of the reply's fields, never derived from the
// live type. The copy carries the whole shape, not only the
// fields the CLI prints: the CLI decodes the entire type, and a
// gutted old struct pins nothing. The hall serves the current
// reply through the real handler, the test decodes it into the
// frozen struct, and every field is asserted present and
// correctly valued. A field removal, rename, or type change fails
// the test.
//
// The frozen structs keep retired fields, empty, exactly like the
// catalog's retired wire fields (AGENTS.md): retiring a member
// field is a two-step edit — the hall keeps emitting it, and the
// frozen test keeps reading it. A gutted old struct pins nothing.
//
// The key walk (legacyKeys) pins presence: every field's JSON key
// must appear in the reply at its level of nesting, except an
// omitempty field whose expected value is the zero — the wire
// allows that absence, and a removed field is then
// indistinguishable from one never sent. The value assertions pin
// the values; the walk pins the field set.
//
// The fixtures are the real handlers over real stores, the same
// wiring runServer mounts, served over httptest. No shape is
// mocked; only the values are fixed.
//
// Scope: every route whose reply shape lives in
// internal/memberapi — the member and founder routes, the invite
// attestation and the redemption mint, the catalog read, and the
// node route's account status (internal/account).
//
// Two member routes carry no JSON reply to pin: POST /login and
// POST /logout answer the browser with a redirect and a cookie.
// The board's JSON is GET /leaderboard, pinned below. The OpenAI
// routes, the sweep log, and the signup pages are not this
// surface: their shapes live in protocol/ or are HTML. The
// signed catalog body inside GET /catalog is the daemon wire's —
// internal/verify's legacy test pins its canonical bytes; the pin
// here is the REST envelope and the entry shape it carries.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberapi"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/protocol"
)

// ----------------------------------------------------------------
// the helpers

// legacyUnmarshal decodes the reply into the frozen struct. A type
// change on the hall's side — a number where the old shape holds a
// string — fails here, at the decode.
func legacyUnmarshal(t *testing.T, what string, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("the %s reply does not decode as the old shape: %v (%s)",
			what, err, body)
	}
}

// legacyKeys walks the frozen struct against the reply's JSON tree
// and requires every field's key to be present. A field tagged
// omitempty whose expected value is the zero may be absent — the
// wire allows the absence. time.Time is a scalar on the wire: one
// string, not an object.
func legacyKeys(t *testing.T, body []byte, v any) {
	t.Helper()
	var wire any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatalf("the reply is not JSON: %v (%s)", err, body)
	}
	legacyWalkKeys(t, reflect.ValueOf(v), wire, "")
}

func legacyWalkKeys(t *testing.T, v reflect.Value, wire any, path string) {
	t.Helper()
	if wire == nil {
		// A JSON null: the parent's presence check already ran.
		return
	}
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			return
		}
		m, ok := wire.(map[string]any)
		if !ok {
			t.Errorf("%s: the reply carries a %s, not an object",
				path, v.Type())
			return
		}
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			key, omitempty := legacyKeyOf(f)
			if key == "" {
				continue
			}
			fv := v.Field(i)
			if omitempty && fv.IsZero() {
				continue
			}
			raw, ok := m[key]
			if !ok {
				t.Errorf("%s: the reply lacks the %q field", path, key)
				continue
			}
			legacyWalkKeys(t, fv, raw, path+key+".")
		}
	case reflect.Slice, reflect.Array:
		list, ok := wire.([]any)
		if !ok {
			t.Errorf("%s: the reply carries a %T, not an array", path, wire)
			return
		}
		for i := range list {
			legacyWalkKeys(t, v.Index(i), list[i],
				path+strconv.Itoa(i)+".")
		}
	}
	// Scalars need no walk: the parent's presence check pinned the
	// key, and the test's value assertions pin the value.
}

func legacyKeyOf(f reflect.StructField) (key string, omitempty bool) {
	tag, ok := f.Tag.Lookup("json")
	if !ok || tag == "" {
		return f.Name, false
	}
	parts := strings.Split(tag, ",")
	if parts[0] == "-" {
		return "", false
	}
	if parts[0] != "" {
		key = parts[0]
	} else {
		key = f.Name
	}
	for _, opt := range parts[1:] {
		if opt == "omitempty" {
			omitempty = true
		}
	}
	return key, omitempty
}

// legacyServe runs one handler over a fixed request and returns
// what it wrote — for the handlers that take their dependencies as
// plain functions rather than a mounted surface.
func legacyServe(
	t *testing.T, h http.Handler, method, path string,
) (int, []byte) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code, rec.Body.Bytes()
}

// ----------------------------------------------------------------
// the frozen shapes — hand-written copies, never derived from the
// live type. Retired fields stay, empty (AGENTS.md's retirement
// rule).

// oldTab is GET /account/tab's reply as the shipped CLI knows it.
type oldTab struct {
	Member      string           `json:"member"`
	Balance     int64            `json:"balance"`
	Floor       int64            `json:"floor"`
	Earnings    int64            `json:"earnings"`
	Address     string           `json:"address,omitempty"`
	Invitations *oldInvites      `json:"invitations,omitempty"`
	Entries     []oldTabEntry    `json:"entries"`
	Proposals   []oldTabProposal `json:"proposals"`
	Events      []oldTabEvent    `json:"events"`
}

type oldInvites struct {
	CanInvite bool   `json:"can_invite"`
	CanCosign bool   `json:"can_cosign"`
	NotInvite string `json:"not_invite,omitempty"`
	NotCosign string `json:"not_cosign,omitempty"`
}

type oldTabEntry struct {
	ID     int64  `json:"id"`
	Debit  string `json:"debit"`
	Credit string `json:"credit"`
	Groats int64  `json:"groats"`
	Kind   string `json:"kind"`
	Job    string `json:"job,omitempty"`
	Node   string `json:"node,omitempty"`
	Model  string `json:"model,omitempty"`
	Voided bool   `json:"voided,omitempty"`
	Note   string `json:"note,omitempty"`
}

type oldTabProposal struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Quant       string `json:"quant"`
	Context     int    `json:"context"`
	Params      int    `json:"params"`
	VRAMTotalMB int    `json:"vram_total_mb"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	ProposedAt  string `json:"proposed_at"`
	DecidedAt   string `json:"decided_at,omitempty"`
}

type oldTabEvent struct {
	TS     string `json:"ts"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// oldAddressReply is POST /account/address's answer.
type oldAddressReply struct {
	Member  string `json:"member"`
	Address string `json:"address"`
}

// oldTokenIssueReply is a mint's answer (POST /tokens and the
// founder's POST /members/{name}/tokens alike).
type oldTokenIssueReply struct {
	Member string `json:"member"`
	Label  string `json:"label"`
	Token  string `json:"token"`
}

// oldTokenRevokeReply is POST /tokens/revoke's answer.
type oldTokenRevokeReply struct {
	Status string `json:"status"`
}

// oldNodeMintReply is POST /nodes's answer.
type oldNodeMintReply struct {
	Member string `json:"member"`
	NodeID string `json:"node_id"`
	Token  string `json:"token"`
}

// oldNodeListView is GET /nodes's whole answer.
type oldNodeListView struct {
	Member string         `json:"member"`
	Nodes  []oldNodeEntry `json:"nodes"`
	Quota  int            `json:"quota"`
}

type oldNodeEntry struct {
	NodeID   string `json:"node_id"`
	Issued   string `json:"issued"`
	LastSeen string `json:"last_seen,omitempty"`
}

// oldNodeRevokeReply is POST /nodes/{id}/revoke's answer.
type oldNodeRevokeReply struct {
	Status string `json:"status"`
	NodeID string `json:"node_id"`
}

// oldMembersView is GET /members's whole answer.
type oldMembersView struct {
	Members []oldMemberRow `json:"members"`
}

type oldMemberRow struct {
	Name     string `json:"name"`
	Sponsor  string `json:"sponsor,omitempty"`
	Cosigner string `json:"cosigner,omitempty"`
}

// oldBox is GET /box's answer.
type oldBox struct {
	Balance int64 `json:"balance"`
}

// ----------------------------------------------------------------
// the fixtures and the tests

// legacyBadgeHall is memberHall's wiring with the rulebook seam
// answering: the tab's invitation badges are the rulebook's word,
// and the legacy pin needs them present, not absent.
func legacyBadgeHall(t *testing.T) (
	*httptest.Server, *ledger.Store, membertoken.Store,
) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	if err := led.EnsureMember(ctx, "ada"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	badges := func(context.Context, string) memberapi.Invites {
		return memberapi.Invites{
			CanInvite: false,
			NotInvite: "you have sponsored no one yet",
			CanCosign: false,
			NotCosign: "no draft is waiting for your signature",
		}
	}
	msurf := memberWiringOf(memberTokens, toks, led, "", -100,
		badges, 0, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, memberTokens
}

func TestLegacyTabReply(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens := legacyBadgeHall(t)
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember(dev): %v", err)
	}
	if err := led.SetFloor(ctx, "ada", -25); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	// The journal history: one spend carrying every entry field the
	// tab renders, one earn, and one voided burn. The burn carries
	// zero groats, so the balance stays the earn minus the spend.
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "ada", Credit: "dev", Groats: 5, Kind: "test-spend",
		Job: "job_1", Node: "n_1", Model: "mock-8b-q4",
		Note: "the note the member wrote",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "ada", Groats: 500, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "ada", Credit: "dev", Groats: 0, Kind: "test-spend",
		Voided: true,
	}); err != nil {
		t.Fatalf("append voided: %v", err)
	}
	// The drafts: one open, one denied with its reason. The decide
	// records the denial in the member's events, the tab carries.
	const proposedAt = "2026-01-02T03:04:05.000000000Z"
	proposed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	decided := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	for _, model := range []string{"qwen3-32b-q4", "mistral-7b-q4"} {
		p := &protocol.ModelPropose{
			Model: model, Quant: "q4_k_m", Context: 32768,
			Engine: "llama.cpp", Params: 32000000000,
		}
		if _, _, err := led.ProposeModel(ctx, "ada", "n_ada", p,
			p.Params, p.VRAMTotalMB, proposed); err != nil {
			t.Fatalf("propose %s: %v", model, err)
		}
	}
	if _, err := led.DecideProposal(ctx, "ada", "mistral-7b-q4",
		ledger.ProposalDenied, "the guild does not stand behind it",
		"", decided); err != nil {
		t.Fatalf("decide: %v", err)
	}
	// The mailbox: the address re-point records the tab's event.
	adaToken := mustMemberToken(t, memberTokens, "ada")
	sc, body := memberDo(t, srv, adaToken, "POST", "/account/address",
		`{"address":"ada2@example.com"}`)
	if sc != http.StatusOK {
		t.Fatalf("address: %d %s", sc, body)
	}

	sc, body = memberDo(t, srv, adaToken, "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	var tab oldTab
	legacyUnmarshal(t, "tab", []byte(body), &tab)
	legacyKeys(t, []byte(body), tab)
	if tab.Member != "ada" || tab.Balance != 495 || tab.Floor != -25 ||
		tab.Earnings != 500 || tab.Address != "ada2@example.com" {
		t.Fatalf("old tab head: %+v", tab)
	}
	if tab.Invitations == nil ||
		*tab.Invitations != (oldInvites{
			CanInvite: false,
			NotInvite: "you have sponsored no one yet",
			CanCosign: false,
			NotCosign: "no draft is waiting for your signature",
		}) {
		t.Fatalf("old tab invitations: %+v", tab.Invitations)
	}
	if len(tab.Entries) != 3 {
		t.Fatalf("old tab entries: %d, want 3", len(tab.Entries))
	}
	// Newest first: the burn, the earn, the spend.
	burn, earn, spend := tab.Entries[0], tab.Entries[1], tab.Entries[2]
	if burn.ID <= 0 || burn.Debit != "ada" || burn.Credit != "dev" ||
		burn.Groats != 0 || burn.Kind != "test-spend" ||
		!burn.Voided || burn.Job != "" || burn.Node != "" ||
		burn.Model != "" || burn.Note != "" {
		t.Fatalf("old tab burn entry: %+v", burn)
	}
	if earn.ID <= 0 || earn.Debit != "dev" ||
		earn.Credit != "ada" || earn.Groats != 500 ||
		earn.Kind != "earn" || earn.Job != "" || earn.Node != "" ||
		earn.Model != "" || earn.Voided || earn.Note != "" {
		t.Fatalf("old tab earn entry: %+v", earn)
	}
	if spend.ID <= 0 || spend.Debit != "ada" ||
		spend.Credit != "dev" || spend.Groats != 5 ||
		spend.Kind != "test-spend" || spend.Job != "job_1" ||
		spend.Node != "n_1" || spend.Model != "mock-8b-q4" ||
		spend.Note != "the note the member wrote" || spend.Voided {
		t.Fatalf("old tab spend entry: %+v", spend)
	}
	var open, denied *oldTabProposal
	for i := range tab.Proposals {
		switch tab.Proposals[i].Model {
		case "qwen3-32b-q4":
			open = &tab.Proposals[i]
		case "mistral-7b-q4":
			denied = &tab.Proposals[i]
		}
	}
	if open == nil || denied == nil {
		t.Fatalf("old tab proposals: %+v", tab.Proposals)
	}
	if open.ID <= 0 || open.Quant != "q4_k_m" ||
		open.Context != 32768 || open.Params != 32000000000 ||
		open.VRAMTotalMB != 0 || open.Status != ledger.ProposalPending ||
		open.ProposedAt != proposedAt || open.Reason != "" ||
		open.DecidedAt != "" {
		t.Fatalf("old tab open proposal: %+v", open)
	}
	if denied.ID <= 0 || denied.Quant != "q4_k_m" ||
		denied.Context != 32768 || denied.Params != 32000000000 ||
		denied.VRAMTotalMB != 0 ||
		denied.Status != ledger.ProposalDenied ||
		denied.Reason != "the guild does not stand behind it" ||
		denied.ProposedAt != proposedAt ||
		denied.DecidedAt != "2026-02-03T04:05:06.000000000Z" {
		t.Fatalf("old tab denied proposal: %+v", denied)
	}
	if len(tab.Events) != 2 {
		t.Fatalf("old tab events: %d, want 2", len(tab.Events))
	}
	// The events arrive in insert order: the denial first, the
	// address re-point after.
	denial, addr := tab.Events[0], tab.Events[1]
	if denial.Kind != ledger.EventModelDenied || denial.TS == "" ||
		denial.Detail !=
			"mistral-7b-q4: the guild does not stand behind it" {
		t.Fatalf("old tab denial event: %+v", denial)
	}
	if addr.Kind != ledger.EventAddress || addr.TS == "" ||
		addr.Detail != "ada2@example.com" {
		t.Fatalf("old tab address event: %+v", addr)
	}
}

func TestLegacyAddressReply(t *testing.T) {
	srv, _, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "POST", "/account/address",
		`{"address":"ada2@example.com"}`)
	if sc != http.StatusOK {
		t.Fatalf("address: %d %s", sc, body)
	}
	var reply oldAddressReply
	legacyUnmarshal(t, "address", []byte(body), &reply)
	legacyKeys(t, []byte(body), reply)
	if reply.Member != "ada" || reply.Address != "ada2@example.com" {
		t.Fatalf("old address reply: %+v", reply)
	}
}

func TestLegacyTokenIssueAndRevoke(t *testing.T) {
	srv, _, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "POST", "/tokens",
		`{"label":"laptop-openai"}`)
	if sc != http.StatusCreated {
		t.Fatalf("mint: %d %s", sc, body)
	}
	var minted oldTokenIssueReply
	legacyUnmarshal(t, "mint", []byte(body), &minted)
	legacyKeys(t, []byte(body), minted)
	if minted.Member != "ada" || minted.Label != "laptop-openai" ||
		!strings.HasPrefix(minted.Token, apikey.Prefix) {
		t.Fatalf("old mint reply: %+v", minted)
	}

	sc, body = memberDo(t, srv, adaToken, "POST", "/tokens/revoke",
		`{"token":"`+minted.Token+`"}`)
	if sc != http.StatusOK {
		t.Fatalf("revoke: %d %s", sc, body)
	}
	var revoked oldTokenRevokeReply
	legacyUnmarshal(t, "revoke", []byte(body), &revoked)
	legacyKeys(t, []byte(body), revoked)
	if revoked.Status != "revoked" {
		t.Fatalf("old revoke reply: %+v", revoked)
	}
}

func TestLegacyNodeMintListRevoke(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusCreated {
		t.Fatalf("mint: %d %s", sc, body)
	}
	var minted oldNodeMintReply
	legacyUnmarshal(t, "node mint", []byte(body), &minted)
	legacyKeys(t, []byte(body), minted)
	if minted.Member != "ada" ||
		!strings.HasPrefix(minted.NodeID, "n_") ||
		!strings.HasPrefix(minted.Token, "ntok_") {
		t.Fatalf("old node mint reply: %+v", minted)
	}

	// The absence sweeper's presence stamp: the list's last_seen
	// reads it, and the pin carries the ledger's fixed-width UTC
	// shape.
	seen := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := led.SetAbsenceSeen(ctx, minted.NodeID, "mock-8b-q4",
		seen); err != nil {
		t.Fatalf("SetAbsenceSeen: %v", err)
	}

	sc, body = memberDo(t, srv, adaToken, "GET", "/nodes", "")
	if sc != http.StatusOK {
		t.Fatalf("list: %d %s", sc, body)
	}
	var list oldNodeListView
	legacyUnmarshal(t, "node list", []byte(body), &list)
	legacyKeys(t, []byte(body), list)
	if list.Member != "ada" ||
		list.Quota != credstore.MaxNodeTokensPerMember {
		t.Fatalf("old node list head: %+v", list)
	}
	if len(list.Nodes) != 1 {
		t.Fatalf("old node list holds %d nodes, want 1", len(list.Nodes))
	}
	n := list.Nodes[0]
	if n.NodeID != minted.NodeID || n.Issued == "" ||
		n.LastSeen != "2026-03-04T05:06:07.000000000Z" {
		t.Fatalf("old node list entry: %+v", n)
	}

	sc, body = memberDo(t, srv, adaToken, "POST",
		"/nodes/"+minted.NodeID+"/revoke", "")
	if sc != http.StatusOK {
		t.Fatalf("revoke: %d %s", sc, body)
	}
	var revoked oldNodeRevokeReply
	legacyUnmarshal(t, "node revoke", []byte(body), &revoked)
	legacyKeys(t, []byte(body), revoked)
	if revoked.Status != "revoked" || revoked.NodeID != minted.NodeID {
		t.Fatalf("old node revoke reply: %+v", revoked)
	}
}

func TestLegacyMembersView(t *testing.T) {
	srv, led, memberTokens, _ := memberHall(t)
	inv := mintedInvitation(t, led, "cy", "inv_CREWTEST23")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("redeem: %d %s", sc, body)
	}
	adaToken := mustMemberToken(t, memberTokens, "ada")
	sc, body = memberDo(t, srv, adaToken, "GET", "/members", "")
	if sc != http.StatusOK {
		t.Fatalf("members: %d %s", sc, body)
	}
	var view oldMembersView
	legacyUnmarshal(t, "members", []byte(body), &view)
	legacyKeys(t, []byte(body), view)
	if len(view.Members) != 3 {
		t.Fatalf("old roster holds %d rows, want 3: %+v",
			len(view.Members), view.Members)
	}
	// Creation order: ada (the hall's own member), founder (the
	// self-executed invitation's sponsor), and cy (the redeem's
	// mint). Only cy carries the invitation's word.
	if view.Members[0].Name != "ada" || view.Members[0].Sponsor != "" ||
		view.Members[0].Cosigner != "" {
		t.Fatalf("old roster row 0: %+v", view.Members[0])
	}
	if view.Members[1].Name != "founder" ||
		view.Members[1].Sponsor != "" || view.Members[1].Cosigner != "" {
		t.Fatalf("old roster row 1: %+v", view.Members[1])
	}
	if view.Members[2].Name != "cy" ||
		view.Members[2].Sponsor != "founder" ||
		view.Members[2].Cosigner != "founder" {
		t.Fatalf("old roster row 2: %+v", view.Members[2])
	}
}

func TestLegacyBoxReply(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember(dev): %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "ada", Groats: 500, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if _, err := led.Gift(ctx, "ada", ledger.BoxMember, 400,
		"the assembly's gift", -100); err != nil {
		t.Fatalf("gift: %v", err)
	}
	adaToken := mustMemberToken(t, memberTokens, "ada")

	sc, body := memberDo(t, srv, adaToken, "GET", "/box", "")
	if sc != http.StatusOK {
		t.Fatalf("box: %d %s", sc, body)
	}
	var box oldBox
	legacyUnmarshal(t, "box", []byte(body), &box)
	legacyKeys(t, []byte(body), box)
	if box.Balance != 400 {
		t.Fatalf("old box reply: %+v", box)
	}
}
