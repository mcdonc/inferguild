package main

// The members' invitation verbs (#117, moved from the guildhall
// binary by #191): draft, cosign, show, list, pending — the same
// HTTP client of the hall's invitation API, now on the member verbs'
// plumbing.
// The member token rides the same discipline every member verb holds:
// $GUILD_TOKEN, the config's token or tokenfile, piped stdin, or the
// masked prompt — never argv. The sponsor reads a code back with
// "invite show" when the mail degraded to hand-delivery; "invite
// list" reads the attestation chain.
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

func newInviteListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "read the attestation chain",
		RunE:  wrap(runInviteList),
	}
	addMemberFlags(cmd)
	return cmd
}

func newInvitePendingCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pending",
		Short: "list the drafts awaiting a cosign (#321)",
		RunE:  wrap(runInvitePending),
	}
	addMemberFlags(cmd)
	return cmd
}

func inviteToken(
	log *slog.Logger, verb string, cfg *memberConfig,
) (string, int) {
	key, err := memberToken(cfg)
	if err != nil {
		log.Error("guild: invite", "verb", verb, "err", err)
		return "", 2
	}
	return key, 0
}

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
	key, code := inviteToken(log, "draft", cfg)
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

func inviteID(args []string) string {
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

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
	key, code := inviteToken(log, "cosign", cfg)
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
	key, code := inviteToken(log, "show", cfg)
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
	key, code := inviteToken(log, verb, cfg)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(hall), path, key, nil)
	if err != nil {
		return callFailed(log, "invite "+verb, err)
	}
	return printAttestation(log, "invite "+verb, status, body)
}

func runInviteList(cmd *cobra.Command, log *slog.Logger, args []string) int {
	return inviteListGet(cmd, log, args, "list", "/invitations")
}

func runInvitePending(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	return inviteListGet(cmd, log, args, "pending", "/invitations/pending")
}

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
