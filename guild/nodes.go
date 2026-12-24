package main

// The node-identity verbs (#245): the member's read and cleanup of
// the node identities minted against their account. `guild nodes`
// lists the machines that hold live identities — the id, the issued
// stamp, and the last time the hall saw each — and `guild nodes
// revoke <node-id>` kills one of them: its next hello fails auth,
// the daemon discards the identity, and `guild attach` mints a
// fresh one. Both are ordinary client calls to the hall's member
// API, the member token resolved per act through memberToken. The
// node id is not a secret — attach prints it, and the ledger
// records it — so argv may carry it; the member token never does.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// ---------------------------------------------------------------- list

// runNodes implements `guild nodes`: the member's live node
// identities in one pull — which machines hold credentials against
// the account, when each was issued, and how close the account sits
// to the quota. -json renders the hall's answer verbatim for
// scripts.
func runNodes(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberGet(log, cmd, args, "/nodes", func(body []byte) int {
		var r nodesReply
		if err := json.Unmarshal(body, &r); err != nil {
			log.Error("guild: nodes: the hall's answer is not a list",
				"err", err)
			return 1
		}
		printNodes(r)
		return 0
	})
}

// nodesReply mirrors the hall's GET /nodes shape — the fields
// `guild nodes` renders.
type nodesReply struct {
	Member string `json:"member"`
	Nodes  []struct {
		NodeID   string `json:"node_id"`
		Issued   string `json:"issued"`
		LastSeen string `json:"last_seen,omitempty"`
	} `json:"nodes"`
	Quota int `json:"quota"`
}

// printNodes draws the list: the member, the count against the
// quota, then one line per machine — the id whole, so it can be
// copied into `guild nodes revoke`. A node the registry has never
// seen says so rather than showing a blank.
func printNodes(r nodesReply) {
	fmt.Printf("member: %s\n", r.Member)
	if len(r.Nodes) == 0 {
		fmt.Printf("nodes:  none of %d — `guild attach` mints this "+
			"machine's identity\n", r.Quota)
		return
	}
	fmt.Printf("nodes:  %d of %d live\n", len(r.Nodes), r.Quota)
	for _, n := range r.Nodes {
		line := fmt.Sprintf("  %s  issued %s", n.NodeID, n.Issued)
		if n.LastSeen != "" {
			line += fmt.Sprintf("  last seen %s", n.LastSeen)
		} else {
			line += "  (never seen)"
		}
		fmt.Println(line)
	}
}

// ---------------------------------------------------------------- revoke

// runNodeRevoke implements `guild nodes revoke <node-id>`: the
// member kills one of their own node identities. A node bound to
// another member is the hall's 404 — the same sentence for an
// unknown id and a stranger's (no oracle), and the caller's own
// nodes stand.
func runNodeRevoke(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) != 1 {
		log.Error("guild: nodes revoke takes the node id to revoke — " +
			"`guild nodes` lists them")
		_ = cmd.Usage()
		return 2
	}
	id := args[0]
	hall, _ := cmd.Flags().GetString("hall")
	tok, err := memberToken(cfg.tokenfile)
	if err != nil {
		log.Error("guild: nodes revoke", "err", err)
		return 2
	}
	status, respBody, err := memberCall("POST",
		hallOf(hall), "/nodes/"+url.PathEscape(id)+"/revoke", tok, nil)
	if err != nil {
		return callFailed(log, "nodes revoke", err)
	}
	if status != http.StatusOK {
		return refused(log, "nodes revoke", status, respBody)
	}
	fmt.Printf("revoked %s — its next hello fails auth, the daemon "+
		"discards it, and `guild attach` mints a fresh identity\n", id)
	return 0
}
