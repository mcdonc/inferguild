package main

// The member verbs beyond join (issue #157): the address re-point,
// the api-key mint and revoke, and the tab
// — ordinary client calls to the hall's member API, the member token
// resolved per act through memberToken. Every verb takes --hall; every
// refusal is one line on stderr; exit codes are the house style:
// 2 bad invocation, 1 refused call, 0 success.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"
)

// ---------------------------------------------------------------- address

// memberActOne is the one-arg member act's skeleton (#157's house
// shape): the member config, the token, the POST, the refusal
// rendering. The verb names the call for the errors, the path and
// the body key ride the call — the body is built here, from the
// checked argument, never at the call site — and the success line
// is the act's own. The argument is the act's target, exactly one,
// usage otherwise.
func memberActOne(
	cmd *cobra.Command,
	log *slog.Logger,
	args []string,
	verb, path, bodyKey, success string,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	target := ""
	if len(args) > 0 {
		target = args[0]
	}
	if target == "" || len(args) > 1 {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	tok, err := memberToken(cfg.tokenfile)
	if err != nil {
		log.Error("guild: "+verb, "err", err)
		return 2
	}
	status, respBody, err := memberCall("POST", hallOf(hall), path, tok,
		map[string]string{bodyKey: target})
	if err != nil {
		return callFailed(log, verb, err)
	}
	if status != http.StatusOK {
		return refused(log, verb, status, respBody)
	}
	fmt.Printf(success, target)
	return 0
}

// runAddress implements `guild address set <address>` (#128's act):
// the member re-points their address, self-executing, recorded in
// the ledger, never verified.
func runAddress(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberActOne(cmd, log, args, "address set", "/account/address",
		"address", "address recorded — the ledger carries the change: %s\n")
}

// ---------------------------------------------------------------- endorse

// runEndorse implements `guild endorse <member>` (#275's act): the
// member vouches for another member — "I know Dana" — and the
// vouched member's nodes take the caller's trusted-tier requests.
// Self-executing, recorded in the ledger as a member event, visible
// in the tab.
func runEndorse(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberActOne(cmd, log, args, "endorse", "/account/endorse",
		"member", "endorsed %s — their nodes take your trusted-tier requests\n")
}

// ---------------------------------------------------------------- token

// runIssue implements `guild issue --label <app>` —
// and, with --member, the founder's mint for another member
// (#191): POST /members/{name}/tokens, the founding cohort's gate.
func runIssue(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	hall, _ := cmd.Flags().GetString("hall")
	label, _ := cmd.Flags().GetString("label")
	member, _ := cmd.Flags().GetString("member")
	if label == "" || len(args) > 0 {
		log.Error("guild: issue takes --label (and --member for the " +
			"founder's mint) and no arguments — secrets stay off the " +
			"command line")
		_ = cmd.Usage()
		return 2
	}
	tok, err := memberToken(cfg.tokenfile)
	if err != nil {
		log.Error("guild: issue", "err", err)
		return 2
	}
	var status int
	var body []byte
	if member != "" {
		status, body, err = memberCall("POST", hallOf(hall),
			"/members/"+url.PathEscape(member)+"/tokens", tok,
			map[string]string{"label": label})
	} else {
		status, body, err = memberCall("POST", hallOf(hall), "/tokens",
			tok, map[string]string{"label": label})
	}
	if err != nil {
		return callFailed(log, "issue", err)
	}
	if status != http.StatusCreated {
		return refused(log, "issue", status, body)
	}
	var reply struct {
		Member string `json:"member"`
		Token  string `json:"token"`
		Label  string `json:"label"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		log.Error("guild: issue: the hall's answer is not a mint", "err", err)
		return 1
	}
	fmt.Printf("%s\n", reply.Token)
	if member != "" {
		log.Info("guild: the API key is shown once and stored only where "+
			"the app reads it; revoke it with `guild revoke <member> <label>` "+
			"when it leaks", "member", reply.Member, "label", reply.Label)
	} else {
		log.Info("guild: the API key is shown once and stored only where "+
			"the app reads it; revoke it with `guild revoke` when it leaks",
			"label", reply.Label)
	}
	return 0
}

// runRevoke implements `guild revoke` in its two
// shapes. With a member and label positional pair it is the
// founder's act (#186, moved behind the member token by #191):
// POST /members/{name}/tokens/revoke — names alone, no plaintext,
// because the founder never holds the secret. Bare, it is the
// member's own revoke: the token's plaintext on stdin (the agent
// recipe pipes it from where the app stores it) or at the prompt,
// and the member token from GUILD_TOKEN, the config's tokenfile, or
// the prompt. Neither secret rides argv.
func runRevoke(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	hall, _ := cmd.Flags().GetString("hall")
	// The founder's pair reads naturally first ("revoke alice
	// laptop-openai"); cobra's parser takes them wherever they sit.
	var member, label string
	switch len(args) {
	case 0:
	case 1:
		member = args[0]
	case 2:
		member, label = args[0], args[1]
	default:
		refuseRevokeShape(log)
		return 2
	}
	if member != "" && label == "" {
		refuseRevokeShape(log)
		return 2
	}
	if member != "" {
		return runRevokeLabeled(log, member, label, hall, cfg.tokenfile)
	}
	return runRevokeOwn(log, hall, cfg.tokenfile)
}

// refuseRevokeShape is the founder's-pair refusal: the pair or the
// member's own stdin shape, never a half-pair.
func refuseRevokeShape(log *slog.Logger) {
	log.Error("guild: the founder's revoke takes a member and a label " +
		"(\"guild revoke alice laptop-openai\"); the member's " +
		"own revoke pipes the token on stdin")
}

// runRevokeLabeled is the founder's half: names alone, the
// member from the pair and the label beside it (#186's rule — the
// founder never holds the plaintext to revoke by).
func runRevokeLabeled(
	log *slog.Logger, member, label, hall, tokenfile string,
) int {
	tok, err := memberToken(tokenfile)
	if err != nil {
		log.Error("guild: revoke", "err", err)
		return 2
	}
	status, body, err := memberCall("POST", hallOf(hall),
		"/members/"+url.PathEscape(member)+"/tokens/revoke", tok,
		map[string]string{"label": label})
	if err != nil {
		return callFailed(log, "revoke", err)
	}
	if status != http.StatusOK {
		return refused(log, "revoke", status, body)
	}
	var reply struct {
		Revoked int    `json:"revoked"`
		Member  string `json:"member"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		log.Error("guild: revoke: the hall's answer is not a revoke", "err", err)
		return 1
	}
	fmt.Printf("revoked %d API key(s) of %s (%s) — they stop "+
		"answering at the next request; the member token and the "+
		"account stand\n",
		reply.Revoked, reply.Member, label)
	return 0
}

// runRevokeOwn is the member's own half: the token's plaintext
// on stdin (the agent recipe pipes it from where the app stores it)
// or at the prompt, and the member token from GUILD_TOKEN, the
// config's tokenfile, or the prompt.
func runRevokeOwn(log *slog.Logger, hall, tokenfile string) int {
	tok, err := memberTokenNoStdin(tokenfile)
	if err != nil {
		log.Error("guild: revoke", "err", err)
		return 2
	}
	api, err := promptSecret("API key")
	if err != nil {
		log.Error("guild: revoke", "err", err)
		return 2
	}
	status, body, err := memberCall("POST", hallOf(hall), "/tokens/revoke",
		tok, map[string]string{"token": api})
	if err != nil {
		return callFailed(log, "revoke", err)
	}
	if status != http.StatusOK {
		return refused(log, "revoke", status, body)
	}
	fmt.Println("revoked — the token stops answering at the next request")
	return 0
}

// ---------------------------------------------------------------- tab

// runTab implements `guild tab`: the pull-record view — the
// account's numbers, the newest journal lines, the proposal
// records, and the member events, in one pull. -json renders the
// hall's answer verbatim for scripts.
func runTab(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return memberGet(log, cmd, args, "/account/tab", func(body []byte) int {
		var t tabReply
		if err := json.Unmarshal(body, &t); err != nil {
			log.Error("guild: tab: the hall's answer is not a tab", "err", err)
			return 1
		}
		printTab(t)
		return 0
	})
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
		Note   string `json:"note,omitempty"`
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
			if e.Note != "" {
				fmt.Printf("     note: %s\n", e.Note)
			}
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
