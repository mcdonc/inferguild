package main

// The founder's member CLI (#117): "guildhall member elevate" —
// the late-founder path. The guild may bring a member into the
// founding cohort late (an assembly decides; the founder types the
// decision as the reason), and the elevation lands in the ledger:
// the permanent mark on the member, the visible event carrying the
// rationale. A local file operation against the ledger store, like
// "guildhall key issue" against the keys file — the running
// guildhall reads the same store and answers from it at the next
// eligibility check.

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// runMember implements "guildhall member elevate" and
// "guildhall member list".
func runMember(args []string) int {
	if len(args) == 0 {
		usageMember()
		return 2
	}
	switch args[0] {
	case "elevate":
		return runMemberElevate(args[1:])
	case "list":
		return runMemberList(args[1:])
	default:
		usageMember()
		return 2
	}
}

func usageMember() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall member elevate <name> --reason \"<assembly decision>\" "+
			"--ledger <path>\n"+
			"       guildhall member list --ledger <path>")
}

// runMemberElevate records the founding-cohort mark and its
// assembly rationale in one ledger write. The mark is permanent:
// the store refuses a second elevation, and the message says so.
func runMemberElevate(args []string) int {
	fs := flag.NewFlagSet("guildhall member elevate", flag.ContinueOnError)
	store := fs.String("ledger", "", "path to the ledger store (required)")
	reason := fs.String("reason", "",
		"the assembly's decision, recorded verbatim (required)")
	fs.Usage = usageMember
	rest := args
	var name string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if name == "" && fs.NArg() == 1 {
		name = fs.Arg(0)
	}
	if name == "" || *store == "" || *reason == "" {
		usageMember()
		return 2
	}
	s, err := ledger.Open(*store)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member elevate: %v\n", err)
		return 1
	}
	defer s.Close()
	if err := s.Elevate(name, *reason); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member elevate: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr,
		"guildhall: %s is of the founding cohort — the mark is permanent and "+
			"the decision is in the ledger\n",
		name)
	events, err := s.Events(name)
	if err == nil && len(events) > 0 {
		last := events[len(events)-1]
		fmt.Fprintf(os.Stderr, "ledger: %s %s — %s\n", last.Kind, last.Member,
			last.Detail)
	}
	return 0
}

// runMemberList prints the members with their sponsor/cosigner
// provenance (#120): one line per member, the attestation chain's
// word beside each name that came in through an invitation. The
// founder and the key-issue'd members have no grant row — their
// line says so, because that absence is the fact (the trust root
// mints unilaterally; everyone else answered to two signatures).
func runMemberList(args []string) int {
	fs := flag.NewFlagSet("guildhall member list", flag.ContinueOnError)
	store := fs.String("ledger", "", "path to the ledger store (required)")
	fs.Usage = usageMember
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *store == "" {
		usageMember()
		return 2
	}
	s, err := ledger.Open(*store)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member list: %v\n", err)
		return 1
	}
	defer s.Close()
	members, err := s.Members()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member list: %v\n", err)
		return 1
	}
	grants, err := s.Grants()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member list: %v\n", err)
		return 1
	}
	byName := make(map[string]*ledger.Invitation, len(grants))
	for i := range grants {
		byName[grants[i].Invitee] = &grants[i]
	}
	for _, m := range members {
		if g, ok := byName[m]; ok {
			vouched := g.Sponsor + " and " + g.Cosigner
			if g.Sponsor == g.Cosigner {
				vouched = g.Sponsor + " (the founder's own invitation)"
			}
			fmt.Printf("%s\tinvited by %s\taccepted %s\n",
				m, vouched, g.GrantedAt)
			continue
		}
		fmt.Printf("%s\tno attested invitation (founder mint or key issue)\n", m)
	}
	return 0
}
