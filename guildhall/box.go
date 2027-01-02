package main

// The founder's box verb (#264): "guildhall box" — the depth of the
// common box, the club's own account. A box that keeps growing is the
// sign that supply outruns demand (DESIGN), so the founder reads the
// depth at assembly night with the books open; the economy-health
// metrics read it later from the same projection.
//
// The member route (#582) is the same read over HTTP: GET /box,
// mounted on the member surface behind the member gate. Any member
// reads it — the depth is the guild's shared number, not a secret,
// but it is not for the street either — and the sweep log cannot
// reconstruct it: draws debit the box and gifts can credit it, and
// the log carries neither.

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberapi"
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

// boxHandler serves GET /box (#582): the common box's depth on the
// member surface, the same Balance read the CLI verb performs. The
// member gate answers any member's token; the caller's own name
// rides only the log line, the way the roster's read does. The
// fault arm is the member surface's fixed sentence with the store's
// words logged, the roster's posture.
func (s *memberSurface) boxHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	bal, err := s.led.Balance(req.Context(), ledger.BoxMember)
	if err != nil {
		s.log.Error("box depth failed", "member", member, "err", err)
		http.Error(w, "the depth failed — try again",
			http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, memberapi.Box{Balance: bal})
}
