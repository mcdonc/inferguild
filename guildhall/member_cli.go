package main

// The founder's member CLI (#117): "guildhall member elevate" —
// the late-founder path. The guild may bring a member into the
// founding cohort late (an assembly decides; the founder types the
// decision as the reason), and the elevation lands in the ledger:
// the permanent mark on the member, the visible event carrying the
// rationale. A local file operation against the ledger store, like
// "guildhall token issue" against the member-tokens file — the running
// guildhall reads the same store and answers from it at the next
// eligibility check.

import (
	"fmt"
	"log/slog"
	"strconv"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

func runMemberElevate(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) != 1 {
		return usageErr(cmd)
	}
	name := args[0]
	store, _ := cmd.Flags().GetString("ledger")
	reason, _ := cmd.Flags().GetString("reason")
	if store == "" || reason == "" {
		return usageErr(cmd)
	}
	ctx := cmd.Context()
	s, err := ledger.Open(ctx, store)
	if err != nil {
		log.Error("guildhall: member elevate: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	if err := s.Elevate(ctx, name, reason); err != nil {
		log.Error("guildhall: member elevate", "err", err)
		return 1
	}
	log.Info("guildhall: the member is of the founding cohort — the mark "+
		"is permanent and the decision is in the ledger", "member", name)
	events, err := s.Events(ctx, name)
	if err == nil && len(events) > 0 {
		last := events[len(events)-1]
		log.Info("guildhall: ledger event", "kind", last.Kind,
			"member", last.Member, "detail", last.Detail)
	}
	return 0
}

func runMemberList(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) > 0 {
		return usageErr(cmd)
	}
	store, _ := cmd.Flags().GetString("ledger")
	if store == "" {
		return usageErr(cmd)
	}
	ctx := cmd.Context()
	s, err := ledger.Open(ctx, store)
	if err != nil {
		log.Error("guildhall: member list: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	members, err := s.Members(ctx)
	if err != nil {
		log.Error("guildhall: member list: reading members", "err", err)
		return 1
	}
	grants, err := s.Grants(ctx)
	if err != nil {
		log.Error("guildhall: member list: reading grants", "err", err)
		return 1
	}
	byName := make(map[string]*ledger.Invitation, len(grants))
	for i := range grants {
		byName[grants[i].Invitee] = &grants[i]
	}
	for _, m := range members {
		cohort := ""
		_, elevated, known, ferr := s.MemberFacts(ctx, m)
		if ferr != nil {
			log.Error("guildhall: member list: reading member facts",
				"member", m, "err", ferr)
			return 1
		}
		if known && elevated {
			cohort = "\tfounding cohort"
		}
		if g, ok := byName[m]; ok {
			vouched := g.Sponsor + " and " + g.Cosigner
			if g.Sponsor == g.Cosigner {
				vouched = g.Sponsor + " (the founder's own invitation)"
			}
			fmt.Printf("%s\tinvited by %s\taccepted %s%s\n",
				m, vouched, g.GrantedAt, cohort)
			continue
		}
		fmt.Printf("%s\tno attested invitation (founder mint or token issue)%s\n",
			m, cohort)
	}
	return 0
}

func runMemberSweepOptOut(
	cmd *cobra.Command, log *slog.Logger, args []string, optOut bool,
) int {
	verb := "opt-out"
	if !optOut {
		verb = "opt-in"
	}
	if len(args) != 1 {
		return usageErr(cmd)
	}
	name := args[0]
	store, _ := cmd.Flags().GetString("ledger")
	reason, _ := cmd.Flags().GetString("reason")
	if store == "" || reason == "" {
		return usageErr(cmd)
	}
	ctx := cmd.Context()
	s, err := ledger.Open(ctx, store)
	if err != nil {
		log.Error("guildhall: member decision: opening the ledger",
			"decision", verb, "err", err)
		return 1
	}
	defer s.Close()
	if optOut {
		err = s.SetSweepOptOut(ctx, name, reason)
	} else {
		err = s.ClearSweepOptOut(ctx, name, reason)
	}
	if err != nil {
		log.Error("guildhall: member decision", "decision", verb, "err", err)
		return 1
	}
	if optOut {
		log.Info("guildhall: the member is exempt from the surplus sweep — "+
			"the decision is in the ledger, and the sweep skips the member",
			"member", name)
	} else {
		log.Info("guildhall: the member contributes to the sweep again — "+
			"the decision is in the ledger", "member", name)
	}
	return 0
}

func runMemberDrawCap(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) != 2 {
		return usageErr(cmd)
	}
	name, capStr := args[0], args[1]
	store, _ := cmd.Flags().GetString("ledger")
	reason, _ := cmd.Flags().GetString("reason")
	if drawCapRefuses(name, capStr, store, reason) {
		return usageErr(cmd)
	}
	cap, err := strconv.ParseInt(capStr, 10, 64)
	if err != nil {
		log.Error("guildhall: member draw-cap: the cap is a whole number "+
			"of groats", "cap", capStr)
		return 2
	}
	ctx := cmd.Context()
	s, err := ledger.Open(ctx, store)
	if err != nil {
		log.Error("guildhall: member draw-cap: opening the ledger",
			"err", err)
		return 1
	}
	defer s.Close()
	if err := s.SetDrawCap(ctx, name, cap, reason); err != nil {
		log.Error("guildhall: member draw-cap", "err", err)
		return 1
	}
	if cap == 0 {
		log.Info("guildhall: the member is opted out of draws — the "+
			"decision is in the ledger", "member", name)
	} else {
		log.Info("guildhall: the member may draw groats per sweep "+
			"interval — the decision is in the ledger", "member", name,
			"cap", cap)
	}
	return 0
}

func drawCapRefuses(
	name, capStr, store, reason string,
) bool {
	return name == "" || capStr == "" ||
		store == "" || reason == ""
}

func runMemberDisable(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) != 1 {
		return usageErr(cmd)
	}
	name := args[0]
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	if ledgerPath == "" {
		return usageErr(cmd)
	}
	ctx := cmd.Context()
	store, err := ledger.Open(ctx, ledgerPath)
	if err != nil {
		log.Error("guildhall: member disable: opening the ledger",
			"err", err)
		return 1
	}
	defer store.Close()

	mt, ak, nt, st, err := store.DisableMember(ctx, name)
	if err != nil {
		log.Error("guildhall: member disable", "err", err)
		return 1
	}
	if mt == 0 && ak == 0 && nt == 0 && st == 0 {
		log.Error("guildhall: member disable: no member tokens, API keys, "+
			"linked nodes, or browser sessions — the name is unknown here, "+
			"or the member is already disabled", "member", name)
		return 1
	}
	log.Info("guildhall: member disabled", "member", name, "tokens", mt,
		"api_keys", ak, "nodes", nt, "sessions", st)
	if flat, err := credstore.CountMemberlessNodes(ctx, store); err != nil {
		log.Warn("guildhall: member disable: could not count the "+
			"memberless nodes — check them by hand if the phase-0 shape "+
			"ever held", "err", err)
	} else if flat > 0 {
		log.Info("guildhall: note — node credentials in the ledger carry "+
			"no member binding (the phase-0 shape); a disable cannot name "+
			"them. Revoke them by node id if they should go.", "count", flat)
	}
	fmt.Println("disabled — the credentials stop answering at the next request; " +
		"the ledger stands. The member's daemon discards its identity on its " +
		"next connect; a fresh one needs `guild attach`, and readmission " +
		"to the guild itself needs a new invitation.")
	return 0
}
