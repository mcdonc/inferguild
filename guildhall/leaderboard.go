package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
)

// leaderboardShown is how many places the board displays (#267):
// the top ten. The cut keeps the board readable as the guild
// grows, and it is what lets a weak place age off — members who
// join and release overtake the bottom of the list, and the
// overtaken fall beyond the cut. Early on the guild is small, the
// list runs short, and last places show; that is honest, and it
// cures itself as members join.
const leaderboardShown = 10

// cutLeaderboard makes the board's one cut (#267): the top
// leaderboardShown rows in ranking order, and a count of the
// members beyond it. The board shows the top; the rest are not
// displayed, only counted. The ledger still returns the whole
// board, so a later surface (reputation, the router's
// tie-breaks) can read past the cut.
func cutLeaderboard(
	rows []ledger.LeaderboardRow,
) (shown []ledger.LeaderboardRow, notShown int) {
	if len(rows) > leaderboardShown {
		return rows[:leaderboardShown], len(rows) - leaderboardShown
	}
	return rows, 0
}

// mountLeaderboardRoute wires the board's route (#267): the
// handler over the ledger, behind the member-token gate — the
// board is the members' read. A nil surface (no member-token
// store, the dev loop's --auth=false) leaves the route
// unauthenticated, the phase-0 posture the lanes run on. The node
// store binds nodes to members (#270's side column reads it).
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

// reliabilityByMember is the side column's one read (#270), shared
// by the route and the verb: the window's buckets and the node
// bindings, summed per member. The buckets are the ledger's — the
// tracker flushes them on its cadence, so the board reads at most a
// flush behind the live measure. A member's column sums across the
// member's nodes: of the capacity the member advertised, how much
// was really on offer, and how much work the nodes' session ends
// cut. Unbound nodes belong to no member and sum nowhere.
func reliabilityByMember(
	led *ledger.Store, nodes identity.Store, now time.Time,
) (map[string]reliabilityRowJSON, error) {
	buckets, err := led.ReliabilityLoad(now.Add(-reliability.Window))
	if err != nil {
		return nil, err
	}
	bindings, err := nodes.List()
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

// leaderboardHandler serves GET /leaderboard (#267) — the guild's
// one board: groats released over the rolling window, the top
// places in ranking order, how many members stand beyond the cut,
// and the reliability side column (#270) beside each. The books stay
// open; this surface is their read. The groats window is the design's
// ninety days, not a setting — status is re-earned on the same clock
// for everyone. The commitment window is its own (#270): a month of
// evidence answers whether the ad was kept.
func leaderboardHandler(
	led *ledger.Store, nodes identity.Store,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		now := time.Now().UTC()
		rows, err := led.Leaderboard(ledger.LeaderboardWindow, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		rel, err := reliabilityByMember(led, nodes, now)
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

// runLeaderboard is the `guildhall leaderboard` verb (#267): the
// board, read straight off a ledger file. A read verb like `box`
// — it opens the store, prints the board, and never writes. The
// reliability side column (#270) rides the same read: the ledger's
// buckets and the node bindings, summed per member.
func runLeaderboard(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall leaderboard", flag.ContinueOnError)
	ledgerPath := fs.String(
		"ledger",
		"",
		"path to the ledger store (required)",
	)
	fs.Usage = usageLeaderboard
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *ledgerPath == "" {
		usageLeaderboard()
		return 2
	}
	s, err := ledger.Open(*ledgerPath)
	if err != nil {
		log.Error("guildhall: leaderboard: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	now := time.Now().UTC()
	rows, err := s.Leaderboard(ledger.LeaderboardWindow, now)
	if err != nil {
		log.Error("guildhall: leaderboard: reading the board", "err", err)
		return 1
	}
	rel, err := reliabilityByMember(s, credstore.NewNodeTokens(s), now)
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

// formatReliability is the side column's printed shape: the uptime
// in percent, and the interrupted share of the jobs the member's
// nodes finished. A member whose nodes never advertised has no
// denominator — "never advertised", not a zero — but any job counts
// still print, matching the JSON that carries them beside the null
// uptime.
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

func usageLeaderboard() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall leaderboard [--ledger <path>]\n"+
			"       the board — groats released over the rolling window, "+
			"the top places in ranking order")
}
