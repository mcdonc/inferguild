package main

// The founder's box verb (#264): "guildhall box" — the depth of the
// common box, the club's own account. A box that keeps growing is the
// sign that supply outruns demand (DESIGN), so the founder reads the
// depth at assembly night with the books open; the economy-health
// metrics read it later from the same projection.

import (
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// runBox implements "guildhall box": one read, the box's balance. The
// box is a member row like any other (#264), so its depth is the
// plain journal projection — no special read, no stored number.
func runBox(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall box", flag.ContinueOnError)
	ledgerPath := fs.String(
		"ledger",
		"",
		"path to the ledger store (required)",
	)
	fs.Usage = usageBox
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *ledgerPath == "" {
		usageBox()
		return 2
	}
	s, err := ledger.Open(*ledgerPath)
	if err != nil {
		log.Error("guildhall: box: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	bal, err := s.Balance(ledger.BoxMember)
	if err != nil {
		log.Error("guildhall: box: reading the balance", "err", err)
		return 1
	}
	fmt.Printf("guildhall: the common box — %d groats\n", bal)
	return 0
}

func usageBox() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall box [--ledger <path>]\n"+
			"       the depth of the common box — the club's own account's balance")
}
