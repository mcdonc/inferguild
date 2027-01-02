package main

// The founder's local member acts: "guildhall member list" and
// "guildhall member disable" — the two that stay local (#580).
// List reads the ledger's provenance for the founder's eye;
// disable is the emergency credential sweep, and it stays a local
// file operation so it keeps working with the hall down — urgency
// never depends on the server. The deliberative governance acts
// (elevate, opt-out, opt-in, draw-cap, and gift) moved to the
// guild command's API routes (#580): one way to do each act, and
// the story is to bring the hall up first.

import (
	"fmt"
	"log/slog"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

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
