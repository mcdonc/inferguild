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
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// runMember implements "guildhall member elevate", "guildhall
// member list", and "guildhall member disable" (#186).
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
	case "disable":
		return runMemberDisable(args[1:])
	default:
		usageMember()
		return 2
	}
}

func usageMember() {
	fmt.Fprintln(os.Stderr,
		"usage: guildhall member elevate <name> --reason \"<assembly decision>\" "+
			"--ledger <path>\n"+
			"       guildhall member list --ledger <path>\n"+
			"       guildhall member disable <name> [--member-tokens FILE] "+
			"[--api-keys FILE] [--tokens FILE]")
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
		fmt.Printf("%s\tno attested invitation (founder mint or token issue)\n", m)
	}
	return 0
}

// runMemberDisable sweeps one member out of the three credential
// stores (#186): the member-token file (the account root — the mint
// and every member act dies), the api-keys file (the apps'
// credentials die), and the node-tokens file (the linked machine's
// credential dies). The founder holds no plaintext to revoke by —
// the mints print once, to the member — so the sweep selects on the
// member name each store records beside its hashes. The stores
// re-read their files on every lookup, so the cut lands at the next
// request with no restart. The ledger is untouched: the balance,
// the floor, and the history stand.
//
// The node half has a shape the message must tell: a daemon whose
// node token vanished auth-fails its next hello, clears its
// credentials, and falls back to the link flow — link.pending, the
// founder's approval queue. Readmission is the gate that already
// exists: a request left unapproved dies on its own, and rejoining
// the guild itself needs a new invitation — a swept member token has
// no way back except one.
//
// A member unknown to all three stores is a refused disable, not a
// silent success: the name is probably a typo.
// runMemberDisable is the founder's sweep (#186, #232): one act,
// one transaction across the ledger's three credential tables. The
// pre-#232 verb took one file flag per store and could half-succeed
// between them; the counts now come out of a single transaction,
// and a member with nothing to sweep answers zeros, not an error.
func runMemberDisable(args []string) int {
	fs := flag.NewFlagSet("guildhall member disable", flag.ContinueOnError)
	ledgerPath := fs.String(
		"ledger",
		"",
		"path to the ledger store (required)",
	)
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
	if name == "" || *ledgerPath == "" {
		usageMember()
		return 2
	}
	store, err := ledger.Open(*ledgerPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member disable: %v\n", err)
		return 1
	}
	defer store.Close()

	mt, ak, nt, err := store.DisableMember(name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member disable: %v\n", err)
		return 1
	}
	if mt == 0 && ak == 0 && nt == 0 {
		fmt.Fprintf(os.Stderr,
			"guildhall: member disable: no member tokens, API keys, or linked nodes "+
				"for %s — the name is unknown here, or the member is "+
				"already disabled\n",
			name)
		return 1
	}
	fmt.Fprintf(os.Stderr,
		"guildhall: disabled %s — %d member token(s), %d API key(s), "+
			"%d linked node(s)\n",
		name, mt, ak, nt)
	if flat, err := credstore.CountMemberlessNodes(store); err == nil &&
		flat > 0 {
		fmt.Fprintf(os.Stderr,
			"guildhall: note — %d node credential(s) in the ledger carry no "+
				"member binding (the phase-0 shape); a disable cannot name "+
				"them. Revoke them by node id if they should go.\n",
			flat)
	}
	fmt.Println("disabled — the credentials stop answering at the next request; " +
		"the ledger stands. The member's daemon lands in link.pending on its " +
		"next connect; a request left unapproved dies on its own, and " +
		"readmission to the guild itself needs a new invitation.")
	return 0
}
