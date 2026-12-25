package main

// The leaderboard verb (#285): the member-side read of the guild's
// one board (#267). The hall serves GET /leaderboard behind the
// member-token gate; this verb is the member's way to it, the same
// shape as `guild tab` — the token typed, piped, or read from the
// config's token or tokenfile, never argv.

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"
)

// runLeaderboard implements `guild leaderboard`: the board, read
// from the hall — the members ranked by groats released over the
// rolling window, the top places in ranking order, and the count of
// members beyond the cut. --json renders the hall's answer verbatim
// for scripts.
func runLeaderboard(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberGet(log, cmd, args, "/leaderboard",
		func(body []byte) int {
			var board leaderboardReply
			if err := json.Unmarshal(body, &board); err != nil {
				log.Error("guild: leaderboard: the hall's answer is not a "+
					"board", "err", err)
				return 1
			}
			printLeaderboard(board)
			return 0
		})
}

// leaderboardReply mirrors the hall's GET /leaderboard shape (#267's
// wire) — the fields `guild leaderboard` renders.
type leaderboardReply struct {
	WindowDays int `json:"window_days"`
	Ranked     []struct {
		Member   string `json:"member"`
		Released int64  `json:"released"`
	} `json:"ranked"`
	NotShown int `json:"not_shown"`
}

// printLeaderboard draws the board: the window first, then the
// ranked rows, and the count beyond the cut — honest when empty.
func printLeaderboard(b leaderboardReply) {
	fmt.Printf("the leaderboard — groats released, rolling %d days\n",
		b.WindowDays)
	if len(b.Ranked) == 0 {
		fmt.Println("no members — the board is empty")
		return
	}
	for i, r := range b.Ranked {
		fmt.Printf("  %d. %s — %d groats\n", i+1, r.Member, r.Released)
	}
	if b.NotShown > 0 {
		fmt.Printf("not shown: %d members beyond the cut\n", b.NotShown)
	}
}
