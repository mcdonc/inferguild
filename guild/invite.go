package main

// The members' invitation verbs (#117, moved from the guildhall
// binary by #191): draft, cosign, show, list, pending — the same
// HTTP client of the hall's invitation API, now on the member verbs'
// plumbing.
// The member token rides the same discipline every member verb holds:
// $GUILD_TOKEN, piped stdin, or the masked prompt — never argv, never
// stored. The sponsor reads a code back with "invite show" when the
// mail degraded to hand-delivery; "invite list" reads the
// attestation chain.
//
// The command tree (issue #290): invite carries the five verbs as
// cobra subcommands, so the help lists them with one-line purposes
// and each verb's flags print from the declared tree.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

// newInviteCmd: `guild invite draft|cosign|show|list|pending`.
func newInviteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "invite",
		Short:        "the two-member attestation flow (#117)",
		GroupID:      memberGroup,
		Args:         refuseUnknown,
		RunE:         parentUsage,
		SilenceUsage: false,
	}
	cmd.AddCommand(
		newInviteDraftCmd(),
		newInviteSubCmd("cosign",
			"sign the attestation — the mint and the mail follow",
			runInviteCosign),
		newInviteSubCmd("show",
			"read one attestation back — the sponsor's tool",
			runInviteShow),
		newInviteListCmd(),
		newInvitePendingCmd(),
	)
	return cmd
}

// newInviteDraftCmd: `guild invite draft`.
func newInviteDraftCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "draft",
		Short: "draft an invitation — the invitee, the mailbox, the reason",
		RunE:  wrap(runInviteDraft),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("to", "",
		"the invitee's email — the mailbox the attestation carries "+
			"(required)")
	cmd.Flags().String("name", "",
		"the invitee's display name (required)")
	cmd.Flags().String("reason", "",
		"one line the invitee and the founder will both read (required)")
	return cmd
}

// newInviteSubCmd builds the id-taking subcommands (cosign, show):
// the same shape, one id each.
func newInviteSubCmd(
	verb, short string,
	run func(*cobra.Command, *slog.Logger, []string) int,
) *cobra.Command {
	cmd := &cobra.Command{
		Use:   verb + " <id>",
		Short: short,
		RunE:  wrap(run),
	}
	addMemberFlags(cmd)
	return cmd
}

// newInviteListCmd: `guild invite list`.
func newInviteListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "read the attestation chain",
		RunE:  wrap(runInviteList),
	}
	addMemberFlags(cmd)
	return cmd
}

// newInvitePendingCmd: `guild invite pending`.
func newInvitePendingCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pending",
		Short: "list the drafts awaiting a cosign (#321)",
		RunE:  wrap(runInvitePending),
	}
	addMemberFlags(cmd)
	return cmd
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
func runInviteDraft(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	to, _ := cmd.Flags().GetString("to")
	name, _ := cmd.Flags().GetString("name")
	reason, _ := cmd.Flags().GetString("reason")
	if to == "" || name == "" || reason == "" || len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	key, code := inviteToken(log, "draft", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(hall), "/invitations",
		key, map[string]string{
			"invitee": name, "email": to, "reason": reason,
		})
	if err != nil {
		return callFailed(log, "invite draft", err)
	}
	return printAttestation(log, "invite draft", status, body)
}

// inviteID pulls the attestation id off the command line: the
// leading positional, cobra's parser having taken the flags
// wherever they sit.
func inviteID(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

// runInviteCosign posts the second signature. When this call
// completes the attestation, the mint and the mail happen
// server-side; the reply carries the code.
func runInviteCosign(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	id := inviteID(args)
	if id == "" || len(args) > 1 {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	key, code := inviteToken(log, "cosign", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(hall),
		"/invitations/"+id+"/cosign", key, map[string]string{})
	if err != nil {
		return callFailed(log, "invite cosign "+id, err)
	}
	return printAttestation(log, "invite cosign "+id, status, body)
}

// runInviteShow reads one attestation back — the sponsor's tool
// when the mail degraded to hand-delivery: the code is in the
// reply.
func runInviteShow(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	id := inviteID(args)
	if id == "" || len(args) > 1 {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	key, code := inviteToken(log, "show", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(hall),
		"/invitations/"+id, key, nil)
	if err != nil {
		return callFailed(log, "invite show "+id, err)
	}
	return printAttestation(log, "invite show "+id, status, body)
}

// inviteListGet is the shape the two list reads share (list, and
// pending #321): the member config, the argv refusal, the token,
// and one authenticated GET whose answer prints as the attestation
// JSON. verb is the act's name in the error story, path the route
// the answer comes from.
func inviteListGet(
	cmd *cobra.Command, log *slog.Logger, args []string,
	verb, path string,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	key, code := inviteToken(log, verb, cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(hall), path, key, nil)
	if err != nil {
		return callFailed(log, "invite "+verb, err)
	}
	return printAttestation(log, "invite "+verb, status, body)
}

// runInviteList reads the member's (or, for the founder, the whole
// guild's) attestation chain.
func runInviteList(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return inviteListGet(cmd, log, args, "list", "/invitations")
}

// runInvitePending reads the queue of drafts awaiting a cosign.
// Visibility is not eligibility: every member with a valid token
// reads the queue, and each entry carries its attestation id, so
// the member can run `guild invite cosign <id>` without the sponsor
// announcing it.
func runInvitePending(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	return inviteListGet(cmd, log, args, "pending", "/invitations/pending")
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
		log.Error("guild: the hall's answer is not JSON", "verb", verb,
			"err", err)
		return 1
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}
