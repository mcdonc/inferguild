package main

import (
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/memberkey"
	"github.com/mcdonc/inferguild/internal/servingtoken"
	"github.com/mcdonc/inferguild/protocol"
)

// openAuthStores opens the two client-credential stores when auth
// is on (#53, #133) — an authed guildhall without either file is a
// boot failure, not an open door. Two credential kinds, two files,
// no cross-use: the member key is the account root (link approval,
// the account page; browser sign-in is #129's), the serving token
// is the OpenAI surface's credential. The files live beside the
// tokens file by
// the same rule. The dev loop (-auth=false) opens neither, and the
// returned code is the boot failure's exit code, 0 on success — the
// caller prints nothing; the open errors carry their own line.
func openAuthStores(cfg serverCfg) (*memberkey.File, *servingtoken.File, int) {
	if !cfg.auth {
		return nil, nil, 0
	}
	keys, err := memberkey.OpenFile(cfg.memberKeysPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return nil, nil, 1
	}
	toks, err := servingtoken.OpenFile(cfg.apiTokensPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return nil, nil, 1
	}
	return keys, toks, 0
}

// validateBootFlags refuses the boot misconfigurations no flag
// combination can mean: the billing gates (validateBillingFlags),
// the stores a mode needs, and the pairs a feature needs — a catalog
// without its key, a TLS listener without its key, and a release dir
// without the guild key that must have signed what it serves. The
// key alone (no catalog) is valid: the release channel and the
// challenge sets need it too. A probe file without its key is
// refused the same way, and a challenge cadence must be positive.
func validateBootFlags(
	tokensPath string,
	auth bool,
	memberKeysPath, apiTokensPath string,
	catalogPath, catalogKeyPath, releaseDir string,
	tlsCert, tlsKeyPath string,
	floor, rate, maxTokens int64,
	maxTokS float64,
	backupDir string,
	backupInterval time.Duration,
	backupKeep int,
	assuranceFloor string,
	challengesPath string,
	challengeInterval, challengeRotate time.Duration,
) error {
	if err := validateBillingFlags(floor, rate, maxTokens, maxTokS); err != nil {
		return err
	}
	if protocol.AssuranceRank(assuranceFloor) < 0 {
		return fmt.Errorf(
			"-assurance-floor is %q — one of declared, challenge-verified, "+
				"hash-verified (the rungs §3's models[].assurance carries)",
			assuranceFloor,
		)
	}
	if tokensPath == "" {
		return fmt.Errorf(
			"-tokens is required (phase-0 manual minting or linking target, " +
				"PROTOCOL.md §2)",
		)
	}
	if auth && memberKeysPath == "" {
		return fmt.Errorf(
			"-auth is on but -member-keys names no store — mint a key ('guildhall " +
				"key issue --member <name>') or pass -auth=false for the dev loop",
		)
	}
	if auth && apiTokensPath == "" {
		return fmt.Errorf(
			"-auth is on but -api-tokens names no store — the OpenAI surface " +
				"authenticates serving tokens (#133); mint one ('guildhall token " +
				"issue --member <name> --label <app>') or pass -auth=false for the " +
				"dev loop",
		)
	}
	if catalogPath != "" && catalogKeyPath == "" {
		return fmt.Errorf(
			"-catalog needs -catalog-key (the founder curates the file, the key " +
				"signs it)",
		)
	}
	if (tlsCert == "") != (tlsKeyPath == "") {
		return fmt.Errorf(
			"-tls-cert and -tls-key name the pair (the chain the listener serves, " +
				"the key that unlocks it) — give both or neither",
		)
	}
	if releaseDir != "" && catalogKeyPath == "" {
		return fmt.Errorf(
			"-release-dir needs -catalog-key — the same guild key that signs the " +
				"catalog must have signed the release set (one guild key, one trust root)",
		)
	}
	if err := validateChallengeFlags(
		challengesPath,
		catalogKeyPath,
		challengeInterval,
		challengeRotate,
	); err != nil {
		return err
	}
	if err := validateBackupFlags(
		backupDir,
		backupInterval,
		backupKeep,
	); err != nil {
		return err
	}
	return nil
}

// validateChallengeFlags refuses the probe file's boot
// misconfigurations (#90): a file without its signing key, and a
// named file with a non-positive cadence.
func validateChallengeFlags(
	challengesPath, catalogKeyPath string,
	challengeInterval, challengeRotate time.Duration,
) error {
	if challengesPath == "" {
		return nil
	}
	if catalogKeyPath == "" {
		return fmt.Errorf(
			"-challenges needs -catalog-key — the same guild key that signs the " +
				"catalog signs every challenge set (#90)",
		)
	}
	if challengeInterval <= 0 {
		return fmt.Errorf(
			"-challenge-interval is %s; a spot-check cadence must be positive",
			challengeInterval,
		)
	}
	if challengeRotate <= 0 {
		return fmt.Errorf(
			"-challenge-rotate is %s; a rotation cadence must be positive",
			challengeRotate,
		)
	}
	return nil
}

// validateBackupFlags refuses the snapshot cadence's boot
// misconfigurations (#56): a non-positive or sub-minute interval,
// and a retention that would delete the only copy.
func validateBackupFlags(
	backupDir string,
	backupInterval time.Duration,
	backupKeep int,
) error {
	if backupDir == "" {
		return nil
	}
	if backupInterval <= 0 {
		return fmt.Errorf(
			"-backup-interval is %s; a snapshot cadence must be positive",
			backupInterval,
		)
	}
	if backupInterval < time.Minute {
		return fmt.Errorf(
			"-backup-interval is %s; the floor is one minute — anything smaller is "+
				"a snapshot storm",
			backupInterval,
		)
	}
	if backupKeep < 1 {
		return fmt.Errorf(
			"-backup-keep is %d; retention never deletes the only copy, so at least "+
				"one snapshot is kept",
			backupKeep,
		)
	}
	return nil
}

// validateBillingFlags refuses the misconfigurations a floor, a
// rate, a budget, or a band cannot mean: a positive floor is a
// minimum balance, not a limit, and would 402 every member at
// balance zero forever; a negative rate would pay members to
// spend; a non-positive worst-case budget would price every
// request that omits max_tokens at zero — the exact dodge the
// estimate exists to close; a negative or non-finite band ceiling
// is silently unjudged otherwise (0 alone means unjudged).
func validateBillingFlags(floor, rate, maxTokens int64, maxTokS float64) error {
	if floor > 0 {
		return fmt.Errorf(
			"-floor is how negative a balance may go (−100, not 100) — it must be ≤ 0",
		)
	}
	if rate < 0 {
		return fmt.Errorf(
			"-rate cannot be negative — a negative rate would pay members to spend",
		)
	}
	if maxTokens <= 0 {
		return fmt.Errorf(
			"-max-tokens is the worst-case budget a request that omits one is " +
				"priced at — it must be positive",
		)
	}
	if math.IsNaN(maxTokS) || math.IsInf(maxTokS, 0) || maxTokS < 0 {
		return fmt.Errorf(
			"-max-tok-s is the plausibility ceiling in tokens per second — it must " +
				"be zero (unjudged) or a positive finite number",
		)
	}
	return nil
}

// runCatalog implements "guildhall catalog keygen": mints the
// guild's ed25519 signing key — the catalog's trust root and the
// same key discipline the engine-signing script holds (DESIGN:
// one guild key, one trust root). The private key is written
// owner-only and atomically; the public half prints to stdout as
// PEM, for the founder to pin wherever members verify catalogs
// (the daemon reads it with its verify-before-load, the next
// issue). An existing key file is refused: rotating the trust
// root is a deliberate act, not a re-run.
func runCatalog(args []string) int {
	fs := flag.NewFlagSet("guildhall catalog keygen", flag.ContinueOnError)
	out := fs.String(
		"o",
		"catalog-key.pem",
		"output path for the private key (PKCS#8 PEM, written 0600)",
	)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: guildhall catalog keygen [-o key.pem]")
		fs.PrintDefaults()
	}
	if len(args) == 0 || args[0] != "keygen" {
		fs.Usage()
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	pub, err := catalog.GenerateKey(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: keygen: %v\n", err)
		return 1
	}
	fmt.Fprintf(
		os.Stderr,
		"guildhall: key written: %s (0600) — the private half never leaves the "+
			"guildhall\n",
		*out,
	)
	fmt.Println(string(pub))
	return 0
}

// runKey implements "guildhall key issue" and "guildhall key
// revoke": the operator's member-key surface (#53), a local file
// operation against the keys file — never the running server. The
// server only reads the file, and every lookup re-reads it, so a
// mint or revocation here takes effect at the next request with no
// restart and no race.
func runKey(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall key issue --member <name> [--keys keys.json]\n       "+
				"guildhall key revoke <key> [--keys keys.json]",
		)
		return 2
	}
	switch args[0] {
	case "issue":
		return runKeyIssue(args[1:])
	case "revoke":
		return runKeyRevoke(args[1:])
	default:
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall key issue --member <name> [--keys keys.json]\n       "+
				"guildhall key revoke <key> [--keys keys.json]",
		)
		return 2
	}
}

// runKeyIssue mints one member key and prints it to stdout — the
// only time the plaintext exists outside the member's client
// config; the keys file holds its hash alone.
func runKeyIssue(args []string) int {
	fs := flag.NewFlagSet("guildhall key issue", flag.ContinueOnError)
	member := fs.String(
		"member",
		"",
		"member name to bind the key to (required)",
	)
	keys := fs.String(
		"keys",
		"dev/keys.json",
		"path to the member-keys file (0600, created when missing)",
	)
	fs.Usage = func() {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall key issue --member <name> [--keys keys.json]",
		)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *member == "" {
		fs.Usage()
		return 2
	}
	store, err := memberkey.CreateFile(*keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key issue: %v\n", err)
		return 1
	}
	key, err := store.Issue(*member)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key issue: %v\n", err)
		return 1
	}
	// The resolved path rides the message: a mint from the wrong
	// directory creates a store the running server is not reading,
	// and every request 401s with no hint why — unless the operator
	// can see which file holds the hash (review finding).
	path, _ := filepath.Abs(*keys)
	fmt.Fprintf(
		os.Stderr,
		"guildhall: key issued for %s in %s — printed once, never stored; the "+
			"file holds only its hash\n",
		*member,
		path,
	)
	fmt.Println(key)
	return 0
}

// runKeyRevoke deletes one key by its plaintext: the same string
// the issue printed. The next request carrying it gets 401 — the
// store keeps no cache, so the revocation cannot go stale.
func runKeyRevoke(args []string) int {
	fs := flag.NewFlagSet("guildhall key revoke", flag.ContinueOnError)
	keys := fs.String("keys", "dev/keys.json", "path to the member-keys file")
	fs.Usage = func() {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall key revoke <key> [--keys keys.json]",
		)
		fs.PrintDefaults()
	}
	// The key is positional and reads naturally first ("key revoke
	// mk_…"), but Go's flag parsing stops at the first positional —
	// pull it out before parsing, as runLink does.
	rest := args
	var key string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		key, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if key == "" && fs.NArg() == 1 {
		key = fs.Arg(0)
	}
	if key == "" {
		fs.Usage()
		return 2
	}
	store, err := memberkey.OpenFile(*keys)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key revoke: %v\n", err)
		return 1
	}
	if err := store.Revoke(key); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: key revoke: %v\n", err)
		return 1
	}
	path, _ := filepath.Abs(*keys)
	fmt.Fprintf(os.Stderr, "guildhall: revoked one key from %s\n", path)
	fmt.Println("revoked — the key stops answering at the next request")
	return 0
}

// runToken implements "guildhall token issue" and "guildhall token
// revoke": the operator's serving-token surface (#133), a local
// file operation against the -api-tokens file — never the running
// server, the same shape runKey holds. The server only reads the
// file, and every lookup re-reads it, so a mint or revocation here
// takes effect at the next request with no restart and no race.
func runToken(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall token issue --member <name> --label <app> "+
				"[--api-tokens tokens.json]\n       "+
				"guildhall token revoke <token> [--api-tokens tokens.json]",
		)
		return 2
	}
	switch args[0] {
	case "issue":
		return runTokenIssue(args[1:])
	case "revoke":
		return runTokenRevoke(args[1:])
	default:
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall token issue --member <name> --label <app> "+
				"[--api-tokens tokens.json]\n       "+
				"guildhall token revoke <token> [--api-tokens tokens.json]",
		)
		return 2
	}
}

// runTokenIssue mints one serving token and prints it to stdout —
// the only time the plaintext exists outside the app's config; the
// tokens file holds its hash alone. The label is required: it is
// the leak-attribution word the metering row and the request log
// carry, and the revoke story's mental index ("which app leaked?").
func runTokenIssue(args []string) int {
	fs := flag.NewFlagSet("guildhall token issue", flag.ContinueOnError)
	member := fs.String(
		"member",
		"",
		"member name to bind the token to (required)",
	)
	label := fs.String(
		"label",
		"",
		"the app the token names — the metering row and the request log carry "+
			"it, so a leak is attributable (required; one plain word)",
	)
	tokens := fs.String(
		"api-tokens",
		"dev/api-tokens.json",
		"path to the serving-tokens file (0600, created when missing)",
	)
	fs.Usage = func() {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall token issue --member <name> --label <app> "+
				"[--api-tokens tokens.json]",
		)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *member == "" || *label == "" {
		fs.Usage()
		return 2
	}
	store, err := servingtoken.CreateFile(*tokens)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: token issue: %v\n", err)
		return 1
	}
	tok, err := store.Issue(*member, *label)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: token issue: %v\n", err)
		return 1
	}
	// The resolved path rides the message: a mint from the wrong
	// directory creates a store the running server is not reading,
	// and every request 401s with no hint why — unless the operator
	// can see which file holds the hash (the key CLI's finding).
	path, _ := filepath.Abs(*tokens)
	fmt.Fprintf(
		os.Stderr,
		"guildhall: serving token issued for %s (%s) in %s — printed once, "+
			"never stored; the file holds only its hash\n",
		*member,
		*label,
		path,
	)
	fmt.Println(tok)
	return 0
}

// runTokenRevoke deletes one token by its plaintext: the same
// string the issue printed. The next request carrying it gets 401 —
// the store keeps no cache, so the revocation cannot go stale. The
// member key, the account, and the member's other tokens stand.
func runTokenRevoke(args []string) int {
	fs := flag.NewFlagSet("guildhall token revoke", flag.ContinueOnError)
	tokens := fs.String(
		"api-tokens",
		"dev/api-tokens.json",
		"path to the serving-tokens file",
	)
	fs.Usage = func() {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall token revoke <token> [--api-tokens tokens.json]",
		)
		fs.PrintDefaults()
	}
	// The token is positional and reads naturally first ("token
	// revoke st_…"), but Go's flag parsing stops at the first
	// positional — pull it out before parsing, as runKeyRevoke does.
	rest := args
	var tok string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		tok, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if tok == "" && fs.NArg() == 1 {
		tok = fs.Arg(0)
	}
	if tok == "" {
		fs.Usage()
		return 2
	}
	store, err := servingtoken.OpenFile(*tokens)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: token revoke: %v\n", err)
		return 1
	}
	if err := store.Revoke(tok); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: token revoke: %v\n", err)
		return 1
	}
	path, _ := filepath.Abs(*tokens)
	fmt.Fprintf(os.Stderr, "guildhall: revoked one serving token from %s\n", path)
	fmt.Println("revoked — the token stops answering at the next request; the " +
		"member key and the account stand")
	return 0
}

// runLink implements "guildhall link approve <code> --member <name>":
// §2's approval step, operator-shaped in phase 0 (the member's
// browser page arrives with sign-in). It posts to the running
// guildhall's approve route — the server stays the only writer of
// the tokens file, so an approval never races a mint.
func runLink(args []string) int {
	fs := flag.NewFlagSet("guildhall link approve", flag.ContinueOnError)
	member := fs.String(
		"member",
		"",
		"member name to bind the node to (required)",
	)
	addr := fs.String(
		"addr",
		"127.0.0.1:8080",
		"the running guildhall's address",
	)
	scheme := fs.String(
		"scheme",
		"http",
		"the guildhall's scheme (https when it serves TLS)",
	)
	fs.Usage = func() {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall link approve <code> --member <name> [--addr host:port]",
		)
		fs.PrintDefaults()
	}
	if len(args) == 0 || args[0] != "approve" {
		fs.Usage()
		return 2
	}
	// The code is positional and the CLI reads naturally with it
	// first ("link approve ABCD-1234 --member alice"), but Go's
	// flag parsing stops at the first positional — so pull a
	// leading positional out before parsing; a trailing one still
	// works through fs.Arg.
	rest := args[1:]
	var code string
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		code, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if code == "" && fs.NArg() == 1 {
		code = fs.Arg(0)
	}
	if code == "" || *member == "" {
		fs.Usage()
		return 2
	}

	form := url.Values{"member": {*member}}
	endpoint := fmt.Sprintf("%s://%s/link/%s/approve", *scheme, *addr, code)
	// Bounded: a wedged guildhall fails the CLI in 10s, not never
	// (review nit — the default client has no timeout).
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(
		endpoint,
		"application/x-www-form-urlencoded",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: approve %s: %v\n", code, err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := strings.TrimSpace(string(body))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(
			os.Stderr,
			"guildhall: approve %s: %s: %s\n",
			code,
			resp.Status,
			text,
		)
		return 1
	}
	fmt.Println(text)
	return 0
}
