package main

// The box verb (#582): the common box's depth read over the hall's
// member API — the same number `guildhall box` prints from the
// ledger file, reached over HTTP instead. The route is member-
// gated: any member's token reads the club's own account's depth,
// the way any member reads the roster. The token resolves the way
// every member verb resolves it — typed, piped, or read from the
// config's token or tokenfile — never argv.

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"
)

func newBoxCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "box",
		Short: "the common box's depth — the club's account",
		Long: `box reads the common box's depth from the running hall — the
club's own account, fed by the surplus sweep and drawn down by
floor exhaustion. Any member's token reads it, the way any member
reads the roster: the depth is the guild's shared number, not a
secret, but it is not for the street either.`,
		GroupID: memberGroup,
		RunE:    wrap(runBox),
	}
	addMemberFlags(cmd)
	cmd.Flags().Bool("json", false, "print the hall's JSON verbatim")
	return cmd
}

func runBox(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberGet(log, cmd, args, "/box",
		func(body []byte) int {
			var reply boxReply
			if err := json.Unmarshal(body, &reply); err != nil {
				log.Error("guild: box: the hall's answer is not a "+
					"box depth", "err", err)
				return 1
			}
			fmt.Printf("the common box — %d groats\n", reply.Balance)
			return 0
		})
}

// boxReply mirrors the hall's GET /box shape (#582's wire) — the
// field `guild box` renders.
type boxReply struct {
	Balance int64 `json:"balance"`
}
