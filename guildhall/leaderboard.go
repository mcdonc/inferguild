package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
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
// unauthenticated, the phase-0 posture the lanes run on.
func mountLeaderboardRoute(
	mux *http.ServeMux, led *ledger.Store, s *memberSurface,
) {
	board := leaderboardHandler(led)
	if g := memberGateOf(s); g != nil {
		board = g(board)
	}
	mux.Handle("GET /leaderboard", board)
}

// leaderboardRowJSON is the board row's wire shape: the member
// and the groats they released over the window.
type leaderboardRowJSON struct {
	Member   string `json:"member"`
	Released int64  `json:"released"`
}

// leaderboardHandler serves GET /leaderboard (#267) — the guild's
// one board: groats released over the rolling window, the top
// places in ranking order, and how many members stand beyond the
// cut. The books stay open; this surface is their read. The
// window is the design's ninety days, not a setting — status is
// re-earned on the same clock for everyone.
func leaderboardHandler(led *ledger.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rows, err := led.Leaderboard(ledger.LeaderboardWindow, time.Now().UTC())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		shown, notShown := cutLeaderboard(rows)
		out := make([]leaderboardRowJSON, 0, len(shown))
		for _, r := range shown {
			out = append(out, leaderboardRowJSON{
				Member: r.Member, Released: r.Released,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"window_days": int(ledger.LeaderboardWindow / (24 * time.Hour)),
			"ranked":      out,
			"not_shown":   notShown,
		})
	})
}

// runLeaderboard is the `guildhall leaderboard` verb (#267): the
// board, read straight off a ledger file. A read verb like `box`
// — it opens the store, prints the board, and never writes. The
// daemon's GET /leaderboard serves the same list; this is the
// operator's offline copy.
func runLeaderboard(args []string) int {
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
		fmt.Fprintf(os.Stderr, "guildhall: leaderboard: %v\n", err)
		return 1
	}
	defer s.Close()
	rows, err := s.Leaderboard(ledger.LeaderboardWindow, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: leaderboard: %v\n", err)
		return 1
	}
	fmt.Printf("guildhall: the leaderboard — groats released, rolling %d days\n",
		int(ledger.LeaderboardWindow/(24*time.Hour)))
	shown, notShown := cutLeaderboard(rows)
	for i, r := range shown {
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

func usageLeaderboard() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall leaderboard [--ledger <path>]\n"+
			"       the board — groats released over the rolling window, "+
			"the top places in ranking order")
}
