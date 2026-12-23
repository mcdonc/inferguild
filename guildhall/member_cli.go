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
	case "floor":
		return runMemberFloor(args[1:])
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
			"       guildhall member floor <name> --groats <n> --ledger <path>\n"+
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

// runMemberFloor records a member's floor — the assembly's number
// (#261). Before this verb the only way to set a floor was raw SQL.
// It is the same shape as elevate: the founder types the assembly's
// decision and it lands in the ledger. The floor is zero or negative;
// the store refuses a floor above zero and a floor on a ghost member.
func runMemberFloor(args []string) int {
	fs := flag.NewFlagSet("guildhall member floor", flag.ContinueOnError)
	store := fs.String("ledger", "", "path to the ledger store (required)")
	groats := fs.Int64("groats", 0,
		"the member's floor in groats, zero or negative (required)")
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
	// --groats defaults to 0, but 0 is a legal floor, so the flag must
	// be present rather than merely zero — Visit sees what was set.
	groatsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "groats" {
			groatsSet = true
		}
	})
	if name == "" || *store == "" || !groatsSet {
		usageMember()
		return 2
	}
	s, err := ledger.Open(*store)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member floor: %v\n", err)
		return 1
	}
	defer s.Close()
	if err := s.SetFloor(name, *groats); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: member floor: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr,
		"guildhall: %s's floor is now %d groats — the gate reads it at the "+
			"next request\n", name, *groats)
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
		line := ""
		if g, ok := byName[m]; ok {
			vouched := g.Sponsor + " and " + g.Cosigner
			if g.Sponsor == g.Cosigner {
				vouched = g.Sponsor + " (the founder's own invitation)"
			}
			line = fmt.Sprintf("%s\tinvited by %s\taccepted %s",
				m, vouched, g.GrantedAt)
		} else {
			line = fmt.Sprintf(
				"%s\tno attested invitation (founder mint or token issue)", m)
		}
		// The floor gate flags a rejected member (#261); the flag is
		// the founder's cue that this member needs a decision — move
		// the floor with `member floor`, which clears it, or draw from
		// the box by hand.
		events, err := s.Events(m)
		if err != nil {
			fmt.Fprintf(os.Stderr,
				"guildhall: member list: events for %s: %v\n", m, err)
		} else if len(events) > 0 &&
			events[len(events)-1].Kind == ledger.EventFloorExhausted {
			line += "\t⚠ floor exhausted (flagged for assembly review)"
		}
		fmt.Println(line)
	}
	return 0
}

// The founder holds no plaintext to revoke by — the mints print
// once, to the member — so the sweep selects on the member name
// the ledger records beside each hash. The cut lands at the next
// request with no restart. The rest of the ledger stands: the
// balance, the floor, and the history.
//
// The node half has a shape the message must tell: a daemon whose
// node token vanished auth-fails its next hello, clears its
// credentials, and refuses — the device flow that once re-entered
// is retired (#242). Readmission is the gate that already exists:
// the member mints a fresh identity with `guild attach`, and
// rejoining the guild itself needs a new invitation — a swept
// member token has no way back except one.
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
	if flat, err := credstore.CountMemberlessNodes(store); err != nil {
		fmt.Fprintf(os.Stderr,
			"guildhall: member disable: could not count the memberless nodes "+
				"(%v) — check them by hand if the phase-0 shape ever held\n", err)
	} else if flat > 0 {
		fmt.Fprintf(os.Stderr,
			"guildhall: note — %d node credential(s) in the ledger carry no "+
				"member binding (the phase-0 shape); a disable cannot name "+
				"them. Revoke them by node id if they should go.\n",
			flat)
	}
	fmt.Println("disabled — the credentials stop answering at the next request; " +
		"the ledger stands. The member's daemon discards its identity on its " +
		"next connect; a fresh one needs `guild attach`, and readmission " +
		"to the guild itself needs a new invitation.")
	return 0
}
