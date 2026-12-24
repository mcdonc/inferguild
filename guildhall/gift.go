package main

// The founder's gift verb (#263): "guildhall gift FROM TO AMOUNT" —
// one journal entry moves groats between members, the giver's floor
// checked in the same transaction. Run at assembly night with the
// books open: the entry, the note, and both new balances print.
//
// Selling groats for cash is not a gift; no code enforces that —
// the entry's visibility does (DESIGN: "Gifts keep that line. Sales
// break it.").

import (
	"fmt"
	"log/slog"
	"strconv"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

// runGift implements "guildhall gift": the positionals are the
// gift's shape — from, to, amount — and cobra's parser takes the
// flags wherever they sit.
func runGift(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) != 3 {
		_ = cmd.Usage()
		return 2
	}
	from, to, amount := args[0], args[1], args[2]
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	note, _ := cmd.Flags().GetString("note")
	floorDefault, _ := cmd.Flags().GetInt64("floor")
	if ledgerPath == "" {
		_ = cmd.Usage()
		return 2
	}
	groats, err := strconv.ParseInt(amount, 10, 64)
	if err != nil || groats <= 0 {
		log.Error("guildhall: gift: the amount is not a positive number "+
			"of groats", "amount", amount)
		return 2
	}
	s, err := ledger.Open(ledgerPath)
	if err != nil {
		log.Error("guildhall: gift: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	id, err := s.Gift(from, to, groats, note, floorDefault)
	if err != nil {
		log.Error("guildhall: gift", "err", err)
		return 1
	}
	// The books open: the entry, the gift, and both new balances.
	fmt.Printf("guildhall: gift recorded — entry %d\n", id)
	line := fmt.Sprintf("  %s → %s: %d groats", from, to, groats)
	if note != "" {
		line += fmt.Sprintf(" (%q)", note)
	}
	fmt.Println(line)
	// The balance lines are a best-effort echo: the entry is
	// committed and printed, so a failed read here reports itself
	// without turning the committed gift into a failure.
	for _, m := range []string{from, to} {
		bal, err := s.Balance(m)
		if err != nil {
			log.Warn("guildhall: gift: the balance read failed — the gift "+
				"is committed", "member", m, "err", err)
			continue
		}
		fmt.Printf("  %s balance: %d groats\n", m, bal)
	}
	return 0
}
