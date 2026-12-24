package main

// The members' invitation verbs (#117, moved from the guildhall
// binary by #191): draft, cosign, show, list — the same HTTP client
// of the hall's invitation API, now on the member verbs' plumbing.
// The member token rides the same discipline every member verb holds:
// $GUILD_TOKEN, piped stdin, or the masked prompt — never argv, never
// stored. The sponsor reads a code back with "invite show" when the
// mail degraded to hand-delivery; "invite list" reads the
// attestation chain.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/mcdonc/inferguild/internal/usage"
)

// runInvite implements "guild invite draft|cosign|show|list".
// Exit codes follow the house style: 2 for a bad invocation, 1 for
// a refused call, 0 success (the attestation JSON on stdout).
func runInvite(log *slog.Logger, args []string) int {
	if len(args) == 0 {
		usageInvite()
		return 2
	}
	switch args[0] {
	case "draft":
		return runInviteDraft(log, args[1:])
	case "cosign":
		return runInviteCosign(log, args[1:])
	case "show":
		return runInviteShow(log, args[1:])
	case "list":
		return runInviteList(log, args[1:])
	default:
		usageInvite()
		return 2
	}
}

func usageInvite() {
	fmt.Fprintln(os.Stderr, `usage: guild invite draft --to <email>`+
		` --name <invitee> --reason "<why>"
       guild invite cosign <id>
       guild invite show <id>
       guild invite list
flags: --hall <url>; the member token comes from $GUILD_TOKEN, the
config file's tokenfile, stdin when piped, or the terminal prompt`)
}

// inviteToken resolves the act's credential on the member verbs'
// rule: GUILD_TOKEN, the config file's tokenfile (#226), piped stdin,
// or the masked prompt — never argv.
func inviteToken(log *slog.Logger, verb, tokenfile string) (string, int) {
	key, err := memberToken(tokenfile)
	if err != nil {
		log.Error("guild: invite", "verb", verb, "err", err)
		return "", 2
	}
	return key, 0
}

// runInviteDraft posts the draft: the invitee identity, the mailbox
// the attestation carries, the reason both audiences read.
func runInviteDraft(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("invite draft")
	to := fs.String("to", "",
		"the invitee's email — the mailbox the attestation carries "+
			"(required)")
	name := fs.String("name", "",
		"the invitee's display name (required)")
	reason := fs.String("reason", "",
		"one line the invitee and the founder will both read (required)")
	usage.Set(fs, "guild invite draft --to <email> --name <invitee>"+
		" --reason \"<why>\" --hall <url>")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, cfgCode := applyMemberConfig(log, fs)
	if cfgCode != 0 {
		return cfgCode
	}
	if *to == "" || *name == "" || *reason == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	key, code := inviteToken(log, "draft", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(*hall), "/invitations",
		key, map[string]string{
			"invitee": *name, "email": *to, "reason": *reason,
		})
	if err != nil {
		return callFailed(log, "invite draft", err)
	}
	return printAttestation(log, "invite draft", status, body)
}

// runInviteCosign posts the second signature. When this call
// completes the attestation, the mint and the mail happen
// server-side; the reply carries the code.
func runInviteCosign(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("invite cosign")
	usage.Set(fs, "guild invite cosign <id> --hall <url>")
	rest := args
	var id string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		id, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	cfg, cfgCode := applyMemberConfig(log, fs)
	if cfgCode != 0 {
		return cfgCode
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	}
	if id == "" {
		fs.Usage()
		return 2
	}
	key, code := inviteToken(log, "cosign", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(*hall),
		"/invitations/"+id+"/cosign", key, map[string]string{})
	if err != nil {
		return callFailed(log, "invite cosign "+id, err)
	}
	return printAttestation(log, "invite cosign "+id, status, body)
}

// runInviteShow reads one attestation back — the sponsor's tool
// when the mail degraded to hand-delivery: the code is in the
// reply.
func runInviteShow(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("invite show")
	usage.Set(fs, "guild invite show <id> --hall <url>")
	rest := args
	var id string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		id, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	cfg, cfgCode := applyMemberConfig(log, fs)
	if cfgCode != 0 {
		return cfgCode
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	}
	if id == "" {
		fs.Usage()
		return 2
	}
	key, code := inviteToken(log, "show", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(*hall),
		"/invitations/"+id, key, nil)
	if err != nil {
		return callFailed(log, "invite show "+id, err)
	}
	return printAttestation(log, "invite show "+id, status, body)
}

// runInviteList reads the member's (or, for the founder, the whole
// guild's) attestation chain.
func runInviteList(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("invite list")
	usage.Set(fs, "guild invite list --hall <url>")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, cfgCode := applyMemberConfig(log, fs)
	if cfgCode != 0 {
		return cfgCode
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	key, code := inviteToken(log, "list", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(*hall),
		"/invitations", key, nil)
	if err != nil {
		return callFailed(log, "invite list", err)
	}
	return printAttestation(log, "invite list", status, body)
}

// printAttestation is the verbs' shared output: the JSON on stdout,
// the refusal's sentence on stderr with its status. A JSON list
// (list's answer) prints as-is beside the single objects.
func printAttestation(
	log *slog.Logger, verb string, status int, body []byte,
) int {
	if status != http.StatusOK && status != http.StatusCreated {
		return refused(log, verb, status, body)
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		log.Error("guild: the hall's answer is not JSON", "verb", verb, "err", err)
		return 1
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}
