package main

// The member verbs beyond join (issue #157): link management, the
// address re-point, the serving-token mint and revoke, and the tab
// — ordinary client calls to the hall's member API, the member key
// resolved per act through memberKey. Every verb takes --hall; every
// refusal is one line on stderr; exit codes are the house style:
// 2 bad invocation, 1 refused call, 0 success.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// ---------------------------------------------------------------- link

// usageLink is the link verbs' usage line.
func usageLink() {
	fmt.Fprintln(os.Stderr,
		"usage: guild link list [--hall URL]\n"+
			"       guild link approve <code> [--hall URL]\n"+
			"       guild link deny <code> [--hall URL]")
}

// runLink implements `guild link list|approve|deny` (#157): the
// member's link acts on their own machine — list the machines
// asking to be linked, pull one into your account, or refuse it
// (the machine's dial loop starts over). #158 made this the only
// approval surface: the confirm page and its capability route are
// retired.
func runLink(args []string) int {
	if len(args) == 0 {
		usageLink()
		return 2
	}
	switch args[0] {
	case "list":
		return runLinkList(args[1:])
	case "approve":
		return runLinkDecide(args[1:], "approve")
	case "deny":
		return runLinkDecide(args[1:], "deny")
	default:
		usageLink()
		return 2
	}
}

// linkReq is one row of GET /links' answer.
type linkReq struct {
	Code    string `json:"code"`
	Expires string `json:"expires"`
}

// runLinkList implements `guild link list`.
func runLinkList(args []string) int {
	fs, hall := memberFlagSet("link list")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// No verb here takes a positional — above all not a secret:
	// argv is visible to every process on the machine, so a pasted
	// key is refused, not swallowed (#157's rule).
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr,
			"guild: link list takes no arguments — secrets stay off the "+
				"command line (the member key is $GUILD_KEY, stdin, or the prompt)")
		return 2
	}
	key, err := memberKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: link: %v\n", err)
		return 2
	}
	status, body, err := memberCall("GET", hallOf(*hall), "/links", key, nil)
	if err != nil {
		return callFailed("link list", err)
	}
	if status != http.StatusOK {
		return refused("link list", status, body)
	}
	var reqs []linkReq
	if err := json.Unmarshal(body, &reqs); err != nil {
		fmt.Fprintf(os.Stderr, "guild: link list: the hall's answer is not "+
			"a link list: %v\n", err)
		return 1
	}
	if len(reqs) == 0 {
		fmt.Println("no machines are asking to be linked")
		return 0
	}
	for _, r := range reqs {
		fmt.Printf("%s  (until %s)\n", r.Code, r.Expires)
	}
	return 0
}

// runLinkDecide implements `guild link approve|deny <code>`: one
// decision, one act, the key typed or piped for it alone.
func runLinkDecide(args []string, act string) int {
	fs, hall := memberFlagSet("link " + act)
	// The code reads naturally first ("guild link approve
	// ABCD-1234"), but Go's flag parsing stops at the first
	// positional — pull a leading one out before parsing, as
	// runJoin does.
	rest := args
	var code string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		code, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if code == "" && fs.NArg() == 1 {
		code = fs.Arg(0)
	}
	if code == "" {
		usageLink()
		return 2
	}
	key, err := memberKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: link %s: %v\n", act, err)
		return 2
	}
	status, body, err := memberCall("POST", hallOf(*hall),
		"/links/"+code+"/"+act, key, map[string]string{})
	if err != nil {
		return callFailed("link "+act, err)
	}
	if status != http.StatusOK {
		return refused("link "+act, status, body)
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}

// ---------------------------------------------------------------- address

// runAddress implements `guild address set <address>` (#128's act):
// the member re-points their address, self-executing, recorded in
// the ledger, never verified.
func runAddress(args []string) int {
	if len(args) == 0 || args[0] != "set" {
		fmt.Fprintln(os.Stderr, "usage: guild address set <address> [--hall URL]")
		return 2
	}
	fs, hall := memberFlagSet("address set")
	// The address reads naturally first, but Go's flag parsing
	// stops at the first positional — pull a leading one out before
	// parsing, as runJoin does.
	rest := args[1:]
	var addr string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		addr, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if addr == "" && fs.NArg() == 1 {
		addr = fs.Arg(0)
	}
	if addr == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: guild address set <address> [--hall URL]")
		return 2
	}
	key, err := memberKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: address: %v\n", err)
		return 2
	}
	status, body, err := memberCall("POST", hallOf(*hall), "/account/address",
		key, map[string]string{"address": addr})
	if err != nil {
		return callFailed("address set", err)
	}
	if status != http.StatusOK {
		return refused("address set", status, body)
	}
	fmt.Printf("address recorded — the ledger carries the change: %s\n", addr)
	return 0
}

// ---------------------------------------------------------------- token

// usageToken is the token verbs' usage line.
func usageToken() {
	fmt.Fprintln(os.Stderr,
		"usage: guild token issue [--member <name>] --label <app> "+
			"[--hall URL]\n"+
			"       guild token revoke <member> <label> [--hall URL]\n"+
			"       guild token revoke [--hall URL]  (your own, the "+
			"plaintext piped on stdin)")
}

// runToken implements `guild token issue|revoke` — #154's mint
// path, member-side. The minted serving token prints once; the
// member key that minted it never does.
func runToken(args []string) int {
	if len(args) == 0 {
		usageToken()
		return 2
	}
	switch args[0] {
	case "issue":
		return runTokenIssue(args[1:])
	case "revoke":
		return runTokenRevoke(args[1:])
	default:
		usageToken()
		return 2
	}
}

// runTokenIssue implements `guild token issue --label <app>` —
// and, with --member, the founder's mint for another member
// (#191): POST /members/{name}/tokens, the founding cohort's gate.
func runTokenIssue(args []string) int {
	fs, hall := memberFlagSet("token issue")
	label := fs.String("label", "",
		"the app the token names — the metering row carries it, so a "+
			"leak is attributable (required)")
	member := fs.String("member", "",
		"mint for this member instead of yourself — the founder's "+
			"act, the founding cohort alone")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *label == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr,
			"guild: token issue takes --label (and --member for the "+
				"founder's mint) and no arguments — secrets stay off the "+
				"command line")
		usageToken()
		return 2
	}
	key, err := memberKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: token issue: %v\n", err)
		return 2
	}
	var status int
	var body []byte
	if *member != "" {
		status, body, err = memberCall("POST", hallOf(*hall),
			"/members/"+url.PathEscape(*member)+"/tokens", key,
			map[string]string{"label": *label})
	} else {
		status, body, err = memberCall("POST", hallOf(*hall), "/tokens",
			key, map[string]string{"label": *label})
	}
	if err != nil {
		return callFailed("token issue", err)
	}
	if status != http.StatusCreated {
		return refused("token issue", status, body)
	}
	var reply struct {
		Member string `json:"member"`
		Token  string `json:"token"`
		Label  string `json:"label"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		fmt.Fprintf(os.Stderr, "guild: token issue: the hall's answer is "+
			"not a mint: %v\n", err)
		return 1
	}
	fmt.Printf("%s\n", reply.Token)
	if *member != "" {
		fmt.Fprintf(os.Stderr,
			"serving token for %s (%q) — shown once, stored only where "+
				"the app reads it; revoke it with `guild token revoke "+
				"<member> <label>` when it leaks\n",
			reply.Member, reply.Label)
	} else {
		fmt.Fprintf(os.Stderr,
			"serving token for %q — shown once, stored only where the app "+
				"reads it; revoke it with `guild token revoke` when it leaks\n",
			reply.Label)
	}
	return 0
}

// runTokenRevoke implements `guild token revoke` in its two
// shapes. With a member and label positional pair it is the
// founder's act (#186, moved behind the member key by #191):
// POST /members/{name}/tokens/revoke — names alone, no plaintext,
// because the founder never holds the secret. Bare, it is the
// member's own revoke: the token's plaintext on stdin (the agent
// recipe pipes it from where the app stores it) or at the prompt,
// and the member key from GUILD_KEY or the prompt. Neither secret
// rides argv.
func runTokenRevoke(args []string) int {
	// The founder's pair reads naturally first ("token revoke alice
	// laptop-openai"), but Go's flag parsing stops at the first
	// positional — pull them out before parsing.
	rest := args
	var member, label string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		member = rest[0]
		rest = rest[1:]
	}
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		label = rest[0]
		rest = rest[1:]
	}
	fs, hall := memberFlagSet("token revoke")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if member != "" && label != "" {
		return runTokenRevokeLabeled(member, label, hall, fs.NArg())
	}
	if member != "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr,
			"guild: the founder's revoke takes a member and a label "+
				"(\"guild token revoke alice laptop-openai\"); the member's "+
				"own revoke pipes the token on stdin")
		usageToken()
		return 2
	}
	return runTokenRevokeOwn(hall)
}

// runTokenRevokeLabeled is the founder's half: names alone, the
// member from the pair and the label beside it (#186's rule — the
// founder never holds the plaintext to revoke by).
func runTokenRevokeLabeled(
	member, label string, hall *string, extra int,
) int {
	if extra > 0 {
		usageToken()
		return 2
	}
	key, err := memberKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: token revoke: %v\n", err)
		return 2
	}
	status, body, err := memberCall("POST", hallOf(*hall),
		"/members/"+url.PathEscape(member)+"/tokens/revoke", key,
		map[string]string{"label": label})
	if err != nil {
		return callFailed("token revoke", err)
	}
	if status != http.StatusOK {
		return refused("token revoke", status, body)
	}
	var reply struct {
		Revoked int    `json:"revoked"`
		Member  string `json:"member"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		fmt.Fprintf(os.Stderr, "guild: token revoke: the hall's answer "+
			"is not a revoke: %v\n", err)
		return 1
	}
	fmt.Printf("revoked %d serving token(s) of %s (%s) — they stop "+
		"answering at the next request; the member key and the "+
		"account stand\n",
		reply.Revoked, reply.Member, label)
	return 0
}

// runTokenRevokeOwn is the member's own half: the token's plaintext
// on stdin (the agent recipe pipes it from where the app stores it)
// or at the prompt, and the member key from GUILD_KEY or the prompt.
func runTokenRevokeOwn(hall *string) int {
	key, err := memberKeyNoStdin()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: token revoke: %v\n", err)
		return 2
	}
	tok, err := promptSecret("serving token")
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: token revoke: %v\n", err)
		return 2
	}
	status, body, err := memberCall("POST", hallOf(*hall), "/tokens/revoke",
		key, map[string]string{"token": tok})
	if err != nil {
		return callFailed("token revoke", err)
	}
	if status != http.StatusOK {
		return refused("token revoke", status, body)
	}
	fmt.Println("revoked — the token stops answering at the next request")
	return 0
}

// ---------------------------------------------------------------- tab

// runTab implements `guild tab`: the pull-record view — the
// account's numbers, the newest journal lines, the proposal
// records, and the member events, in one pull. -json renders the
// hall's answer verbatim for scripts.
func runTab(args []string) int {
	fs, hall := memberFlagSet("tab")
	asJSON := fs.Bool("json", false, "print the hall's JSON verbatim")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// The tab takes no positional — above all not the member key:
	// argv is visible to every process on the machine, so no verb
	// here accepts a secret there (#157's rule). The refusal names
	// the rule, so a member who pasted a key learns the habit.
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr,
			"guild: tab takes no arguments — the member key never "+
				"rides argv; set GUILD_KEY, pipe it, or type it")
		return 2
	}
	key, err := memberKey()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guild: tab: %v\n", err)
		return 2
	}
	status, body, err := memberCall("GET", hallOf(*hall), "/account/tab",
		key, nil)
	if err != nil {
		return callFailed("tab", err)
	}
	if status != http.StatusOK {
		return refused("tab", status, body)
	}
	if *asJSON {
		fmt.Println(strings.TrimSpace(string(body)))
		return 0
	}
	var t tabReply
	if err := json.Unmarshal(body, &t); err != nil {
		fmt.Fprintf(os.Stderr, "guild: tab: the hall's answer is not a "+
			"tab: %v\n", err)
		return 1
	}
	printTab(t)
	return 0
}

// tabReply mirrors the hall's GET /account/tab shape — the fields
// `guild tab` renders.
type tabReply struct {
	Member   string `json:"member"`
	Balance  int64  `json:"balance"`
	Floor    int64  `json:"floor"`
	Earnings int64  `json:"earnings"`
	Address  string `json:"address,omitempty"`
	Entries  []struct {
		ID     int64  `json:"id"`
		Debit  string `json:"debit"`
		Credit string `json:"credit"`
		Groats int64  `json:"groats"`
		Kind   string `json:"kind"`
		Voided bool   `json:"voided"`
	} `json:"entries"`
	Proposals []struct {
		ID        int64  `json:"id"`
		Model     string `json:"model"`
		Status    string `json:"status"`
		Reason    string `json:"reason"`
		PropAt    string `json:"proposed_at"`
		DecidedAt string `json:"decided_at"`
	} `json:"proposals"`
	Events []struct {
		TS     string `json:"ts"`
		Kind   string `json:"kind"`
		Detail string `json:"detail"`
	} `json:"events"`
}

// printTab draws the tab: numbers first, then the entries, the
// proposals, and the events — each section honest when empty.
func printTab(t tabReply) {
	fmt.Printf("member:   %s\n", t.Member)
	fmt.Printf("balance:  %d groats\n", t.Balance)
	fmt.Printf("floor:    %d groats\n", t.Floor)
	fmt.Printf("earnings: %d groats\n", t.Earnings)
	if t.Address == "" {
		fmt.Println("address:  none on file")
	} else {
		fmt.Printf("address:  %s\n", t.Address)
	}
	if len(t.Entries) == 0 {
		fmt.Println("\nentries:  none yet")
	} else {
		fmt.Printf("\nentries:  %d (newest first)\n", len(t.Entries))
		for _, e := range t.Entries {
			mark := ""
			if e.Voided {
				mark = " (voided)"
			}
			fmt.Printf("  #%d %s → %s %d groats (%s)%s\n",
				e.ID, e.Debit, e.Credit, e.Groats, e.Kind, mark)
		}
	}
	if len(t.Proposals) == 0 {
		fmt.Println("\nproposals: none yet")
	} else {
		fmt.Printf("\nproposals: %d\n", len(t.Proposals))
		for _, p := range t.Proposals {
			line := fmt.Sprintf("  #%d %s — %s (proposed %s",
				p.ID, p.Model, p.Status, p.PropAt)
			if p.DecidedAt != "" {
				line += ", decided " + p.DecidedAt
			}
			line += ")"
			fmt.Println(line)
			if p.Reason != "" {
				fmt.Printf("    why: %s\n", p.Reason)
			}
		}
	}
	if len(t.Events) == 0 {
		fmt.Println("\nevents:   none yet")
		return
	}
	fmt.Printf("\nevents:\n")
	for _, e := range t.Events {
		fmt.Printf("  %s %s — %s\n", e.TS, e.Kind, e.Detail)
	}
}
