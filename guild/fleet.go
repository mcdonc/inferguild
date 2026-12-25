package main

// The fleet verb (#319): the member-side read of the fleet. The
// hall serves GET /fleet behind the member-token gate; this verb is
// the member's way to it, the same shape as `guild leaderboard` —
// the token typed, piped, or read from the config's token or
// tokenfile, never argv. Two renderings of one snapshot: a flat list
// of nodes, or the same nodes grouped by the catalog model they
// serve.
//
// This is distinct from `guild nodes` (#245), which lists the
// caller's own node identities. The fleet is guild-wide: every
// connected node, its state, and the models it serves.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// runFleet implements `guild fleet`: the fleet, read from the hall —
// the connected nodes, their states, and the models they serve.
// --by-model groups the nodes by the catalog model they serve, so a
// member can see which nodes offer a model (or that none does).
// --json renders the hall's answer verbatim for scripts.
func runFleet(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberGet(log, cmd, args, "/fleet",
		func(body []byte) int {
			var snap fleetReply
			if err := json.Unmarshal(body, &snap); err != nil {
				log.Error("guild: fleet: the hall's answer is not a "+
					"fleet view", "err", err)
				return 1
			}
			byModel, _ := cmd.Flags().GetBool("by-model")
			if byModel {
				printFleetByModel(snap)
			} else {
				printFleetFlat(snap)
			}
			return 0
		})
}

// fleetReply mirrors the hall's GET /fleet shape (#319's wire) — the
// fields `guild fleet` renders: the nodes and the catalog's model
// list, the spine the grouped view reads.
type fleetReply struct {
	Nodes   []fleetNode `json:"nodes"`
	Catalog []string    `json:"catalog"`
}

// fleetNode is one node in the reply: the id, the member it is bound
// to ("" when unbound), whether it is connected, the registry state,
// the last time the hall heard from it, and the models it serves.
type fleetNode struct {
	ID        string       `json:"id"`
	Member    string       `json:"member"`
	Connected bool         `json:"connected"`
	State     string       `json:"state"`
	LastSeen  time.Time    `json:"last_seen"`
	Models    []fleetModel `json:"models"`
}

// fleetModel is one advertised model: the id and the free slots. The
// advertisement carries no total (#82), so the view shows the free
// count alone.
type fleetModel struct {
	ID        string `json:"id"`
	SlotsFree int    `json:"slots_free"`
}

// fleetServing is one node's offer of one model in the grouped view:
// the node row and the model's free slots.
type fleetServing struct {
	node      fleetNode
	slotsFree int
}

// printFleetFlat draws the fleet as one line per node: the id, the
// member, the state, the last-seen, and the models with their free
// slots. An empty fleet says so, honest and plain.
func printFleetFlat(s fleetReply) {
	if len(s.Nodes) == 0 {
		fmt.Println("the fleet — no nodes")
		return
	}
	connected := 0
	for _, n := range s.Nodes {
		if n.Connected {
			connected++
		}
	}
	fmt.Printf("the fleet — %d nodes, %d connected\n",
		len(s.Nodes), connected)
	for _, n := range s.Nodes {
		member := n.Member
		if member == "" {
			member = "-"
		}
		fmt.Printf("  %s  %s  %s  last seen %s  models: %s\n",
			n.ID, member, n.State, formatFleetLastSeen(n.LastSeen),
			formatFleetModels(n.Models))
	}
}

// printFleetByModel draws the fleet grouped by the catalog model.
// The spine is the catalog, so a cataloged model with no serving
// node shows "(no node advertises this)" — the absence is the
// diagnostic. A model a node serves that the catalog does not list
// is footnoted: unroutable, but advertised. An empty catalog falls
// back to what the nodes advertise, so the view is never blank for
// no reason of its own.
func printFleetByModel(s fleetReply) {
	fmt.Println("the fleet, by model")
	serving := map[string][]fleetServing{}
	advertised := []string{}
	seen := map[string]bool{}
	for _, n := range s.Nodes {
		for _, m := range n.Models {
			serving[m.ID] = append(serving[m.ID],
				fleetServing{node: n, slotsFree: m.SlotsFree})
			if !seen[m.ID] {
				seen[m.ID] = true
				advertised = append(advertised, m.ID)
			}
		}
	}
	spine := s.Catalog
	if len(spine) == 0 {
		fmt.Println("the catalog is empty — showing what nodes advertise")
		spine = advertised
	}
	if len(spine) == 0 {
		fmt.Println("no nodes and no catalog — the hall sees nothing")
		return
	}
	for _, id := range spine {
		fmt.Printf("  %s\n", id)
		serves := serving[id]
		if len(serves) == 0 {
			fmt.Println("    (no node advertises this)")
			continue
		}
		for _, sv := range serves {
			member := sv.node.Member
			if member == "" {
				member = "-"
			}
			fmt.Printf("    %s  %s  %s  (%d slots free)\n",
				sv.node.ID, member, sv.node.State, sv.slotsFree)
		}
	}
	if len(s.Catalog) > 0 {
		inCatalog := map[string]bool{}
		for _, id := range s.Catalog {
			inCatalog[id] = true
		}
		var extra []string
		for _, id := range advertised {
			if !inCatalog[id] {
				extra = append(extra, id)
			}
		}
		if len(extra) > 0 {
			fmt.Printf("  (also advertised, not in the catalog: %s)\n",
				strings.Join(extra, ", "))
		}
	}
}

// formatFleetLastSeen is the flat view's last-seen field: the UTC
// clock, or a dash when the hall has never heard from the node.
func formatFleetLastSeen(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// formatFleetModels is the flat view's models field: each advertised
// model with its free slots, or a dash when the node serves none.
func formatFleetModels(models []fleetModel) string {
	if len(models) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(models))
	for _, m := range models {
		parts = append(parts, fmt.Sprintf("%s (%d slots free)",
			m.ID, m.SlotsFree))
	}
	return strings.Join(parts, ", ")
}
