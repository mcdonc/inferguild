package main

import (
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/apikey"
	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/usage"
	"github.com/mcdonc/inferguild/protocol"
)

// daemonUsage is the summary line the daemon's --help prints first
// (#189). It carries the subcommand section: the one-shot CLIs are
// discoverable from the help alone, each with a one-line purpose —
// the alternative was a bare "usage: guildhall [--flags]" that never
// mentioned them. Fprint prints the summary first, then one block
// per flag; only the first line takes the "usage: " prefix, so the
// section rides the summary's own newlines.
const daemonUsage = "guildhall [--flags]\n" +
	"\n" +
	"subcommands — the one-shot operators; no subcommand, the daemon:\n" +
	"  catalog keygen              mint the catalog's ed25519 signing key\n" +
	"  token issue --member <name> mint a member token — bootstrap, repair\n" +
	"  member elevate <name>       record a late founding-cohort elevation\n" +
	"  member list                 one line per member, with provenance\n" +
	"  member disable <name>       sweep a member out of the credential stores\n" +
	"  gift <from> <to> <amount>   move groats between members — books open\n" +
	"  box                         the common box's depth — the club's account\n" +
	"  sweep [--dry-run]           hand-run sweep — preview or backfill\n" +
	"\n" +
	"the founder's and the members' HTTP acts — the catalog queue,\n" +
	"token mint and revoke, invitations — live in the `guild` command (#191)"

// subcommandExit dispatches the CLI subcommands — the one-shot
// clients and local operators that run instead of becoming the
// server. ran false means no subcommand matched and main parses
// flags as the daemon. A bare first word that is not a subcommand
// is a refused unknown (#189): the daemon takes flags only, so a
// word that is neither flag nor subcommand is a typo or a
// nonexistent command, and the refusal names the set — the
// alternative was a silent fall-through to the daemon that ended
// in the confusing "--tokens is required" boot gate. Each
// branch's story lives with its runner:
// catalog (keygen local, the signing key's mint), key (#53, the
// bootstrap and repair mint), member (#117's elevation, kept
// local by #191's decision — the act that defines the privilege
// set stays outside the privilege set's API). The founder's queue
// verbs, the invitation client, and the founder's token mint and
// revoke moved to the `guild` command's scopes (#191): their
// authority is the founder's member token over the hall's HTTP
// surface, not this machine's disk. Link approval is not here
// either: it is the member token's act, driven by the `guild` CLI
// against the member API (#157, #158).
func subcommandExit(log *slog.Logger) (code int, ran bool) {
	if len(os.Args) <= 1 {
		return 0, false
	}
	switch os.Args[1] {
	case "catalog":
		return runCatalog(log, os.Args[2:]), true
	case "token":
		return runToken(log, os.Args[2:]), true
	case "member":
		return runMember(log, os.Args[2:]), true
	case "gift":
		return runGift(log, os.Args[2:]), true
	case "box":
		return runBox(log, os.Args[2:]), true
	case "sweep":
		return runSweep(log, os.Args[2:]), true
	case "leaderboard":
		return runLeaderboard(log, os.Args[2:]), true
	}
	if !strings.HasPrefix(os.Args[1], "-") {
		log.Error("unknown subcommand — the subcommands are catalog, "+
			"token, member, gift, box, sweep, leaderboard; "+
			"'guildhall --help' lists them",
			"subcommand", os.Args[1])
		return 2, true
	}
	return 0, false
}

// openAuthStores wires the two client-credential stores (#232):
// both live in the ledger, and the files the flags name are
// boot-time seeds — imported once, do-nothing-on-conflict, so a
// live re-mint is never rolled back by a stale file. An authed
// guildhall without a ledger is a boot failure: with no store
// there is nobody to authenticate.
func openAuthStores(cfg serverCfg, led *ledger.Store) (
	membertoken.Store, apikey.Store, int,
) {
	if !cfg.auth {
		return nil, nil, 0
	}
	if led == nil {
		fmt.Fprintln(os.Stderr,
			"guildhall: auth on needs the ledger — --ledger names no store")
		return nil, nil, 1
	}
	if n, err := credstore.ImportMemberTokensFile(
		led, cfg.memberTokensPath,
	); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return nil, nil, 1
	} else if n > 0 {
		fmt.Fprintf(os.Stderr,
			"guildhall: seeded %d member-token hash(es) from the file "+
				"into the ledger\n", n)
	}
	if n, err := credstore.ImportAPIKeysFile(led, cfg.apiKeysPath); err != nil {
		fmt.Fprintf(os.Stderr, "guildhall: %v\n", err)
		return nil, nil, 1
	} else if n > 0 {
		fmt.Fprintf(os.Stderr,
			"guildhall: seeded %d API-key hash(es) from the file "+
				"into the ledger\n", n)
	}
	return credstore.NewMemberTokens(led), credstore.NewAPIKeys(led), 0
}

// strayPositional is the daemon's answer to a positional word left
// over after flag.Parse (#189's second shape): the daemon takes
// flags only, so a word that is neither flag nor subcommand — a
// typo, a misfired command, an argument in the wrong place — is
// refused, not silently ignored. The first-word shape is refused
// earlier, in subcommandExit; this catches the rest
// ("guildhall --addr :1 badsub"), which flag.Parse leaves in
// flag.Args() because parsing stops at the first non-flag word.
func strayPositional(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf(
			"unexpected argument %q — the daemon takes flags only; "+
				"'guildhall --help' lists the subcommands", args[0])
	}
	return nil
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
	ledgerPath string,
	auth bool,
	memberTokensPath, apiKeysPath string,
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
			"--assurance-floor is %q — one of declared, challenge-verified, "+
				"hash-verified (the rungs §3's models[].assurance carries)",
			assuranceFloor,
		)
	}
	if ledgerPath == "" {
		return fmt.Errorf(
			"--ledger is required: the credential stores live in the ledger " +
				"(#232) — the token, member-token, and API-key flags seed it",
		)
	}
	if catalogPath != "" && catalogKeyPath == "" {
		return fmt.Errorf(
			"--catalog needs --catalog-key (the founder curates the file, the key " +
				"signs it)",
		)
	}
	if (tlsCert == "") != (tlsKeyPath == "") {
		return fmt.Errorf(
			"--tls-cert and --tls-key name the pair (the chain the listener serves, " +
				"the key that unlocks it) — give both or neither",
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
			"--challenges needs --catalog-key — the same guild key that signs the " +
				"catalog signs every challenge set (#90)",
		)
	}
	if challengeInterval <= 0 {
		return fmt.Errorf(
			"--challenge-interval is %s; a spot-check cadence must be positive",
			challengeInterval,
		)
	}
	if challengeRotate <= 0 {
		return fmt.Errorf(
			"--challenge-rotate is %s; a rotation cadence must be positive",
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
			"--backup-interval is %s; a snapshot cadence must be positive",
			backupInterval,
		)
	}
	if backupInterval < time.Minute {
		return fmt.Errorf(
			"--backup-interval is %s; the floor is one minute — anything smaller is "+
				"a snapshot storm",
			backupInterval,
		)
	}
	if backupKeep < 1 {
		return fmt.Errorf(
			"--backup-keep is %d; retention never deletes the only copy, so at least "+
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
			"--floor is how negative a balance may go (−100, not 100) — it must be ≤ 0",
		)
	}
	if rate < 0 {
		return fmt.Errorf(
			"--rate cannot be negative — a negative rate would pay members to spend",
		)
	}
	if maxTokens <= 0 {
		return fmt.Errorf(
			"--max-tokens is the worst-case budget a request that omits one is " +
				"priced at — it must be positive",
		)
	}
	if math.IsNaN(maxTokS) || math.IsInf(maxTokS, 0) || maxTokS < 0 {
		return fmt.Errorf(
			"--max-tok-s is the plausibility ceiling in tokens per second — it must " +
				"be zero (unjudged) or a positive finite number",
		)
	}
	return nil
}

// runCatalog implements "guildhall catalog keygen": mints the
// guild's ed25519 signing key — the catalog's trust root (DESIGN:
// one guild key, one trust root). The private key is written
// owner-only and atomically; the public half prints to stdout as
// PEM, for the founder to pin wherever members verify catalogs
// (the daemon reads it with its verify-before-load, the next
// issue). An existing key file is refused: rotating the trust
// root is a deliberate act, not a re-run.
func runCatalog(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall catalog keygen", flag.ContinueOnError)
	out := fs.String(
		"o",
		"catalog-key.pem",
		"output path for the private key (PKCS#8 PEM, written 0600)",
	)
	usage.Set(fs, `usage: guildhall catalog keygen [-o key.pem]`)
	if len(args) == 0 || args[0] != "keygen" {
		fs.Usage()
		return 2
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	pub, err := catalog.GenerateKey(*out)
	if err != nil {
		log.Error("catalog keygen failed", "err", err)
		return 1
	}
	log.Info("key written — the private half never leaves the guildhall",
		"path", *out, "mode", "0600")
	fmt.Println(string(pub))
	return 0
}

// runToken implements "guildhall token issue": the operator's
// member-token surface (#53), a local file operation against the
// member-tokens file
// file — never the running server. The server only reads the file,
// and every lookup re-reads it, so a mint here takes effect at the
// next request with no restart and no race. The revocation half
// moved to "guildhall member disable" (#186): the founder has no
// plaintext to revoke by, and the disable sweep covers the member-tokens file
// file.
func runToken(log *slog.Logger, args []string) int {
	if len(args) == 0 || args[0] != "issue" {
		fmt.Fprintln(
			os.Stderr,
			"usage: guildhall token issue --member <name> [--ledger PATH]",
		)
		return 2
	}
	return runTokenIssue(log, args[1:])
}

// runTokenIssue mints one member token and prints it to stdout —
// the only time the plaintext exists outside the member's client
// config; the ledger's table holds its hash alone.
func runTokenIssue(log *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("guildhall token issue", flag.ContinueOnError)
	member := fs.String(
		"member",
		"",
		"member name to bind the key to (required)",
	)
	ledgerPath := fs.String(
		"ledger",
		"",
		"path to the ledger store (required; the table holds the hash)",
	)
	usage.Set(fs, `usage: guildhall token issue --member <name> --ledger <path>`)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *member == "" || *ledgerPath == "" {
		fs.Usage()
		return 2
	}
	store, err := ledger.Open(*ledgerPath)
	if err != nil {
		log.Error("token issue: opening the ledger", "err", err)
		return 1
	}
	defer store.Close()
	key, err := credstore.NewMemberTokens(store).Issue(*member)
	if err != nil {
		log.Error("token issue: minting the token", "err", err)
		return 1
	}
	log.Info("token issued — printed once, never stored; the table holds "+
		"only its hash", "member", *member, "ledger", *ledgerPath)
	fmt.Println(key)
	return 0
}
