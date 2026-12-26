package main

// The founder's review queue (#339): "guildhall flagged" — the jobs
// the plausibility check marked too fast. #336 stopped voiding that
// credit: a flagged job pays the operator and leaves a member event.
// The queue is where the founder reads those jobs and decides which,
// if any, to reverse by hand with "guildhall reverse".
//
// A ledger written before #336 is the exception: its flagged rows
// carry voided credit — a burn already taken — and the reversal
// refuses them.

import (
	"fmt"
	"log/slog"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

// runFlagged implements "guildhall flagged": one read, the flagged
// jobs, oldest first. The credit posted as earned for each — the
// queue is a conversation to open, not a loss already taken. The
// pre-#336 ledger is the exception: its flagged rows are voided
// burns, and the reversal refuses them.
func runFlagged(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	if ledgerPath == "" {
		_ = cmd.Usage()
		return 2
	}
	s, err := ledger.Open(ledgerPath)
	if err != nil {
		log.Error("guildhall: flagged: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	jobs, err := s.FlaggedJobs()
	if err != nil {
		log.Error("guildhall: flagged: reading the queue", "err", err)
		return 1
	}
	if len(jobs) == 0 {
		fmt.Println("guildhall: no flagged jobs")
		return 0
	}
	noun := "jobs"
	if len(jobs) == 1 {
		noun = "job"
	}
	fmt.Printf("guildhall: %d flagged %s\n", len(jobs), noun)
	for _, j := range jobs {
		fmt.Printf(
			"  %s  %s  node=%s  member=%s  out=%d  %s\n",
			j.Job, j.Model, j.Node, j.Member, j.Output, j.Created,
		)
	}
	return 0
}
