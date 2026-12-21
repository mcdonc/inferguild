// The founder's catalog-proposal CLI (#119): list, approve, deny —
// an HTTP client of the running guildhall, the "guildhall link
// approve" pattern. The hall holds the queue and the signing key;
// the CLI supplies the founder's two policy fields and nothing
// else. "guildhall catalog keygen" stays the local mint this verb
// group always had.

package main

import (
	"encoding/json"
	"flag"

	"fmt"
	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/mcdonc/inferguild/internal/usage"
	"github.com/mcdonc/inferguild/protocol"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// runCatalogQueue dispatches the operator's queue verbs: proposals,
// approve, deny — and list (#180), the read side: the hall's own
// accepted snapshot, rendered by the same fields the member-side
// `guild catalog` prints. keygen is not one of them — main hands it
// to runCatalog before this router runs.
func runCatalogQueue(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, catalogQueueUsage)
		return 2
	}
	switch args[0] {
	case "proposals":
		return runCatalogProposals(args[1:])
	case "approve":
		return runCatalogApprove(args[1:])
	case "deny":
		return runCatalogDeny(args[1:])
	case "list":
		return runCatalogList(args[1:])
	default:
		fmt.Fprintln(os.Stderr, catalogQueueUsage)
		return 2
	}
}

const catalogQueueUsage = "usage: guildhall catalog list [--json] " +
	"[--addr host:port] [--scheme http|https]\n" +
	"       guildhall catalog proposals [--addr host:port]\n" +
	"       guildhall catalog approve <member> <model> [--tier T] " +
	"[--price IN:OUT] [--as ID] [--addr host:port]\n" +
	"       guildhall catalog deny <member> <model> --reason \"...\" " +
	"[--addr host:port]"

// claimPositionals pulls up to two leading positionals off args —
// the member and model the queue verbs read naturally first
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

// queueOpts is the queue verbs' resolved flags: the transport
// every verb shares, plus the verb's own fields.
type queueOpts struct {
	addr   string
	scheme string
	tier   string
	price  string
	as     string
	reason string
}

// addAddrFlags declares the transport flags onto o via fs.
func addAddrFlags(fs *flag.FlagSet, o *queueOpts) {
	fs.StringVar(&o.addr, "addr", "127.0.0.1:8080",
		"the running guildhall's address")
	fs.StringVar(&o.scheme, "scheme", "http",
		"the guildhall's scheme (https when it serves TLS)")
}

func catalogGet(addr, scheme, path string) (int, []byte, error) {
	req, err := http.NewRequest(
		http.MethodGet, scheme+"://"+addr+path, nil,
	)
	if err != nil {
		return 0, nil, err
	}
	return doCatalog(req)
}

// catalogPost is one POST with a JSON body.
func catalogPost(
	addr, scheme, path string,
	body any,
) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(
		http.MethodPost, scheme+"://"+addr+path,
		strings.NewReader(string(b)),
	)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return doCatalog(req)
}

// doCatalog performs one bounded call: a wedged hall fails the CLI
// in 10s, not never (runLink's budget, kept).
func doCatalog(req *http.Request) (int, []byte, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// fail prints one failed call's status and body text.
func catalogFail(what string, status int, body []byte) int {
	fmt.Fprintf(os.Stderr, "guildhall: %s: %d: %s\n",
		what, status, strings.TrimSpace(string(body)))
	return 1
}

// runCatalogList answers `guildhall catalog list`: the hall's
// accepted snapshot from GET /catalog, rendered with the same
// fields the member-side `guild catalog` prints (catalogview) —
// the operator reading the price list the guild publishes, not
// eyeballing the repo's deploy/catalog.json. --json hands the
// whole signed shape to an agent or a pipe.
func runCatalogList(args []string) int {
	fs := flag.NewFlagSet("guildhall catalog list", flag.ContinueOnError)
	var o queueOpts
	addAddrFlags(fs, &o)
	asJSON := fs.Bool("json", false, "print the whole snapshot as JSON")
	usage.Set(fs, `usage: guildhall catalog list [--json] `+
		`[--addr host:port] [--scheme http|https]`)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	status, body, err := catalogGet(o.addr, o.scheme, "/catalog")
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: list: %v\n", err)
		return 1
	}
	if status != http.StatusOK {
		return catalogFail("list", status, body)
	}
	var wire struct {
		CatalogVersion int              `json:"catalog_version"`
		Signature      string           `json:"signature"`
		Catalog        protocol.Catalog `json:"catalog"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: list: parse /catalog: %v\n", err)
		return 1
	}
	v := catalogview.New(wire.CatalogVersion, wire.Catalog, wire.Signature)
	if err := catalogview.Render(os.Stdout, v, *asJSON); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: list: %v\n", err)
		return 1
	}
	if !*asJSON && len(wire.Catalog.Models) == 0 {
		fmt.Println("(the hall's Book of Rates holds no models)")
	}
	return 0
}

// runCatalogProposals lists the queue: every open draft, every
// technical field pre-filled, the derived defaults spelled, the
// conflicts named.
func runCatalogProposals(args []string) int {
	fs := flag.NewFlagSet("guildhall catalog proposals", flag.ContinueOnError)
	var o queueOpts
	addAddrFlags(fs, &o)
	usage.Set(fs, `usage: guildhall catalog proposals [--addr host:port]`)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	status, body, err := catalogGet(o.addr, o.scheme, "/catalog/proposals")
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: proposals: %v\n", err)
		return 1
	}
	if status != http.StatusOK {
		return catalogFail("proposals", status, body)
	}
	fmt.Println(strings.TrimSpace(string(body)))
	return 0
}

// runCatalogApprove blesses one draft: the member+model, the two
// policy fields (absent flags take the hall's derived defaults),
// and --as for the namespaced-id resolution of a conflict.
func runCatalogApprove(args []string) int {
	usage := func() {
		fmt.Fprintln(os.Stderr,
			"usage: guildhall catalog approve <member> <model> [--tier T] "+
				"[--price IN:OUT] [--as ID] [--addr host:port]")
	}
	fs := flag.NewFlagSet("guildhall catalog approve", flag.ContinueOnError)
	o := &queueOpts{}
	addAddrFlags(fs, o)
	tier := fs.String("tier", "",
		"the performance class (t1–t5; default: derived from the draft's "+
			"measured size, context, and quant)")
	price := fs.String("price", "",
		"groats per K-token, in:out (e.g. 2:4; default: the suggested "+
			"tier's table price, doubled when the quant is "+
			"high-precision)")
	as := fs.String("as", "",
		"bless under this id instead of the draft's — the namespaced-id "+
			"resolution of a catalog conflict")
	fs.Usage = usage

	member, model, rest := claimPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if member == "" && len(fs.Args()) >= 2 {
		// The pair sat behind flags: claim it and re-parse what
		// follows it, so trailing flags are honored too.
		member, model = fs.Args()[0], fs.Args()[1]
		fs2 := flag.NewFlagSet("guildhall catalog approve",
			flag.ContinueOnError)
		o2 := &queueOpts{}
		addAddrFlags(fs2, o2)
		fs2.StringVar(tier, "tier", *tier, "")
		fs2.StringVar(price, "price", *price, "")
		fs2.StringVar(as, "as", *as, "")
		fs2.Usage = usage
		if err := fs2.Parse(fs.Args()[2:]); err != nil {
			return 2
		}
		o = o2
	}
	if member == "" || model == "" {
		usage()
		return 2
	}
	body, code := approveBodyOf(*tier, *price, *as, member, model)
	if code != 0 {
		return code
	}
	status, respBody, err := catalogPost(
		o.addr, o.scheme, "/catalog/proposals/approve", body,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: approve: %v\n", err)
		return 1
	}
	if status != http.StatusOK {
		return catalogFail("approve "+member+"/"+model, status, respBody)
	}
	fmt.Println(strings.TrimSpace(string(respBody)))
	return 0
}

// approveBodyOf assembles the approve call's JSON from the flags:
// the member+model plus the two policy fields when given, and the
// namespaced id when the founder resolves a conflict. code is 2
// (a flag the CLI refuses) or 0.
func approveBodyOf(
	tier, price, as, member, model string,
) (map[string]any, int) {
	body := map[string]any{"member": member, "model": model}
	if tier != "" {
		body["tier"] = tier
	}
	if price != "" {
		in, out, err := parsePrice(price)
		if err != nil {
			fmt.Fprintf(os.Stderr, "guildhall: approve: %v\n", err)
			return nil, 2
		}
		body["price_in"] = in
		body["price_out"] = out
	}
	if as != "" {
		body["as"] = as
	}
	return body, 0
}

// parsePrice splits "in:out" into its halves; both must parse whole
// (strconv, so trailing junk refuses) and be non-negative — a
// negative rate would pay members to spend.
func parsePrice(s string) (int64, int64, error) {
	inS, outS, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, fmt.Errorf(
			"--price is in:out (e.g. 2:4), got %q", s,
		)
	}
	in, err := strconv.ParseInt(inS, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("--price in half %q is not a number", inS)
	}
	out, err := strconv.ParseInt(outS, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("--price out half %q is not a number", outS)
	}
	if in < 0 || out < 0 {
		return 0, 0, fmt.Errorf(
			"--price halves cannot be negative — groats per K-token never " +
				"pay members to spend",
		)
	}
	return in, out, nil
}

// runCatalogDeny refuses one draft: the reason is required, and the
// hall records it beside the row — the honest no.
func runCatalogDeny(args []string) int {
	usage := func() {
		fmt.Fprintln(os.Stderr,
			"usage: guildhall catalog deny <member> <model> --reason \"...\""+
				" [--addr host:port]")
	}
	fs := flag.NewFlagSet("guildhall catalog deny", flag.ContinueOnError)
	o := &queueOpts{}
	addAddrFlags(fs, o)
	reason := fs.String("reason", "",
		"why the proposal is refused (required — the member reads it)")
	fs.Usage = usage

	member, model, rest := claimPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if member == "" && len(fs.Args()) >= 2 {
		member, model = fs.Args()[0], fs.Args()[1]
		fs2 := flag.NewFlagSet("guildhall catalog deny", flag.ContinueOnError)
		o2 := &queueOpts{}
		addAddrFlags(fs2, o2)
		fs2.StringVar(reason, "reason", *reason, "")
		fs2.Usage = usage
		if err := fs2.Parse(fs.Args()[2:]); err != nil {
			return 2
		}
		o = o2
	}
	if member == "" || model == "" {
		usage()
		return 2
	}
	if *reason == "" {
		fmt.Fprintln(os.Stderr,
			"guildhall: a deny carries its reason — the honest no says why")
		usage()
		return 2
	}
	status, respBody, err := catalogPost(
		o.addr, o.scheme, "/catalog/proposals/deny",
		map[string]any{
			"member": member, "model": model, "reason": *reason,
		},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: deny: %v\n", err)
		return 1
	}
	if status != http.StatusOK {
		return catalogFail("deny "+member+"/"+model, status, respBody)
	}
	fmt.Println(strings.TrimSpace(string(respBody)))
	return 0
}
