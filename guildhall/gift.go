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
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// runGift implements "guildhall gift". The positionals are the
// gift's shape — from, to, amount — and everything flag-shaped is
// parsed after them; a flag before the first positional also works,
// because flag.Parse stops at the first non-flag word and the words
// after it are the rest of the positionals.
func runGift(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall gift", flag.ContinueOnError)
	ledgerPath := fs.String(
		"ledger",
		"",
		"path to the ledger store (required)",
	)
	note := fs.String(
		"note",
		"",
		"one-line note for the journal entry",
	)
	floorDefault := fs.Int64(
		"floor",
		-100,
		"the floor for a giver without a floors row — the assembly's "+
			"number, matching the daemon's --floor; ≤ 0",
	)
	fs.Usage = usageGift
	rest := args
	var pos []string
	for len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		pos = append(pos, rest[0])
		rest = rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	pos = append(pos, fs.Args()...)
	if len(pos) != 3 || *ledgerPath == "" {
		usageGift()
		return 2
	}
	from, to, amount := pos[0], pos[1], pos[2]
	groats, err := strconv.ParseInt(amount, 10, 64)
	if err != nil || groats <= 0 {
		log.Error("guildhall: gift: the amount is not a positive number "+
			"of groats", "amount", amount)
		return 2
	}
	s, err := ledger.Open(*ledgerPath)
	if err != nil {
		log.Error("guildhall: gift: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	id, err := s.Gift(from, to, groats, *note, *floorDefault)
	if err != nil {
		log.Error("guildhall: gift", "err", err)
		return 1
	}
	// The books open: the entry, the gift, and both new balances.
	fmt.Printf("guildhall: gift recorded — entry %d\n", id)
	line := fmt.Sprintf("  %s → %s: %d groats", from, to, groats)
	if *note != "" {
		line += fmt.Sprintf(" (%q)", *note)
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

func usageGift() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall gift <from> <to> <amount> [--note \"...\"] "+
			"[--ledger <path>]\n"+
			"       a gift moves groats between members — one journal "+
			"entry, the giver's floor checked")
}
