package main

// `guild join` (issue #157): signup on rails (#120's redemption,
// driven from the invitee's own terminal). The attestation is read
// first — who vouched for whom, until when — the house rules are
// named, a display name is collected (prefilled with the attested
// invitee; the hall mints exactly that member), and the member token
// prints once. The token is the account root: it is shown, never
// stored, and the hall cannot re-issue it — recovery is a founder
// conversation (#120's refusal).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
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

// redeemReply is POST /invite/{code}/redeem's answer. Token is shown
// once — this print is its only appearance outside the mint.
type redeemReply struct {
	Member string `json:"member"`
	Token  string `json:"token"`
}

// runJoin implements `guild join <invite-code>`: the flags are
// --hall and --name (the display name; without it the attested
// invitee is offered at a prompt). Exit codes: 2 bad invocation,
// 1 refused call, 0 joined. The three steps live in helpers —
// read the attestation, resolve the name, run the mint — and the
// handler is their wiring.
func runJoin(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("join")
	name := fs.String("name", "",
		"display name to join as (default: the attested invitee, "+
			"offered at a prompt)")
	// The code reads naturally first ("guild join inv_…"), but Go's
	// flag parsing stops at the first positional — pull a leading
	// one out before parsing, as runLink does below; a code given after
	// the flags still works through fs.Arg.
	rest := args
	var code string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		code, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	// The config file's hall fills --hall when the command line left
	// it alone (#226). Join mints without a member token, so the
	// config's tokenfile goes unused here.
	if _, cfgCode := applyMemberConfig(log, fs); cfgCode != 0 {
		return cfgCode
	}
	if code == "" && fs.NArg() == 1 {
		code = fs.Arg(0)
	}
	if code == "" {
		fmt.Fprintln(os.Stderr,
			"usage: guild join <invite-code> "+
				"[--name <name>] [--hall URL]")
		return 2
	}
	base := hallOf(*hall)
	att, step := joinAttestation(log, base, code)
	if att == nil {
		return step
	}
	display, step := joinName(log, *name, att)
	if step != 0 {
		return step
	}
	return joinMint(log, base, code, display)
}

// joinAttestation reads the hall's word on the code — who vouched
// for whom, until when — and prints it with the house rules: the
// member sees whose word they are walking in on before anything is
// minted. nil with a nonzero code means the run stops here.
func joinAttestation(log *slog.Logger, base, code string) (*inviteView, int) {
	status, body, err := memberCall("GET", base, "/invite/"+code, "", nil)
	if err != nil {
		return nil, callFailed(log, "join", err)
	}
	if status != 200 {
		return nil, refused(log, "join", status, body)
	}
	var att inviteView
	if err := json.Unmarshal(body, &att); err != nil {
		log.Error("guild: join: the hall's answer is not an attestation",
			"err", err)
		return nil, 1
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
	return &att, 0
}

// joinName resolves the display name: the flag, else the prompt
// prefilled with the attested invitee. The hall mints exactly the
// attested invitee, so a mismatch is named before the call.
func joinName(
	log *slog.Logger, flagName string, att *inviteView,
) (string, int) {
	display := flagName
	if display == "" {
		display = promptDefault("display name", att.Invitee)
	}
	if display != att.Invitee {
		log.Error("guild: join: the invitation mints the person the sponsor "+
			"vouched for — that member cannot join with this code",
			"invited", att.Invitee, "name", display)
		return "", 1
	}
	return display, 0
}

// joinMint runs the redemption. No token is offered or needed: the
// code is the capability, the mint is its answer — printed once,
// with the store-it-now warning and the next step.
func joinMint(log *slog.Logger, base, code, display string) int {
	status, body, err := memberCall("POST", base, "/invite/"+code+"/redeem",
		"", map[string]string{"name": display})
	if err != nil {
		return callFailed(log, "join", err)
	}
	if status != 201 {
		return refused(log, "join", status, body)
	}
	var reply redeemReply
	if err := json.Unmarshal(body, &reply); err != nil {
		log.Error("guild: join: the hall's answer is not a mint", "err", err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "welcome to the guild, %s.\n", reply.Member)
	fmt.Fprintf(os.Stdout, "\n%s\n\n", reply.Token)
	fmt.Fprintln(os.Stdout,
		"that is your member token, shown once — the hall cannot re-issue it. "+
			"Store it now (a password manager, not a config file).")
	fmt.Fprintf(os.Stdout, "next: export GUILD_TOKEN=<token> GUILD_HALL=%s, "+
		"then `guild issue --label myapp` mints an app's API key.\n",
		base)
	return 0
}

// promptDefault asks one line on the terminal, offering a default:
// empty input answers the default. The --name flag skips the prompt.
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
