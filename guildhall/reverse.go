package main

// The founder's reversal verb (#339): "guildhall reverse JOB" — the
// undo for a flagged job judged illegitimate on review. The
// compensating entry returns the credit to the requester and takes
// it from the operator; both balances go back to where they stood
// before the job, and the total is unchanged. It is a refund, not a
// burn. Two classes are refused: a voided original (a pre-#336
// burn — there is nothing to refund) and a non-spend entry (not
// metered work). The ledger's docstring names both.

import (
	"fmt"
	"log/slog"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

// runReverse implements "guildhall reverse": the one positional is
// the job id to unwind. The journal's per-job index is the once-gate
// — reversing the same job twice is refused, not double-counted.
func runReverse(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) != 1 {
		_ = cmd.Usage()
		return 2
	}
	job := args[0]
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	if ledgerPath == "" {
		_ = cmd.Usage()
		return 2
	}
	s, err := ledger.Open(ledgerPath)
	if err != nil {
		log.Error("guildhall: reverse: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	id, err := s.Reverse(job)
	if err != nil {
		log.Error("guildhall: reverse", "err", err)
		return 1
	}
	fmt.Printf("guildhall: reversal recorded — entry %d\n", id)
	return 0
}
