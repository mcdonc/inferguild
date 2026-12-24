package main

// The founder's catalog verbs (#119's queue client, moved from the
// guildhall binary by #191): proposals, approve, deny — and list
// (#180), the hall's accepted snapshot over HTTP. The founder's
// member token drives every call through the member verbs' plumbing:
// $GUILD_TOKEN, the config file's tokenfile (#226), piped stdin, or
// the masked prompt, never argv. The
// hall holds the queue and the signing key; the verbs supply the
// founder's two policy fields (tier and price) and nothing else.
// "guildhall catalog keygen" stays local — the signing key's mint
// never transits the API.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/mcdonc/inferguild/internal/usage"
	"github.com/mcdonc/inferguild/protocol"
)

// runCatalogQueue dispatches the founder's catalog verbs. `guild
// catalog` with no sub-verb stays the node-side offline view
// (catalog_view.go); these four are the founder's HTTP reads and
// decisions against the running hall.
func runCatalogQueue(log *slog.Logger, args []string) int {
	if len(args) == 0 {
		usageCatalogQueue()
		return 2
	}
	switch args[0] {
	case "proposals":
		return runCatalogProposals(log, args[1:])
	case "approve":
		return runCatalogApprove(log, args[1:])
	case "deny":
		return runCatalogDeny(log, args[1:])
	case "list":
		return runCatalogList(log, args[1:])
	default:
		usageCatalogQueue()
		return 2
	}
}

func usageCatalogQueue() {
	fmt.Fprintln(os.Stderr, "usage: guild catalog proposals --hall <url>\n"+
		"       guild catalog approve <member> <model> [--tier T] "+
		"[--price IN:OUT] [--as ID] --hall <url>\n"+
		"       guild catalog deny <member> <model> --reason \"...\""+
		" --hall <url>\n"+
		"       guild catalog list [--json] --hall <url>")
}

// claimPositionals pulls up to two leading positionals off args —
// the member and model the decision verbs read naturally first
// ("catalog approve alice qwen3-14b-q4 --tier t2") — and returns
// the rest for flag parsing (runLink's pattern: Go's parser stops
// at the first positional).
func claimPositionals(args []string) (member, model string, rest []string) {
	rest = args
	for len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		switch {
		case member == "":
			member = rest[0]
		case model == "":
			model = rest[0]
		default:
			return member, model, rest
		}
		rest = rest[1:]
	}
	return member, model, rest
}

// queueToken resolves the founder's credential on the member verbs'
// rule: GUILD_TOKEN, the config file's tokenfile (#226), piped stdin,
// or the masked prompt — never argv.
func queueToken(log *slog.Logger, verb, tokenfile string) (string, int) {
	key, err := memberToken(tokenfile)
	if err != nil {
		log.Error("guild", "verb", verb, "err", err)
		return "", 2
	}
	return key, 0
}

// runCatalogProposals lists the queue: every open draft, every
// technical field pre-filled, the derived defaults spelled, the
// conflicts named.
func runCatalogProposals(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("catalog proposals")
	usage.Set(fs, "guild catalog proposals --hall <url>")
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
	key, code := queueToken(log, "catalog proposals", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(*hall),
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

// runCatalogApprove blesses one draft: the member+model, the two
// policy fields (absent flags take the hall's derived defaults),
// and --as for the namespaced-id resolution of a conflict.
func runCatalogApprove(log *slog.Logger, args []string) int {
	usageLine := "guild catalog approve <member> <model> " +
		"[--tier T] [--price IN:OUT] [--as ID] --hall <url>"
	fs, hall := memberFlagSet("catalog approve")
	tier := fs.String("tier", "",
		"the tier class the blessed model serves (absent: the hall's "+
			"derived suggestion)")
	price := fs.String("price", "",
		"the price as IN:OUT groats per 1k tokens (absent: the tier's "+
			"column)")
	as := fs.String("as", "",
		"bless under this id when the model's own is taken (the "+
			"collision resolution)")
	usage.Set(fs, usageLine)
	member, model, rest := claimPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	explicit1 := explicitFlags(fs)
	if member == "" && fs.NArg() >= 2 {
		// The pair sat behind flags: claim it and re-parse what
		// follows it, so trailing flags are honored too.
		member, model = fs.Arg(0), fs.Arg(1)
		fs2, hall2 := memberFlagSet("catalog approve")
		// Seed the second pass's hall with the first pass's
		// resolved value: a --hall before the pair parsed in the
		// first pass, and one after the pair parses here — either
		// order must reach the hall the founder named.
		*hall2 = *hall
		// Seed the config path too, so a --config the first pass
		// named is not lost when the second pass builds its own
		// flag set (#226).
		seedConfigPath(fs, fs2)
		fs2.StringVar(tier, "tier", *tier, "")
		fs2.StringVar(price, "price", *price, "")
		fs2.StringVar(as, "as", *as, "")
		usage.Set(fs2, usageLine)
		if err := fs2.Parse(fs.Args()[2:]); err != nil {
			return 2
		}
		fs, hall = fs2, hall2
	}
	// The config overlay (#226) runs once the second pass settled:
	// the merged explicit set guards a --hall set in either pass.
	cfg, cfgCode := overlayMergedConfig(log, fs, explicit1)
	if cfgCode != 0 {
		return cfgCode
	}
	if member == "" || model == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	var priceIn, priceOut *int64
	if *price != "" {
		in, out, err := parsePrice(*price)
		if err != nil {
			log.Error("guild: catalog approve", "err", err)
			return 2
		}
		priceIn, priceOut = &in, &out
	}
	key, code := queueToken(log, "catalog approve", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(*hall),
		"/catalog/proposals/approve", key, map[string]any{
			"member": member, "model": model, "tier": *tier,
			"price_in": priceIn, "price_out": priceOut, "as": *as,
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

// parsePrice splits "IN:OUT" into its two halves; strconv parses
// whole, not prefixes, so trailing junk refuses.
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

// runCatalogDeny refuses one draft: the reason is required, and the
// honest no says why.
func runCatalogDeny(log *slog.Logger, args []string) int {
	usageLine := "guild catalog deny <member> <model>" +
		" --reason \"...\" --hall <url>"
	fs, hall := memberFlagSet("catalog deny")
	reason := fs.String("reason", "",
		"why the draft dies — the member reads it (required)")
	usage.Set(fs, usageLine)
	member, model, rest := claimPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	explicit1 := explicitFlags(fs)
	if member == "" && fs.NArg() >= 2 {
		// The pair sat behind flags: claim it and re-parse what
		// follows it, so trailing flags are honored too.
		member, model = fs.Arg(0), fs.Arg(1)
		fs2, hall2 := memberFlagSet("catalog deny")
		// The same seed as approve's: --hall before or after the
		// pair, one resolved hall.
		*hall2 = *hall
		// The same config seed as approve's (#226).
		seedConfigPath(fs, fs2)
		fs2.StringVar(reason, "reason", *reason, "")
		usage.Set(fs2, usageLine)
		if err := fs2.Parse(fs.Args()[2:]); err != nil {
			return 2
		}
		fs, hall = fs2, hall2
	}
	// The config overlay (#226), as approve's: one merged explicit
	// set guards a --hall set in either pass.
	cfg, cfgCode := overlayMergedConfig(log, fs, explicit1)
	if cfgCode != 0 {
		return cfgCode
	}
	if member == "" || model == "" || *reason == "" || fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	key, code := queueToken(log, "catalog deny", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("POST", hallOf(*hall),
		"/catalog/proposals/deny", key, map[string]string{
			"member": member, "model": model, "reason": *reason,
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

// runCatalogList answers `guild catalog list`: the hall's accepted
// snapshot from GET /catalog, rendered with the same fields the
// offline `guild catalog` prints (catalogview) — the founder
// reading the price list the hall publishes, not the file on some
// machine. --json hands the whole signed shape to an agent or a
// pipe.
func runCatalogList(log *slog.Logger, args []string) int {
	fs, hall := memberFlagSet("catalog list")
	asJSON := fs.Bool("json", false, "print the whole snapshot as JSON")
	usage.Set(fs, "guild catalog list [--json] --hall <url>")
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
	key, code := queueToken(log, "catalog list", cfg.tokenfile)
	if code != 0 {
		return code
	}
	status, body, err := memberCall("GET", hallOf(*hall), "/catalog",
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
	if err := catalogview.Render(catalogOut, v, *asJSON); err != nil {
		log.Error("guild: catalog list", "err", err)
		return 1
	}
	if !*asJSON && len(wire.Catalog.Models) == 0 {
		fmt.Println("(the hall's Book of Rates holds no models)")
	}
	return 0
}
