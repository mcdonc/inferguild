package main

// The node-identity routes' tests (#245): GET /nodes' self-scoped
// list, POST /nodes/{id}/revoke's ownership rule, and the mint's
// replaces field. The store guards themselves are pinned in
// internal/credstore; these tests pin the wiring — the statuses a
// client sees and the rows that stand after.

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
)

// TestNodeListIsTheMembersOwn pins GET /nodes (#245): the list is
// self-scoped — the caller's own nodes, the quota's cap, and the
// last-seen when the registry knows one; another member's nodes are
// not in the list at all, and no credential material rides the read.
func TestNodeListIsTheMembersOwn(t *testing.T) {
	srv, led, memberTokens, _, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)
	for _, b := range []struct{ node, member string }{
		{"n_ada1", "ada"}, {"n_ada2", "ada"}, {"n_bob1", "bob"},
	} {
		if err := nodes.MintBound(
			b.node, "ntok_"+b.node, b.member, "",
		); err != nil {
			t.Fatalf("MintBound %s: %v", b.node, err)
		}
	}
	// The registry knows n_ada1's last presence — the model-less
	// row the absence sweeper writes for a node's own session.
	if err := led.SetAbsenceSeen("n_ada1", "", time.Now().UTC()); err != nil {
		t.Fatalf("SetAbsenceSeen: %v", err)
	}

	// No token answers nobody.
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
	srv, led, memberTokens, _, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")
	nodes := credstore.NewNodeTokens(led)
	for _, b := range []struct{ node, member string }{
		{"n_ada1", "ada"}, {"n_bob1", "bob"},
	} {
		if err := nodes.MintBound(
			b.node, "ntok_"+b.node, b.member, "",
		); err != nil {
			t.Fatalf("MintBound %s: %v", b.node, err)
		}
	}

	// A stranger's node is a 404, and the row stands.
	sc, body := memberDo(t, srv, adaToken, "POST",
		"/nodes/n_bob1/revoke", "")
	if sc != http.StatusNotFound {
		t.Fatalf("revoke of another member's node: %d %s, want 404",
			sc, body)
	}
	if !strings.Contains(body, "no such node on your account") {
		t.Fatalf("the 404 lost the house sentence: %s", body)
	}
	if _, _, ok := nodes.Lookup("n_bob1"); !ok {
		t.Fatal("another member's node died anyway")
	}

	// An unknown id is the same sentence — the reply says nothing
	// about whose it was.
	sc2, body2 := memberDo(t, srv, adaToken, "POST",
		"/nodes/n_ghost/revoke", "")
	if sc2 != http.StatusNotFound || body2 != body {
		t.Fatalf("the oracle leaks: %d %q vs %q", sc2, body2, body)
	}

	// The member's own revoke: 200, the row gone — the next hello
	// auth-fails — and the other member's node stands.
	sc, body = memberDo(t, srv, adaToken, "POST",
		"/nodes/n_ada1/revoke", "")
	if sc != http.StatusOK {
		t.Fatalf("own revoke: %d %s, want 200", sc, body)
	}
	if !strings.Contains(body, `"status": "revoked"`) {
		t.Fatalf("the revoke's answer lost its shape: %s", body)
	}
	if _, _, ok := nodes.Lookup("n_ada1"); ok {
		t.Fatal("the revoked node still answers")
	}
	if _, _, ok := nodes.Lookup("n_bob1"); !ok {
		t.Fatal("the revoke took another member's node with it")
	}
}

// TestNodeMintReplacesTheOldRow pins the replaces field (#245): a
// re-mint that names the identity it supersedes leaves one live
// row, not two; a replaces that names another member's node or
// nothing deletes nothing; and at the cap, a replaces-mint fits the
// revoked slot's place.
func TestNodeMintReplacesTheOldRow(t *testing.T) {
	srv, led, memberTokens, _, _ := memberHall(t)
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
	// One live row, not two: the replaced row is gone.
	if _, _, ok := nodes.Lookup(n1); ok {
		t.Fatal("the replaced row is still live")
	}
	if _, member, ok := nodes.Lookup(n2); !ok || member != "ada" {
		t.Fatalf("the replacement did not bind: %q %q %v",
			n2, member, ok)
	}

	// A replaces naming another member's node deletes nothing.
	if err := nodes.MintBound("n_bob1", "ntok_bob1", "bob", ""); err != nil {
		t.Fatalf("MintBound n_bob1: %v", err)
	}
	mint(`{"replaces":"n_bob1"}`)
	if _, _, ok := nodes.Lookup("n_bob1"); !ok {
		t.Fatal("a cross-member replaces deleted the stranger's row")
	}

	// At the cap, a plain mint is the 409 — and a replaces-mint
	// fits the revoked slot's place.
	for i := 0; i < credstore.MaxNodeTokensPerMember-2; i++ {
		mint("")
	}
	sc, _ := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusConflict {
		t.Fatalf("mint past the cap: %d, want 409", sc)
	}
	if err := nodes.MintBound("n_re", "ntok_re", "ada", n2); err != nil {
		t.Fatalf("the replaces-mint at the cap: %v", err)
	}
	if _, _, ok := nodes.Lookup(n2); ok {
		t.Fatal("the replaces-mint left the old row live")
	}
	list, err := nodes.ListForMember("ada")
	if err != nil || len(list) != credstore.MaxNodeTokensPerMember {
		t.Fatalf("ListForMember = %d rows %v, want the cap",
			len(list), err)
	}
}

// TestNodeMintReplacesOnChunkedBody pins the optional body's door:
// a chunked request — ContentLength -1, the header declaring no
// length — carrying replaces is decoded like any other. The review's
// finding: a length-gated decode silently dropped the field on this
// wire, leaving the old identity live while the client believed the
// replacement happened.
func TestNodeMintReplacesOnChunkedBody(t *testing.T) {
	srv, led, memberTokens, _, _ := memberHall(t)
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

	// The body's type is unknown to net/http and ContentLength -1
	// forces chunked encoding — the request arrives with no declared
	// length at all.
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
	if _, _, ok := nodes.Lookup(first.NodeID); ok {
		t.Fatal("the chunked re-mint left the replaced row live")
	}
}

// TestNodeMintRefusesMalformedBody pins the optional body's door's
// other face: a body that is not one JSON object is a 400, and a
// wrong-typed field is too — the route never guesses.
func TestNodeMintRefusesMalformedBody(t *testing.T) {
	srv, _, memberTokens, _, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	for _, bad := range []string{"not json", `{"replaces":123}`, `[]`} {
		sc, _ := memberDo(t, srv, adaToken, "POST", "/nodes", bad)
		if sc != http.StatusBadRequest {
			t.Fatalf("mint with body %q: %d, want 400", bad, sc)
		}
	}
	// An empty body is the ordinary fresh machine: 201.
	sc, _ := memberDo(t, srv, adaToken, "POST", "/nodes", "")
	if sc != http.StatusCreated {
		t.Fatalf("empty body: %d, want 201", sc)
	}
}
