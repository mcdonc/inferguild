package main

// `guild join` (issue #157): signup on rails (#120's redemption,
// driven from the invitee's own terminal). The attestation is read
// first — who vouched for whom, until when — the house rules are
// named, a display name is collected (prefilled with the attested
// invitee; the hall mints exactly that member), and the member key
// prints once. The key is the account root: it is shown, never
// stored, and the hall cannot re-issue it — recovery is a founder
// conversation (#120's refusal).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// inviteView is the hall's JSON attestation (GET /invite/{code}
// without an HTML Accept): who vouched, for whom, until when.
type inviteView struct {
	Invitee  string `json:"invitee"`
	Email    string `json:"email"`
	Sponsor  string `json:"sponsor"`
	Cosigner string `json:"cosigner"`
	Reason   string `json:"reason"`
	Expires  string `json:"expires"`
}

// redeemReply is POST /invite/{code}/redeem's answer. Key is shown
// once — this print is its only appearance outside the mint.
type redeemReply struct {
	Member string `json:"member"`
	Key    string `json:"key"`
}

// runJoin implements `guild join <invite-code>`: the flags are
// -hall and -name (the display name; without it the attested
// invitee is offered at a prompt). Exit codes: 2 bad invocation,
// 1 refused call, 0 joined.
func runJoin(args []string) int {
	fs, hall := memberFlagSet("join")
	name := fs.String("name", "",
		"display name to join as (default: the attested invitee, "+
			"offered at a prompt)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	code := ""
	if fs.NArg() == 1 {
		code = fs.Arg(0)
	}
	if code == "" {
		fmt.Fprintln(os.Stderr,
			"usage: guild join <invite-code> "+
				"[-name <name>] [-hall URL]")
		return 2
	}
	base := hallOf(*hall)

	// The attestation first: the member sees whose word they are
	// walking in on before anything is minted.
	status, body, err := memberCall("GET", base, "/invite/"+code, "", nil)
	if err != nil {
		return callFailed("join", err)
	}
	if status != 200 {
		return refused("join", status, body)
	}
	var att inviteView
	if err := json.Unmarshal(body, &att); err != nil {
		fmt.Fprintf(os.Stderr, "guild: join: the hall's answer is not an "+
			"attestation: %v\n", err)
		return 1
	}
	vouchedBy := att.Sponsor
	if att.Cosigner != "" && att.Cosigner != att.Sponsor {
		vouchedBy = att.Sponsor + " and " + att.Cosigner
	}
	fmt.Fprintf(os.Stdout, "invited by %s: %s\n", vouchedBy, att.Reason)
	fmt.Fprintf(os.Stdout, "for %s <%s>, until %s\n",
		att.Invitee, att.Email, att.Expires)
	fmt.Fprintf(os.Stdout, "the house rules: be generous with what you serve, "+
		"be honest about what you run, settle your tab — the full page is at %s\n",
		base)

	// The display name: the flag, or the prompt prefilled with the
	// attested invitee. The hall mints exactly the attested invitee,
	// so a mismatch is named before the call.
	display := *name
	if display == "" {
		display = promptDefault("display name", att.Invitee)
	}
	if display != att.Invitee {
		fmt.Fprintf(os.Stderr,
			"guild: join: the invitation mints %s, the person the sponsor "+
				"vouched for — %s cannot join with this code\n",
			att.Invitee, display)
		return 1
	}

	// The mint. No key is offered or needed: the code is the
	// capability, the mint is its answer.
	status, body, err = memberCall("POST", base, "/invite/"+code+"/redeem",
		"", map[string]string{"name": display})
	if err != nil {
		return callFailed("join", err)
	}
	if status != 201 {
		return refused("join", status, body)
	}
	var reply redeemReply
	if err := json.Unmarshal(body, &reply); err != nil {
		fmt.Fprintf(os.Stderr, "guild: join: the hall's answer is not a "+
			"mint: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "welcome to the guild, %s.\n", reply.Member)
	fmt.Fprintf(os.Stdout, "\n%s\n\n", reply.Key)
	fmt.Fprintln(os.Stdout,
		"that is your member key, shown once — the hall cannot re-issue it. "+
			"Store it now (a password manager, not a config file).")
	fmt.Fprintf(os.Stdout, "next: export GUILD_KEY=<key> GUILD_HALL=%s, "+
		"then `guild token issue --label myapp` mints an app's serving token.\n",
		base)
	return 0
}

// promptDefault asks one line on the terminal, offering a default:
// empty input answers the default. The -name flag skips the prompt.
func promptDefault(prompt, def string) string {
	suffix := ""
	if def != "" {
		suffix = " [" + def + "]"
	}
	fmt.Fprintf(os.Stderr, "%s%s: ", prompt, suffix)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return def
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}
