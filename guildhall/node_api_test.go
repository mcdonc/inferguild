package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestNodeListIsTheMembersOwn(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)
	for _, b := range []struct{ node, member string }{
		{"n_ada1", "ada"}, {"n_ada2", "ada"}, {"n_bob1", "bob"},
	} {
		if err := nodes.MintBound(ctx,
			b.node, "ntok_"+b.node, b.member, "",
		); err != nil {
			t.Fatalf("MintBound %s: %v", b.node, err)
		}
	}

	if err := led.SetAbsenceSeen(ctx, "n_ada1", "", time.Now().UTC()); err != nil {
		t.Fatalf("SetAbsenceSeen: %v", err)
	}

	sc, _ := memberDo(t, srv, "", "GET", "/nodes", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("GET /nodes without a token: %d, want 401", sc)
	}

	sc, body := memberDo(t, srv, adaToken, "GET", "/nodes", "")
	if sc != http.StatusOK {
		t.Fatalf("list: %d %s, want 200", sc, body)
	}
	var reply struct {
		Member string `json:"member"`
		Nodes  []struct {
			NodeID   string `json:"node_id"`
			Issued   string `json:"issued"`
			LastSeen string `json:"last_seen,omitempty"`
		} `json:"nodes"`
		Quota int `json:"quota"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		t.Fatalf("the list is not JSON: %v (%s)", err, body)
	}
	if reply.Member != "ada" ||
		reply.Quota != credstore.MaxNodeTokensPerMember {
		t.Fatalf("list = %+v, want ada at the cap", reply)
	}
	if len(reply.Nodes) != 2 {
		t.Fatalf("the list carries %d nodes, want ada's two: %s",
			len(reply.Nodes), body)
	}
	seen := map[string]string{}
	for _, n := range reply.Nodes {
		seen[n.NodeID] = n.LastSeen
		if n.Issued == "" {
			t.Fatalf("%s carries no issued stamp", n.NodeID)
		}
	}
	if seen["n_ada1"] == "" {
		t.Fatal("the observed node lost its last-seen")
	}
	if _, ok := seen["n_ada2"]; !ok {
		t.Fatal("the unobserved node is missing from the list")
	}
	if seen["n_ada2"] != "" {
		t.Fatalf("an unobserved node grew a last-seen: %q",
			seen["n_ada2"])
	}
	if _, ok := seen["n_bob1"]; ok {
		t.Fatal("another member's node leaked into the list")
	}
	if strings.Contains(body, "ntok_") {
		t.Fatalf("the list carries credential material: %s", body)
	}
}

// TestNodeRevokeIsTheMembersOwn pins POST /nodes/{id}/revoke
// (#245): the member kills one of their own — the row goes, the
// node's next hello auth-fails — and a stranger's or unknown id is
// the same 404 sentence (no oracle), with the caller's own nodes
// standing.
func TestNodeRevokeIsTheMembersOwn(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)
	for _, b := range []struct{ node, member string }{
		{"n_ada1", "ada"}, {"n_bob1", "bob"},
	} {
		if err := nodes.MintBound(ctx,
			b.node, "ntok_"+b.node, b.member, "",
		); err != nil {
			t.Fatalf("MintBound %s: %v", b.node, err)
		}
	}

	sc, body := memberDo(t, srv, adaToken, "POST",
		"/nodes/n_bob1/revoke", "")
	if sc != http.StatusNotFound {
		t.Fatalf("revoke of another member's node: %d %s, want 404",
			sc, body)
	}
	if !strings.Contains(body, "no such node on your account") {
		t.Fatalf("the 404 lost the house sentence: %s", body)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_bob1"); !ok {
		t.Fatal("another member's node died anyway")
	}

	sc2, body2 := memberDo(t, srv, adaToken, "POST",
		"/nodes/n_ghost/revoke", "")
	if sc2 != http.StatusNotFound || body2 != body {
		t.Fatalf("the oracle leaks: %d %q vs %q", sc2, body2, body)
	}

	sc, body = memberDo(t, srv, adaToken, "POST",
		"/nodes/n_ada1/revoke", "")
	if sc != http.StatusOK {
		t.Fatalf("own revoke: %d %s, want 200", sc, body)
	}
	if !strings.Contains(body, `"status": "revoked"`) {
		t.Fatalf("the revoke's answer lost its shape: %s", body)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_ada1"); ok {
		t.Fatal("the revoked node still answers")
	}
	if _, _, ok, _ := nodes.Lookup(ctx, "n_bob1"); !ok {
		t.Fatal("the revoke took another member's node with it")
	}
}

// TestNodeRevokeLookupFaultAnswersFailure pins the read leg of the
// node revoke's split (#412): the ownership check's lookup faulting
// answers 500 with the fixed sentence — not the 404 that claims
// the account holds no such node while the node may still be
// bound. The write leg already held the posture; this is the same
// one, one call earlier in the same handler.
func TestNodeRevokeLookupFaultAnswersFailure(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound(ctx, "n_ada1", "ntok_ada1", "ada", ""); err != nil {
		t.Fatalf("MintBound: %v", err)
	}

	// Break the ledger's node table after the mint: the ownership
	// check's lookup must see the fault, not misread it as an
	// unknown node.
	if _, err := led.DB().ExecContext(
		context.Background(), "DROP TABLE node_tokens",
	); err != nil {
		t.Fatalf("drop node_tokens: %v", err)
	}
	sc, body := memberDo(t, srv, adaToken, "POST",
		"/nodes/n_ada1/revoke", "")
	if sc != http.StatusInternalServerError ||
		!strings.Contains(body, "the revoke failed") {
		t.Fatalf("faulted lookup: %d %s, want 500 with the fixed sentence",
			sc, body)
	}
	if strings.Contains(body, "no such node on your account") {
		t.Fatalf("the lookup fault was misread as the 404: %s", body)
	}
}

// TestNodeRevokeFaultAndLookupFaultShareOneSentence pins the two
// fault rows' agreement: the read leg (a dropped node_tokens table)
// and the write leg (PRAGMA query_only: the ownership check's
// lookup reads fine, the owner-scoped delete faults) answer the
// same fixed sentence — the member cannot tell which leg
// faulted, and needs not.
func TestNodeRevokeFaultAndLookupFaultShareOneSentence(t *testing.T) {
	ctx := context.Background()
	makeSrv := func() (*httptest.Server, *ledger.Store, string) {
		srv, led, memberTokens, _ := memberHall(t)
		adaToken := mustMemberToken(t, memberTokens, "ada")
		nodes := credstore.NewNodeTokens(led)
		if err := nodes.MintBound(ctx, "n_ada1", "ntok_ada1", "ada", ""); err != nil {
			t.Fatalf("MintBound: %v", err)
		}
		return srv, led, adaToken
	}

	srvRead, ledRead, tokRead := makeSrv()
	if _, err := ledRead.DB().ExecContext(
		context.Background(), "DROP TABLE node_tokens",
	); err != nil {
		t.Fatalf("drop node_tokens: %v", err)
	}
	scRead, readBody := memberDo(t, srvRead, tokRead, "POST",
		"/nodes/n_ada1/revoke", "")
	if scRead != http.StatusInternalServerError {
		t.Fatalf("faulted lookup: %d %s, want 500", scRead, readBody)
	}

	srvWrite, ledWrite, tokWrite := makeSrv()
	if _, err := ledWrite.DB().ExecContext(
		context.Background(), "PRAGMA query_only = ON",
	); err != nil {
		t.Fatalf("set query_only: %v", err)
	}
	scWrite, writeBody := memberDo(t, srvWrite, tokWrite, "POST",
		"/nodes/n_ada1/revoke", "")
	if scWrite != http.StatusInternalServerError {
		t.Fatalf("faulted delete: %d %s, want 500", scWrite, writeBody)
	}

	if writeBody != readBody {
		t.Fatalf("the legs' sentences drifted: %q vs %q",
			writeBody, readBody)
	}
	if !strings.Contains(readBody, "the revoke failed") {
		t.Fatalf("the legs lost the fixed sentence: %s", readBody)
	}
}

func TestNodeMintReplacesTheOldRow(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)

	mint := func(body string) string {
		t.Helper()
		sc, resp := memberDo(t, srv, adaToken, "POST", "/nodes", body)
		if sc != http.StatusCreated {
			t.Fatalf("mint %s: %d %s, want 201", body, sc, resp)
		}
		var reply struct {
			NodeID string `json:"node_id"`
		}
		if err := json.Unmarshal([]byte(resp), &reply); err != nil {
			t.Fatalf("the mint is not JSON: %v", err)
		}
		return reply.NodeID
	}

	n1 := mint("")
	n2 := mint(`{"replaces":"` + n1 + `"}`)
	if n2 == n1 {
		t.Fatalf("the re-mint returned the replaced id: %s", n1)
	}

	if _, _, ok, _ := nodes.Lookup(ctx, n1); ok {
		t.Fatal("the replaced row is still live")
	}
	if _, member, ok, _ := nodes.Lookup(ctx, n2); !ok || member != "ada" {
		t.Fatalf("the replacement did not bind: %q %q %v",
			n2, member, ok)
	}

	if err := nodes.MintBound(ctx, "n_bob1", "ntok_bob1", "bob", ""); err != nil {
		t.Fatalf("MintBound n_bob1: %v", err)
	}
	mint(`{"replaces":"n_bob1"}`)
	if _, _, ok, _ := nodes.Lookup(ctx, "n_bob1"); !ok {
		t.Fatal("a cross-member replaces deleted the stranger's row")
	}

	for i := 0; i < credstore.MaxNodeTokensPerMember-2; i++ {
		mint("")
	}
	sc, _ := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusConflict {
		t.Fatalf("mint past the cap: %d, want 409", sc)
	}
	if err := nodes.MintBound(ctx, "n_re", "ntok_re", "ada", n2); err != nil {
		t.Fatalf("the replaces-mint at the cap: %v", err)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, n2); ok {
		t.Fatal("the replaces-mint left the old row live")
	}
	list, err := nodes.ListForMember(ctx, "ada")
	if err != nil || len(list) != credstore.MaxNodeTokensPerMember {
		t.Fatalf("ListForMember = %d rows %v, want the cap",
			len(list), err)
	}
}

func TestNodeMintReplacesOnChunkedBody(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)

	sc, body := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusCreated {
		t.Fatalf("mint: %d %s, want 201", sc, body)
	}
	var first struct {
		NodeID string `json:"node_id"`
	}
	if err := json.Unmarshal([]byte(body), &first); err != nil {
		t.Fatalf("the mint is not JSON: %v", err)
	}

	req, err := http.NewRequest("POST", srv.URL+"/nodes",
		io.LimitReader(strings.NewReader(
			`{"replaces":"`+first.NodeID+`"}`), 4096))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+adaToken)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("chunked re-mint: %d %s, want 201", resp.StatusCode,
			buf)
	}
	if _, _, ok, _ := nodes.Lookup(ctx, first.NodeID); ok {
		t.Fatal("the chunked re-mint left the replaced row live")
	}
}

func TestNodeMintRefusesMalformedBody(t *testing.T) {
	srv, _, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	for _, bad := range []string{"not json", `{"replaces":123}`, `[]`} {
		sc, _ := memberDo(t, srv, adaToken, "POST", "/nodes", bad)
		if sc != http.StatusBadRequest {
			t.Fatalf("mint with body %q: %d, want 400", bad, sc)
		}
	}

	sc, _ := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusCreated {
		t.Fatalf("empty body: %d, want 201", sc)
	}
}
