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
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// runMember implements "guildhall member elevate", "guildhall
// member list", "guildhall member disable", the sweep's
// exemption verbs (#265), and the draw cap (#266).
func runMember(log *slog.Logger, args []string) int {
	if len(args) == 0 {
		usageMember()
		return 2
	}
	switch args[0] {
	case "elevate":
		return runMemberElevate(log, args[1:])
	case "list":
		return runMemberList(log, args[1:])
	case "disable":
		return runMemberDisable(log, args[1:])
	case "opt-out":
		return runMemberSweepOptOut(log, args[1:], true)
	case "opt-in":
		return runMemberSweepOptOut(log, args[1:], false)
	case "draw-cap":
		return runMemberDrawCap(log, args[1:])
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
			"[--api-keys FILE] [--tokens FILE]\n"+
			"       guildhall member opt-out <name> --reason \"<assembly decision>\" "+
			"--ledger <path>   (exempt from the surplus sweep, #265)\n"+
			"       guildhall member opt-in <name> --reason \"<assembly decision>\" "+
			"--ledger <path>    (end the exemption, #265)\n"+
			"       guildhall member draw-cap <name> <cap> --reason \"<assembly "+
			"decision>\" --ledger <path>   (the per-cycle draw cap, #266)")
}

// runMemberElevate records the founding-cohort mark and its
// assembly rationale in one ledger write. The mark is permanent:
// the store refuses a second elevation, and the message says so.
func runMemberElevate(log *slog.Logger, args []string) int {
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
		log.Error("guildhall: member elevate: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	if err := s.Elevate(name, *reason); err != nil {
		log.Error("guildhall: member elevate", "err", err)
		return 1
	}
	log.Info("guildhall: the member is of the founding cohort — the mark "+
		"is permanent and the decision is in the ledger", "member", name)
	events, err := s.Events(name)
	if err == nil && len(events) > 0 {
		last := events[len(events)-1]
		log.Info("guildhall: ledger event", "kind", last.Kind,
			"member", last.Member, "detail", last.Detail)
	}
	return 0
}

// runMemberList prints the members with their sponsor/cosigner
// provenance (#120): one line per member, the attestation chain's
// word beside each name that came in through an invitation. The
// founder and the key-issue'd members have no grant row — their
// line says so, because that absence is the fact (the trust root
// mints unilaterally; everyone else answered to two signatures).
func runMemberList(log *slog.Logger, args []string) int {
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
		log.Error("guildhall: member list: opening the ledger", "err", err)
		return 1
	}
	defer s.Close()
	members, err := s.Members()
	if err != nil {
		log.Error("guildhall: member list: reading members", "err", err)
		return 1
	}
	grants, err := s.Grants()
	if err != nil {
		log.Error("guildhall: member list: reading grants", "err", err)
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

// runMemberSweepOptOut records the assembly's sweep decision (#265):
// opt-out exempts the member from the surplus sweep, opt-in ends the
// exemption. The decision is the record — the reason rides
// member_events beside the state the sweep reads, the way the
// elevation's rationale rides beside the mark. The default
// contributes: a member with no decision recorded is swept like any
// other.
func runMemberSweepOptOut(
	log *slog.Logger,
	args []string,
	optOut bool,
) int {
	verb := "opt-out"
	if !optOut {
		verb = "opt-in"
	}
	fs := flag.NewFlagSet("guildhall member "+verb, flag.ContinueOnError)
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
	// A stray word is a refusal, not a silent ignore: the verb
	// names one member, and the sweep's decisions are per member.
	stray := fs.NArg()
	if name == "" && stray == 1 {
		name = fs.Arg(0)
		stray = 0
	}
	if name == "" || stray > 0 || *store == "" || *reason == "" {
		usageMember()
		return 2
	}
	s, err := ledger.Open(*store)
	if err != nil {
		log.Error("guildhall: member decision: opening the ledger",
			"decision", verb, "err", err)
		return 1
	}
	defer s.Close()
	if optOut {
		err = s.SetSweepOptOut(name, *reason)
	} else {
		err = s.ClearSweepOptOut(name, *reason)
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

// runMemberDrawCap records the assembly's draw decision (#266): the
// cap a member may draw from the common box per sweep interval. A
// cap of zero opts the member out — the draw draws nothing for them.
// The decision is the record: the reason rides member_events beside
// the state the draw reads, the way the sweep's exemption does.
func runMemberDrawCap(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall member draw-cap", flag.ContinueOnError)
	store := fs.String("ledger", "", "path to the ledger store (required)")
	reason := fs.String("reason", "",
		"the assembly's decision, recorded verbatim (required)")
	fs.Usage = usageMember
	rest := args
	var name, capStr string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		capStr, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	// A stray word is a refusal, not a silent ignore: the verb names
	// one member and one cap. The member and the cap may also follow
	// the flags.
	stray := fs.NArg()
	if name == "" && stray >= 2 {
		name = fs.Arg(0)
		capStr = fs.Arg(1)
		stray -= 2
	}
	if drawCapRefuses(name, capStr, stray, *store, *reason) {
		usageMember()
		return 2
	}
	cap, err := strconv.ParseInt(capStr, 10, 64)
	if err != nil {
		log.Error("guildhall: member draw-cap: the cap is a whole number "+
			"of groats", "cap", capStr)
		return 2
	}
	s, err := ledger.Open(*store)
	if err != nil {
		log.Error("guildhall: member draw-cap: opening the ledger",
			"err", err)
		return 1
	}
	defer s.Close()
	if err := s.SetDrawCap(name, cap, *reason); err != nil {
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

// drawCapRefuses reports whether the draw-cap invocation is missing
// a piece: the member, the cap, a stray word, the ledger, or the
// reason. A malformed decision is refused, not guessed.
func drawCapRefuses(
	name, capStr string,
	stray int,
	store, reason string,
) bool {
	return name == "" || capStr == "" || stray > 0 ||
		store == "" || reason == ""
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
func runMemberDisable(log *slog.Logger, args []string) int {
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
		log.Error("guildhall: member disable: opening the ledger",
			"err", err)
		return 1
	}
	defer store.Close()

	mt, ak, nt, err := store.DisableMember(name)
	if err != nil {
		log.Error("guildhall: member disable", "err", err)
		return 1
	}
	if mt == 0 && ak == 0 && nt == 0 {
		log.Error("guildhall: member disable: no member tokens, API keys, "+
			"or linked nodes — the name is unknown here, or the member is "+
			"already disabled", "member", name)
		return 1
	}
	log.Info("guildhall: member disabled", "member", name, "tokens", mt,
		"api_keys", ak, "nodes", nt)
	if flat, err := credstore.CountMemberlessNodes(store); err != nil {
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
