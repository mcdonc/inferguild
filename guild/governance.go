package main

// The founder governance verbs (#580): the five deliberative acts
// that moved off guildhall's ledger one-shots onto the member API —
// the four member acts under `guild member`, and `guild gift`. Each
// is an ordinary client call: the founder's member token resolves
// per act through memberToken, the act travels as one JSON body,
// and the hall's founder gate refuses everyone outside the founding
// cohort. The assembly's reason rides the body and lands in
// member_events verbatim. The gift's floor is the hall's own
// --floor: the CLI's --floor override is gone, and the assembly's
// number is the one the daemon enforces.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"
)

func newMemberCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "member",
		Short: "the founding cohort's governance acts",
		Long: `member carries the founding cohort's deliberative acts:
the late elevation, the sweep exemption and its end, and the draw
cap. Each takes --reason, the assembly's decision, recorded
verbatim in the member's history. The hall gates every act on the
founding cohort; a member token outside it is refused.`,
		GroupID: memberGroup,
		Args:    refuseUnknown,
		RunE:    parentUsage,
	}
	elevate := &cobra.Command{
		Use:   "elevate <name>",
		Short: "record a late founding-cohort elevation",
		RunE:  wrap(runMemberElevate),
	}
	addMemberFlags(elevate)
	elevate.Flags().String("reason", "",
		"the assembly's decision, recorded verbatim (required)")
	optOut := &cobra.Command{
		Use:   "opt-out <name>",
		Short: "exempt a member from the surplus sweep (#265)",
		RunE:  wrap(runMemberOptOut),
	}
	addMemberFlags(optOut)
	optOut.Flags().String("reason", "",
		"the assembly's decision, recorded verbatim (required)")
	optIn := &cobra.Command{
		Use:   "opt-in <name>",
		Short: "end the sweep exemption (#265)",
		RunE:  wrap(runMemberOptIn),
	}
	addMemberFlags(optIn)
	optIn.Flags().String("reason", "",
		"the assembly's decision, recorded verbatim (required)")
	drawCap := &cobra.Command{
		Use:   "draw-cap <name> <cap>",
		Short: "set the per-cycle draw cap (#266)",
		RunE:  wrap(runMemberDrawCap),
	}
	addMemberFlags(drawCap)
	drawCap.Flags().String("reason", "",
		"the assembly's decision, recorded verbatim (required)")
	cmd.AddCommand(elevate, optOut, optIn, drawCap)
	return cmd
}

// memberGovernance is the four member acts' shared call: resolve
// the token, POST the body, and print the success line the hall's
// answer earns. The refusal is one line on stderr; the exit codes
// are the house style: 2 bad invocation, 1 refused call, 0 success.
func memberGovernance(
	cmd *cobra.Command, log *slog.Logger, name, verb, act string,
	body map[string]any, line func(string) string,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	tok, err := memberToken(cfg)
	if err != nil {
		log.Error("guild: "+verb, "err", err)
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	status, respBody, err := memberCall("POST", hallOf(hall),
		"/members/"+url.PathEscape(name)+"/"+act, tok, body)
	if err != nil {
		return callFailed(log, verb, err)
	}
	if status != http.StatusOK {
		return refused(log, verb, status, respBody)
	}
	fmt.Println(line(name))
	return 0
}

// runMemberSweepDecision is the three single-name acts' shared
// shape — elevate, opt-out, opt-in: the name from argv, the reason
// from --reason, one POST, the success line. draw-cap runs its own
// shape: the cap is a second positional argument.
func runMemberSweepDecision(
	cmd *cobra.Command, log *slog.Logger, args []string,
	verb, act, success string,
) int {
	if len(args) != 1 {
		_ = cmd.Usage()
		return 2
	}
	reason, _ := cmd.Flags().GetString("reason")
	if reason == "" {
		log.Error("guild: " + verb + " needs --reason — the assembly's " +
			"decision is the record")
		_ = cmd.Usage()
		return 2
	}
	return memberGovernance(cmd, log, args[0], verb, act,
		map[string]any{"reason": reason},
		func(name string) string {
			return fmt.Sprintf(success, name)
		})
}

func runMemberElevate(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	return runMemberSweepDecision(cmd, log, args,
		"elevate", "elevate",
		"%s is of the founding cohort — the mark is permanent and "+
			"the decision is in the ledger")
}

func runMemberOptOut(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	return runMemberSweepDecision(cmd, log, args,
		"opt-out", "opt-out",
		"%s is exempt from the surplus sweep — the decision is in "+
			"the ledger, and the sweep skips the member")
}

func runMemberOptIn(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	return runMemberSweepDecision(cmd, log, args,
		"opt-in", "opt-in",
		"%s contributes to the sweep again — the decision is in "+
			"the ledger")
}

func runMemberDrawCap(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	if len(args) != 2 {
		_ = cmd.Usage()
		return 2
	}
	reason, _ := cmd.Flags().GetString("reason")
	if reason == "" {
		log.Error("guild: draw-cap needs --reason — the assembly's " +
			"decision is the record")
		_ = cmd.Usage()
		return 2
	}
	cap, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil {
		log.Error("guild: member draw-cap: the cap is a whole number "+
			"of groats", "cap", args[1])
		return 2
	}
	return memberGovernance(cmd, log, args[0], "draw-cap", "draw-cap",
		map[string]any{"cap": cap, "reason": reason},
		func(name string) string {
			if cap == 0 {
				return name + " is opted out of draws — the decision " +
					"is in the ledger"
			}
			return name + " may draw groats per sweep interval — the " +
				"decision is in the ledger"
		})
}

func newGiftCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gift <from> <to> <amount>",
		Short: "move groats between members — the founder's act",
		Long: `gift records one journal entry between members, the
giver's floor checked in the same transaction. The hall's own --floor
gates the giver: the assembly's number is the one the daemon
enforces, and no override rides the call.`,
		GroupID: memberGroup,
		RunE:    wrap(runGift),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("note", "", "one-line note for the journal entry")
	return cmd
}

// giftReply mirrors the hall's POST /gift shape — the fields
// `guild gift` renders. The balances are the hall's best-effort
// echo: a read that failed there leaves the field out, and the
// committed gift stands.
type giftReply struct {
	Entry       int64  `json:"entry"`
	From        string `json:"from"`
	To          string `json:"to"`
	Groats      int64  `json:"groats"`
	Note        string `json:"note,omitempty"`
	FromBalance *int64 `json:"from_balance,omitempty"`
	ToBalance   *int64 `json:"to_balance,omitempty"`
}

func runGift(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) != 3 {
		_ = cmd.Usage()
		return 2
	}
	from, to, amount := args[0], args[1], args[2]
	groats, err := strconv.ParseInt(amount, 10, 64)
	if err != nil || groats <= 0 {
		log.Error("guild: gift: the amount is not a positive number "+
			"of groats", "amount", amount)
		return 2
	}
	note, _ := cmd.Flags().GetString("note")
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	tok, err := memberToken(cfg)
	if err != nil {
		log.Error("guild: gift", "err", err)
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	status, respBody, err := memberCall("POST", hallOf(hall), "/gift",
		tok, map[string]any{
			"from": from, "to": to, "groats": groats, "note": note,
		})
	if err != nil {
		return callFailed(log, "gift", err)
	}
	if status != http.StatusOK {
		return refused(log, "gift", status, respBody)
	}
	var reply giftReply
	if err := json.Unmarshal(respBody, &reply); err != nil {
		log.Error("guild: gift: the hall's answer is not a gift",
			"err", err)
		return 1
	}
	fmt.Printf("gift recorded — entry %d\n", reply.Entry)
	line := fmt.Sprintf("  %s → %s: %d groats",
		reply.From, reply.To, reply.Groats)
	if reply.Note != "" {
		line += fmt.Sprintf(" (%q)", reply.Note)
	}
	fmt.Println(line)
	if reply.FromBalance != nil {
		fmt.Printf("  %s balance: %d groats\n",
			reply.From, *reply.FromBalance)
	}
	if reply.ToBalance != nil {
		fmt.Printf("  %s balance: %d groats\n",
			reply.To, *reply.ToBalance)
	}
	return 0
}
