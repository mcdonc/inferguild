package main

// The members verb (#509): the guild's roster from the member's
// own machine. `guild members` lists the guild's current members —
// the name and who vouched for each — through the hall's GET
// /members, an ordinary member call with the token resolved per act
// through memberToken. The roster is a read: visibility is not
// eligibility, and the verb gates nothing.

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/mcdonc/inferguild/internal/memberapi"
	"github.com/spf13/cobra"
)

func runMembers(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	return memberGet(log, cmd, args, "/members", func(body []byte) int {
		var r memberapi.MembersView
		if err := json.Unmarshal(body, &r); err != nil {
			log.Error("guild: members: the hall's answer is not a list",
				"err", err)
			return 1
		}
		printMembers(r)
		return 0
	})
}

func printMembers(r memberapi.MembersView) {
	if len(r.Members) == 0 {
		fmt.Println("members:  none")
		return
	}
	fmt.Printf("members:  %d\n", len(r.Members))
	for _, m := range r.Members {
		fmt.Printf("  %s\t%s\n", m.Name, provenanceOf(m))
	}
}

// provenanceOf renders one row's invitation word: the sponsor and
// the cosigner, the founder's own invitation when the two are the
// same name (the self-executing draft), or the no-attestation line
// for a member the chain never vouched in.
func provenanceOf(m memberapi.MemberRow) string {
	switch {
	case m.Sponsor == "" && m.Cosigner == "":
		return "no attested invitation (founder mint or token issue)"
	case m.Sponsor == m.Cosigner:
		return fmt.Sprintf(
			"invited by %s (the founder's own invitation)", m.Sponsor)
	default:
		return fmt.Sprintf("invited by %s and %s", m.Sponsor, m.Cosigner)
	}
}
