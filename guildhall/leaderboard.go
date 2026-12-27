package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
	"github.com/spf13/cobra"
)

// leaderboardShown is how many places the board displays (#267):
// the top ten. The cut keeps the board readable as the guild
// grows, and it is what lets a weak place age off — members who
// join and release overtake the bottom of the list, and the
// overtaken fall beyond the cut. Early on the guild is small, the
// list runs short, and last places show; that is honest, and it
// cures itself as members join.
const leaderboardShown = 10

func cutLeaderboard(
	rows []ledger.LeaderboardRow,
) (shown []ledger.LeaderboardRow, notShown int) {
	if len(rows) > leaderboardShown {
		return rows[:leaderboardShown], len(rows) - leaderboardShown
	}
	return rows, 0
}

func mountLeaderboardRoute(
	mux *http.ServeMux, led *ledger.Store, s *memberSurface,
	nodes identity.Store,
) {
	board := leaderboardHandler(led, nodes)
	if g := memberGateOf(s); g != nil {
		board = g(board)
	}
	mux.Handle("GET /leaderboard", board)
}

// reliabilityRowJSON is the side column's wire shape (#270, #267):
// the member's reliability over the commitment window. UptimeBP is
// uptime while advertised in basis points — offered time over
// advertised time, times ten thousand — and null when the member's
// nodes never advertised in the window: there is no denominator, and
// a zero would read as a measure, not an absence. Completed and
// Interrupted are the job counts the interruption rate reads on:
// Interrupted over the two summed is the share of the member's
// finished work the nodes' own session ends cut.
type reliabilityRowJSON struct {
	UptimeBP    *int  `json:"uptime_bp"`
	Completed   int64 `json:"completed"`
	Interrupted int64 `json:"interrupted"`
}

// leaderboardRowJSON is the board row's wire shape: the member, the
// groats they released over the window, and the reliability side
// column (#270) — null when the member's nodes never advertised in
// the commitment window.
type leaderboardRowJSON struct {
	Member      string              `json:"member"`
	Released    int64               `json:"released"`
	Reliability *reliabilityRowJSON `json:"reliability"`
}

func reliabilityByMember(
	ctx context.Context,
	led *ledger.Store, nodes identity.Store, now time.Time,
) (map[string]reliabilityRowJSON, error) {
	buckets, err := led.ReliabilityLoad(ctx, now.Add(-reliability.Window))
	if err != nil {
		return nil, err
	}
	bindings, err := nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	perNode := make(map[string]*reliability.Totals)
	for i := range buckets {
		b := &buckets[i]
		tot, ok := perNode[b.Node]
		if !ok {
			tot = &reliability.Totals{Node: b.Node}
			perNode[b.Node] = tot
		}
		tot.AdvertisedMs += b.AdvertisedMs
		tot.OfferedMs += b.OfferedMs
		tot.Completed += b.Completed
		tot.Interrupted += b.Interrupted
		tot.Transitions += b.Transitions
	}
	perMember := make(map[string]reliability.Totals)
	for _, bd := range bindings {
		if bd.Member == "" {
			continue
		}
		tot, ok := perNode[bd.NodeID]
		if !ok {
			continue
		}
		m := perMember[bd.Member]
		m.Node = bd.Member
		m.AdvertisedMs += tot.AdvertisedMs
		m.OfferedMs += tot.OfferedMs
		m.Completed += tot.Completed
		m.Interrupted += tot.Interrupted
		perMember[bd.Member] = m
	}
	out := make(map[string]reliabilityRowJSON, len(perMember))
	for member, m := range perMember {
		row := reliabilityRowJSON{
			Completed:   m.Completed,
			Interrupted: m.Interrupted,
		}
		if m.AdvertisedMs > 0 {
			bp := int(m.OfferedMs * 10000 / m.AdvertisedMs)
			row.UptimeBP = &bp
		}
		out[member] = row
	}
	return out, nil
}

func leaderboardHandler(
	led *ledger.Store, nodes identity.Store,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		now := time.Now().UTC()
		rows, err := led.Leaderboard(req.Context(), ledger.LeaderboardWindow, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rel, err := reliabilityByMember(req.Context(), led, nodes, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		shown, notShown := cutLeaderboard(rows)
		out := make([]leaderboardRowJSON, 0, len(shown))
		for _, r := range shown {
			row := leaderboardRowJSON{
				Member: r.Member, Released: r.Released,
			}
			if rl, ok := rel[r.Member]; ok {
				row.Reliability = &rl
			}
			out = append(out, row)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"window_days":             int(ledger.LeaderboardWindow / (24 * time.Hour)),
			"reliability_window_days": int(reliability.Window / (24 * time.Hour)),
			"ranked":                  out,
			"not_shown":               notShown,
		})
	})
}

func runLeaderboard(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	if ledgerPath == "" {
		_ = cmd.Usage()
		return 2
	}
	ctx := cmd.Context()
	s, err := ledger.Open(ctx, ledgerPath)
	if err != nil {
		log.Error("guildhall: leaderboard: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	now := time.Now().UTC()
	rows, err := s.Leaderboard(ctx, ledger.LeaderboardWindow, now)
	if err != nil {
		log.Error("guildhall: leaderboard: reading the board", "err", err)
		return 1
	}
	rel, err := reliabilityByMember(ctx, s, credstore.NewNodeTokens(s), now)
	if err != nil {
		log.Error("guildhall: leaderboard: reading the reliability", "err", err)
		return 1
	}
	fmt.Printf("guildhall: the leaderboard — groats released, rolling %d days\n",
		int(ledger.LeaderboardWindow/(24*time.Hour)))
	fmt.Printf("reliability: uptime while advertised and interrupted jobs, "+
		"rolling %d days\n", int(reliability.Window/(24*time.Hour)))
	shown, notShown := cutLeaderboard(rows)
	for i, r := range shown {
		if rl, ok := rel[r.Member]; ok {
			fmt.Printf("  %d. %s — %d  %s\n", i+1, r.Member, r.Released,
				formatReliability(rl))
			continue
		}
		fmt.Printf("  %d. %s — %d\n", i+1, r.Member, r.Released)
	}
	if notShown > 0 {
		fmt.Printf("not shown: %d members beyond the cut\n", notShown)
	}
	if len(shown) == 0 && notShown == 0 {
		fmt.Println("no members — the board is empty")
	}
	return 0
}

func formatReliability(rl reliabilityRowJSON) string {
	work := rl.Completed + rl.Interrupted
	if rl.UptimeBP == nil {
		if work == 0 {
			return "(never advertised)"
		}
		return fmt.Sprintf("(never advertised, %d of %d jobs interrupted)",
			rl.Interrupted, work)
	}
	if work == 0 {
		return fmt.Sprintf("(uptime %.2f%%, no jobs)",
			float64(*rl.UptimeBP)/100)
	}
	return fmt.Sprintf("(uptime %.2f%%, %d of %d jobs interrupted)",
		float64(*rl.UptimeBP)/100, rl.Interrupted, work)
}
