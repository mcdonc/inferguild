package main

// The founder-side old-shape decode tests (#590): the governance
// acts, the founder's token acts, the proposal queue, and the
// delist. Same pattern as memberapi_legacy_test.go — frozen
// structs are hand-written copies of the reply shapes, served
// replies decode into them, and every field is asserted present
// and correctly valued.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// ----------------------------------------------------------------
// the frozen shapes

// oldElevation is the elevate act's answer.
type oldElevation struct {
	Member   string `json:"member"`
	Elevated bool   `json:"elevated"`
}

// oldExemption is the opt-out and opt-in act's answer.
type oldExemption struct {
	Member string `json:"member"`
	Exempt bool   `json:"exempt"`
}

// oldDrawCapResult is the draw-cap act's answer.
type oldDrawCapResult struct {
	Member string `json:"member"`
	Cap    int64  `json:"cap"`
}

// oldGiftReply is the gift's answer.
type oldGiftReply struct {
	Entry       int64  `json:"entry"`
	From        string `json:"from"`
	To          string `json:"to"`
	Groats      int64  `json:"groats"`
	Note        string `json:"note,omitempty"`
	FromBalance *int64 `json:"from_balance,omitempty"`
	ToBalance   *int64 `json:"to_balance,omitempty"`
}

// oldMemberTokenRevokeReply is the founder revoke's answer.
type oldMemberTokenRevokeReply struct {
	Status  string `json:"status"`
	Revoked int    `json:"revoked"`
	Member  string `json:"member"`
	Label   string `json:"label"`
}

// oldProposal is one queued draft as GET /catalog/proposals
// carries it.
type oldProposal struct {
	Member         string   `json:"member"`
	Node           string   `json:"node"`
	Model          string   `json:"model"`
	Quant          string   `json:"quant"`
	Context        int      `json:"context"`
	Params         int      `json:"params"`
	VRAMTotalMB    int      `json:"vram_total_mb"`
	Engine         string   `json:"engine"`
	ProposedAt     string   `json:"proposed_at"`
	SuggestedPrice oldPrice `json:"suggested_price"`
	Conflicts      []string `json:"conflicts,omitempty"`
}

// oldPrice is the flat groat rate's wire shape — the same two
// halves the catalog's entry price carries.
type oldPrice struct {
	InPer1k  int64 `json:"in_per_1k"`
	OutPer1k int64 `json:"out_per_1k"`
}

// oldApproveResult is the approve call's reply.
type oldApproveResult struct {
	Approved       bool     `json:"approved"`
	AlreadyBlessed bool     `json:"already_blessed,omitempty"`
	Member         string   `json:"member"`
	Model          string   `json:"model"`
	EntryID        string   `json:"entry_id"`
	Price          oldPrice `json:"price"`
	CatalogVersion int      `json:"catalog_version"`
	Note           string   `json:"note"`
}

// oldDenyResult is the deny call's reply.
type oldDenyResult struct {
	Denied bool   `json:"denied"`
	Member string `json:"member"`
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// oldDelistResult is the delist call's reply.
type oldDelistResult struct {
	Delisted       bool   `json:"delisted"`
	Member         string `json:"member"`
	Model          string `json:"model"`
	CatalogVersion int    `json:"catalog_version"`
	Notified       int    `json:"notified"`
	Machines       int    `json:"machines"`
	Founder        bool   `json:"founder"`
	Note           string `json:"note"`
}

// ----------------------------------------------------------------
// the tests

func TestLegacyGovernanceReplies(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "cy"); err != nil {
		t.Fatalf("EnsureMember(cy): %v", err)
	}
	if err := led.EnsureMember(ctx, "brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.Elevate(ctx, "brin",
		"the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinToken := mustMemberToken(t, memberTokens, "brin")

	sc, body := memberDo(t, srv, brinToken, "POST",
		"/members/cy/elevate", `{"reason":"the assembly's decision"}`)
	if sc != http.StatusOK {
		t.Fatalf("elevate: %d %s", sc, body)
	}
	var elev oldElevation
	legacyUnmarshal(t, "elevate", []byte(body), &elev)
	legacyKeys(t, []byte(body), elev)
	if elev.Member != "cy" || !elev.Elevated {
		t.Fatalf("old elevate reply: %+v", elev)
	}

	sc, body = memberDo(t, srv, brinToken, "POST",
		"/members/cy/opt-out", `{"reason":"the assembly's decision"}`)
	if sc != http.StatusOK {
		t.Fatalf("opt-out: %d %s", sc, body)
	}
	var out oldExemption
	legacyUnmarshal(t, "opt-out", []byte(body), &out)
	legacyKeys(t, []byte(body), out)
	if out.Member != "cy" || !out.Exempt {
		t.Fatalf("old opt-out reply: %+v", out)
	}

	sc, body = memberDo(t, srv, brinToken, "POST",
		"/members/cy/opt-in", `{"reason":"the assembly's decision"}`)
	if sc != http.StatusOK {
		t.Fatalf("opt-in: %d %s", sc, body)
	}
	var in oldExemption
	legacyUnmarshal(t, "opt-in", []byte(body), &in)
	legacyKeys(t, []byte(body), in)
	if in.Member != "cy" || in.Exempt {
		t.Fatalf("old opt-in reply: %+v", in)
	}

	sc, body = memberDo(t, srv, brinToken, "POST",
		"/members/cy/draw-cap",
		`{"cap":500,"reason":"the assembly's decision"}`)
	if sc != http.StatusOK {
		t.Fatalf("draw-cap: %d %s", sc, body)
	}
	var capRes oldDrawCapResult
	legacyUnmarshal(t, "draw-cap", []byte(body), &capRes)
	legacyKeys(t, []byte(body), capRes)
	if capRes.Member != "cy" || capRes.Cap != 500 {
		t.Fatalf("old draw-cap reply: %+v", capRes)
	}
}

func TestLegacyGiftReply(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember(dev): %v", err)
	}
	if err := led.EnsureMember(ctx, "brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.Elevate(ctx, "brin",
		"the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "ada", Groats: 500, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	brinToken := mustMemberToken(t, memberTokens, "brin")

	sc, body := memberDo(t, srv, brinToken, "POST", "/gift",
		`{"from":"ada","to":"brin","groats":40,"note":"a note"}`)
	if sc != http.StatusOK {
		t.Fatalf("gift: %d %s", sc, body)
	}
	var reply oldGiftReply
	legacyUnmarshal(t, "gift", []byte(body), &reply)
	legacyKeys(t, []byte(body), reply)
	if reply.Entry <= 0 || reply.From != "ada" || reply.To != "brin" ||
		reply.Groats != 40 || reply.Note != "a note" ||
		reply.FromBalance == nil || *reply.FromBalance != 460 ||
		reply.ToBalance == nil || *reply.ToBalance != 40 {
		t.Fatalf("old gift reply: %+v", reply)
	}
}

func TestLegacyFounderTokenReplies(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	if err := led.EnsureMember(ctx, "cy"); err != nil {
		t.Fatalf("EnsureMember(cy): %v", err)
	}
	if err := led.EnsureMember(ctx, "brin"); err != nil {
		t.Fatalf("EnsureMember(brin): %v", err)
	}
	if err := led.Elevate(ctx, "brin",
		"the assembly's decision"); err != nil {
		t.Fatalf("Elevate(brin): %v", err)
	}
	brinToken := mustMemberToken(t, memberTokens, "brin")

	sc, body := memberDo(t, srv, brinToken, "POST",
		"/members/cy/tokens", `{"label":"laptop-openai"}`)
	if sc != http.StatusCreated {
		t.Fatalf("founder mint: %d %s", sc, body)
	}
	var minted oldTokenIssueReply
	legacyUnmarshal(t, "founder mint", []byte(body), &minted)
	legacyKeys(t, []byte(body), minted)
	if minted.Member != "cy" || minted.Label != "laptop-openai" ||
		!strings.HasPrefix(minted.Token, apikey.Prefix) {
		t.Fatalf("old founder mint reply: %+v", minted)
	}

	sc, body = memberDo(t, srv, brinToken, "POST",
		"/members/cy/tokens/revoke", `{"label":"laptop-openai"}`)
	if sc != http.StatusOK {
		t.Fatalf("founder revoke: %d %s", sc, body)
	}
	var revoked oldMemberTokenRevokeReply
	legacyUnmarshal(t, "founder revoke", []byte(body), &revoked)
	legacyKeys(t, []byte(body), revoked)
	if revoked.Status != "revoked" || revoked.Revoked != 1 ||
		revoked.Member != "cy" || revoked.Label != "laptop-openai" {
		t.Fatalf("old founder revoke reply: %+v", revoked)
	}
}

func TestLegacyProposalList(t *testing.T) {
	s := newSurface(t)
	// Two drafts of one id, both diverging from the cataloged
	// glm-4.7-flash and from each other: each row carries both
	// conflicts the queue can see.
	s.propose("daemon", "glm-4.7-flash", "q8_0", 131072, 0, 0)
	s.propose("other", "glm-4.7-flash", "q4_k_m", 131072, 0, 0)

	status, body := s.listProposals()
	if status != http.StatusOK {
		t.Fatalf("list: %d: %s", status, body)
	}
	var views []oldProposal
	legacyUnmarshal(t, "proposal list", body, &views)
	legacyKeys(t, body, views)
	if len(views) != 2 {
		t.Fatalf("queue holds %d drafts, want 2", len(views))
	}
	for _, v := range views {
		wantQuant := "q8_0"
		if v.Member == "other" {
			wantQuant = "q4_k_m"
		}
		if v.Member != "daemon" && v.Member != "other" {
			t.Fatalf("unknown draft owner: %+v", v)
		}
		if v.Node != "n_"+v.Member || v.Model != "glm-4.7-flash" ||
			v.Quant != wantQuant || v.Context != 131072 ||
			v.Params != 0 || v.VRAMTotalMB != 0 ||
			v.Engine != "llama.cpp" || v.ProposedAt == "" {
			t.Fatalf("the draft's facts are not pre-filled: %+v", v)
		}
		// The hall's flat default, spelled.
		if v.SuggestedPrice.InPer1k != 5 || v.SuggestedPrice.OutPer1k != 10 {
			t.Fatalf("the derived defaults are not spelled: %+v", v)
		}
		if len(v.Conflicts) != 2 || v.Conflicts[0] == "" ||
			v.Conflicts[1] == "" {
			t.Fatalf("the draft does not see both conflicts: %+v", v)
		}
	}
}

func TestLegacyApproveResult(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768,
		14000000000, 24576)

	status, body := s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "qwen3-14b-q4"})
	if status != http.StatusOK {
		t.Fatalf("approve: %d: %s", status, body)
	}
	var result oldApproveResult
	legacyUnmarshal(t, "approve", body, &result)
	legacyKeys(t, body, result)
	if !result.Approved || result.AlreadyBlessed ||
		result.Member != "daemon" || result.Model != "qwen3-14b-q4" ||
		result.EntryID != "qwen3-14b-q4" ||
		result.Price.InPer1k != 5 || result.Price.OutPer1k != 10 ||
		result.CatalogVersion != 2 ||
		!strings.HasPrefix(result.Note,
			"the catalog watch re-signs and republishes") {
		t.Fatalf("old approve reply: %+v", result)
	}

	// The second bless of the same declared facts: the queue row
	// resolves against the standing entry — already_blessed true,
	// the file's own policy, the version the file stands at.
	s.propose("daemon", "qwen3-14b-q4", "q4_k_m", 32768,
		14000000000, 24576)
	status, body = s.post("/catalog/proposals/approve",
		map[string]any{"member": "daemon", "model": "qwen3-14b-q4"})
	if status != http.StatusOK {
		t.Fatalf("second approve: %d: %s", status, body)
	}
	var again oldApproveResult
	legacyUnmarshal(t, "second approve", body, &again)
	legacyKeys(t, body, again)
	if !again.Approved || !again.AlreadyBlessed ||
		again.Member != "daemon" || again.Model != "qwen3-14b-q4" ||
		again.EntryID != "qwen3-14b-q4" ||
		again.Price.InPer1k != 5 || again.Price.OutPer1k != 10 ||
		again.CatalogVersion != 2 ||
		!strings.HasPrefix(again.Note,
			"the catalog already carries these declared facts") {
		t.Fatalf("old already-blessed approve reply: %+v", again)
	}
}

func TestLegacyDenyResult(t *testing.T) {
	s := newSurface(t)
	s.propose("daemon", "mistral-7b-q4", "q4_k_m", 32768,
		7000000000, 16384)

	status, body := s.post("/catalog/proposals/deny", map[string]any{
		"member": "daemon", "model": "mistral-7b-q4",
		"reason": "that id names a model the guild does not stand " +
			"behind",
	})
	if status != http.StatusOK {
		t.Fatalf("deny: %d: %s", status, body)
	}
	var result oldDenyResult
	legacyUnmarshal(t, "deny", body, &result)
	legacyKeys(t, body, result)
	if !result.Denied || result.Member != "daemon" ||
		result.Model != "mistral-7b-q4" ||
		result.Reason != "that id names a model the guild does not "+
			"stand behind" {
		t.Fatalf("old deny reply: %+v", result)
	}
}

func TestLegacyDelistResult(t *testing.T) {
	h := newDelistHall(t)
	h.bless("")

	sc, raw := h.delistAs("daemon", "qwen3-14b-q4")
	if sc != http.StatusOK {
		t.Fatalf("delist: %d: %s", sc, raw)
	}
	var res oldDelistResult
	legacyUnmarshal(t, "delist", []byte(raw), &res)
	legacyKeys(t, []byte(raw), res)
	// The seed catalog is version 1; the blessing merged at version
	// 2; the delist leaves it at version 3. The fixture holds no
	// connected nodes, so the directive fan-out reaches none.
	if !res.Delisted || res.Member != "daemon" ||
		res.Model != "qwen3-14b-q4" || res.CatalogVersion != 3 ||
		res.Notified != 0 || res.Machines != 0 || res.Founder ||
		!strings.HasPrefix(res.Note,
			"the catalog watch re-signs and republishes") {
		t.Fatalf("old delist reply: %+v", res)
	}
}
