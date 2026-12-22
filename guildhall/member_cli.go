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

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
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
func runMemberDisable(args []string) int {
	fs := flag.NewFlagSet("guildhall member disable", flag.ContinueOnError)
	memberTokens := fs.String(
		"member-tokens",
		"dev/member-tokens.json",
		"path to the member-tokens file",
	)
	apiKeys := fs.String(
		"api-keys",
		"dev/api-keys.json",
		"path to the api-keys file",
	)
	tokens := fs.String(
		"tokens",
		"dev/tokens.json",
		"path to the node-tokens file",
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
	if name == "" {
		usageMember()
		return 2
	}

	// Each store sweeps independently and its count stands alone; a
	// member with no apps sweeps zero tokens, and that is an honest
	// number, not a failure. A store the founder cannot open is a
	// hard stop — a wrong path must not half-succeed as a full one —
	// and the failure names what already moved, because the earlier
	// stores did.
	steps := []struct {
		label string
		run   func() (int, error)
	}{
		{"member token", func() (int, error) {
			return sweepMemberTokens(*memberTokens, name)
		}},
		{"API key", func() (int, error) {
			return sweepAPIKeys(*apiKeys, name)
		}},
		{"linked node", func() (int, error) { return sweepNodes(*tokens, name) }},
	}
	counts := make([]int, len(steps))
	total := 0
	for i, st := range steps {
		n, err := st.run()
		if err != nil {
			fmt.Fprintf(os.Stderr,
				"guildhall: member disable: %s: %v (already swept: "+
					"%d member token(s), %d API key(s), %d linked node(s))\n",
				st.label, err, counts[0], counts[1], counts[2])
			return 1
		}
		counts[i] = n
		total += n
	}

	if total == 0 {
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
		name, counts[0], counts[1], counts[2])
	// The founder should know about memberless entries: a phase-0
	// flat node names no member, so no sweep can reach it, and no
	// CLI verb revokes by node id — only a hand edit does.
	flat := flatNodes(*tokens)
	if flat > 0 {
		fmt.Fprintf(os.Stderr,
			"guildhall: note — %d node credential(s) in %s carry no member "+
				"binding (the phase-0 shape); a disable cannot name them. "+
				"Remove them by hand if they should go.\n",
			flat, *tokens)
	}
	fmt.Println("disabled — the credentials stop answering at the next request; " +
		"the ledger stands. The member's daemon lands in link.pending on its " +
		"next connect; a request left unapproved dies on its own, and " +
		"readmission to the guild itself needs a new invitation.")
	return 0
}

// flatNodes counts the tokens file's memberless entries: the
// phase-0 shape a sweep cannot attribute.
func flatNodes(path string) int {
	store, err := identity.OpenFile(path)
	if err != nil {
		return 0
	}
	bindings, err := store.List()
	if err != nil {
		return 0
	}
	n := 0
	for _, b := range bindings {
		if b.Member == "" {
			n++
		}
	}
	return n
}

// sweepMemberTokens opens the member-tokens file and sweeps one
// member's tokens: the
// disable verb's first step (sweepAPIKeys and sweepNodes hold the
// same shape for their stores).
func sweepMemberTokens(path, member string) (int, error) {
	store, err := membertoken.OpenFile(path)
	if err != nil {
		return 0, err
	}
	return store.RevokeMember(member)
}

// sweepAPIKeys opens the api-keys file and sweeps one member's
// tokens.
func sweepAPIKeys(path, member string) (int, error) {
	store, err := apikey.OpenFile(path)
	if err != nil {
		return 0, err
	}
	return store.RevokeMember(member)
}

// sweepNodes opens the node-tokens file and sweeps one member's
// linked nodes.
func sweepNodes(path, member string) (int, error) {
	store, err := identity.OpenFile(path)
	if err != nil {
		return 0, err
	}
	return store.RevokeMember(member)
}
