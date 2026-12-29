package main

// The founder's catalog verbs (#119's queue client, moved from the
// guildhall binary by #191): proposals, approve, deny — and list
// (#180), the hall's accepted snapshot over HTTP — beside the
// member's delist (#473), the merge in reverse at any member's
// hand. The founder's member token drives the queue verbs through
// the member verbs' plumbing:
// $GUILD_TOKEN, the config's token or tokenfile (#226, #330), piped
// stdin, or the masked prompt, never argv. The
// hall holds the queue and the signing key; the verbs supply the
// founder's two policy fields (tier and price) and nothing else.
// "guildhall catalog keygen" stays local — the signing key's mint
// never transits the API.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/mcdonc/inferguild/protocol"
	"github.com/spf13/cobra"
)

// The command tree (issue #290): the four queue verbs are cobra
// subcommands of `guild catalog`. The pair-behind-flags two-pass
// parse the hand-written dispatch carried is gone: cobra's parser
// takes the flags wherever they sit and the member and model as
// positionals, so `catalog approve alice model --tier t2` and
// `catalog approve --tier t2 alice model` are one path.

func newCatalogProposalsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "proposals",
		Short: "list the model-proposal queue — every open draft",
		RunE:  wrap(runCatalogProposals),
	}
	addMemberFlags(cmd)
	return cmd
}

func newCatalogApproveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approve <member> <model>",
		Short: "bless one draft — the tier and price defaults are the hall's",
		RunE:  wrap(runCatalogApprove),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("tier", "",
		"the tier class the blessed model serves (absent: the hall's "+
			"derived suggestion)")
	cmd.Flags().String("price", "",
		"the price as IN:OUT groats per 1k tokens (absent: the tier's "+
			"column)")
	cmd.Flags().String("as", "",
		"bless under this id when the model's own is taken (the "+
			"collision resolution)")
	return cmd
}

func newCatalogDenyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deny <member> <model>",
		Short: "refuse one draft — the reason rides to the member",
		RunE:  wrap(runCatalogDeny),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("reason", "",
		"why the draft dies — the member reads it (required)")
	return cmd
}

func newCatalogListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "the hall's accepted Book of Rates over HTTP",
		RunE:  wrap(runCatalogList),
	}
	addMemberFlags(cmd)
	cmd.Flags().Bool("json", false, "print the whole snapshot as JSON")
	return cmd
}

func newCatalogDelistCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "delist <model>",
		Short: "pull your own model out of the Book of Rates",
		Long: `delist pulls one entry out of the catalog — the merge the
founder's approve runs, in reverse, at the member's own hand. The
member token gates the call; the hall answers "their own model"
from the blessing's provenance, and an entry the founder added by
hand has no owner and is refused.

The nodes serving the model drop it from the advertisement within
the catalog watch's poll interval, without a restart. The hall also
tells the member's connected nodes to drop the model from their
engine config, so a restart does not re-propose it. A machine that
was offline is not reached: reconnecting stops it advertising the
model, but its engine config keeps the model until you remove it by
hand. A config whose last model is the delisted one keeps it rather
than leave the config unbootable — drop that model by hand.`,
		RunE: wrap(runCatalogDelist),
	}
	addMemberFlags(cmd)
	return cmd
}

func queueToken(
	log *slog.Logger, verb string, cfg *memberConfig,
) (string, int) {
	key, err := memberToken(cfg)
	if err != nil {
		log.Error("guild", "verb", verb, "err", err)
		return "", 2
	}
	return key, 0
}

func runCatalogProposals(
	cmd *cobra.Command, log *slog.Logger, args []string,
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
	key, code := queueToken(log, "catalog proposals", cfg)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(hall),
		"/catalog/proposals", key, nil)
	if err != nil {
		return callFailed(log, "catalog proposals", err)
	}
	if status != http.StatusOK {
		return refused(log, "catalog proposals", status, body)
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}

func runCatalogApprove(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	// The member and model read naturally first; cobra's parser
	// takes the flags wherever they sit, so the pair may follow
	// them too.
	if len(args) < 2 || len(args) > 2 {
		_ = cmd.Usage()
		return 2
	}
	member, model := args[0], args[1]
	hall, _ := cmd.Flags().GetString("hall")
	tier, _ := cmd.Flags().GetString("tier")
	price, _ := cmd.Flags().GetString("price")
	as, _ := cmd.Flags().GetString("as")
	var priceIn, priceOut *int64
	if price != "" {
		in, out, err := parsePrice(price)
		if err != nil {
			log.Error("guild: catalog approve", "err", err)
			return 2
		}
		priceIn, priceOut = &in, &out
	}
	key, code := queueToken(log, "catalog approve", cfg)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(hall),
		"/catalog/proposals/approve", key, map[string]any{
			"member": member, "model": model, "tier": tier,
			"price_in": priceIn, "price_out": priceOut, "as": as,
		})
	if err != nil {
		return callFailed(log, "catalog approve", err)
	}
	if status != http.StatusOK {
		return refused(log, "catalog approve", status, body)
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}

func parsePrice(s string) (int64, int64, error) {
	halves := strings.SplitN(s, ":", 2)
	if len(halves) != 2 {
		return 0, 0, fmt.Errorf("the price is IN:OUT, not %q", s)
	}
	in, err := strconv.ParseInt(halves[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("the price's in half: %w", err)
	}
	out, err := strconv.ParseInt(halves[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("the price's out half: %w", err)
	}
	return in, out, nil
}

func runCatalogDeny(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) < 2 || len(args) > 2 {
		_ = cmd.Usage()
		return 2
	}
	member, model := args[0], args[1]
	reason, _ := cmd.Flags().GetString("reason")
	if reason == "" {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	key, code := queueToken(log, "catalog deny", cfg)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(hall),
		"/catalog/proposals/deny", key, map[string]string{
			"member": member, "model": model, "reason": reason,
		})
	if err != nil {
		return callFailed(log, "catalog deny", err)
	}
	if status != http.StatusOK {
		return refused(log, "catalog deny", status, body)
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}

func runCatalogDelist(
	cmd *cobra.Command, log *slog.Logger, args []string,
) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) != 1 {
		_ = cmd.Usage()
		return 2
	}
	model := args[0]
	hall, _ := cmd.Flags().GetString("hall")
	key, code := queueToken(log, "catalog delist", cfg)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(hall),
		"/catalog/delist", key, map[string]string{"model": model})
	if err != nil {
		return callFailed(log, "catalog delist", err)
	}
	if status != http.StatusOK {
		return refused(log, "catalog delist", status, body)
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}

func runCatalogList(cmd *cobra.Command, log *slog.Logger, args []string) int {
	cfg, cfgCode := applyMemberConfig(log, cmd)
	if cfgCode != 0 {
		return cfgCode
	}
	if len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	hall, _ := cmd.Flags().GetString("hall")
	asJSON, _ := cmd.Flags().GetBool("json")
	key, code := queueToken(log, "catalog list", cfg)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(hall), "/catalog",
		key, nil)
	if err != nil {
		return callFailed(log, "catalog list", err)
	}
	if status != http.StatusOK {
		return refused(log, "catalog list", status, body)
	}
	var wire struct {
		CatalogVersion int              `json:"catalog_version"`
		Signature      string           `json:"signature"`
		Catalog        protocol.Catalog `json:"catalog"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		log.Error("guild: catalog list: parse /catalog", "err", err)
		return 1
	}
	v := catalogview.New(wire.CatalogVersion, wire.Catalog, wire.Signature)
	if err := catalogview.Render(catalogOut, v, asJSON); err != nil {
		log.Error("guild: catalog list", "err", err)
		return 1
	}
	if !asJSON && len(wire.Catalog.Models) == 0 {
		fmt.Println("(the hall's Book of Rates holds no models)")
	}
	return 0
}
