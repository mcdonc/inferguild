package main

// The founder's box verb (#264): "guildhall box" — the depth of the
// common box, the club's own account. A box that keeps growing is the
// sign that supply outruns demand (DESIGN), so the founder reads the
// depth at assembly night with the books open; the economy-health
// metrics read it later from the same projection.

import (
	"fmt"
	"log/slog"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

func runBox(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) > 0 {
		return usageErr(cmd)
	}
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	if ledgerPath == "" {
		return usageErr(cmd)
	}
	ctx := cmd.Context()
	s, err := ledger.Open(ctx, ledgerPath)
	if err != nil {
		log.Error("guildhall: box: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	bal, err := s.Balance(ctx, ledger.BoxMember)
	if err != nil {
		log.Error("guildhall: box: reading the balance", "err", err)
		return 1
	}
	fmt.Printf("guildhall: the common box — %d groats\n", bal)
	return 0
}
