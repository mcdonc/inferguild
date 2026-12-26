package main

// The CLI's shape (issue #290): one cobra tree, one command per
// verb. Help — the usage line, the subcommand list with one-line
// purposes, the per-flag descriptions — is generated from the
// declared tree, so it cannot drift from the commands the way the
// hand-written daemonUsage and usage.Set lines did (#166, #172,
// #189). The daemon's boot code stays where it was; this file
// carries the tree and the exit-code plumbing, and each verb's
// file declares its flags.
//
// The exit codes are the house rule, unchanged: 2 a usage error
// (a bad invocation, an unknown verb or flag, a missing required
// flag), 1 an operational failure (a refused call, an unreadable
// file), 0 success, --help, or --version. Cobra's own refusals
// (an unknown word, an unknown flag) print its error and the usage
// that names the valid set; the runners print their own refusals.

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/halladdr"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/spf13/cobra"
)

// exitCode is the process's exit code for this run: the runners
// set it through wrap, main reads it after the tree finishes.
var exitCode int

func main() {
	os.Exit(execute(newRootCmd()))
}

// execute runs the tree and returns the process's exit code. A
// runner's code travels through exitCode; an error from cobra
// itself (an unknown command, an unknown flag) is a usage error,
// and cobra has already printed the refusal and the usage.
func execute(root *cobra.Command) int {
	exitCode = 0
	if err := root.Execute(); err != nil {
		return 2
	}
	return exitCode
}

// wrap adapts a verb's runner — the exit-code shape the whole
// package speaks — to cobra's RunE. The code lands in exitCode and
// the error stays nil, so cobra prints no refusal of its own: the
// runner printed its own.
//
// The runner's logger (#288) is built here, at execution time,
// against the os.Stderr in effect then. The one-shot operators
// share that text-handler logger; the test helpers swap os.Stderr
// around the tree run, so the log lines ride the swapped pipe and a
// test reads them back.
func wrap(
	run func(*cobra.Command, *slog.Logger, []string) int,
) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		exitCode = run(cmd, log, args)
		return nil
	}
}

// wrapPlain adapts a runner that takes no logger: the daemon builds
// its own inside runServer (#295 kept the daemon's logger its own).
// The code lands in exitCode, the same as wrap.
func wrapPlain(
	run func(*cobra.Command, []string) int,
) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		exitCode = run(cmd, args)
		return nil
	}
}

// parentUsage is the bare-parent shape: a command that carries
// subcommands but takes no act of its own. Run bare, it prints its
// usage — the subcommand list with one-line purposes — and exits 2,
// the code the hand-written usage gave. A stray word never reaches
// it: refuseUnknown has already refused it by name.
func parentUsage(cmd *cobra.Command, args []string) error {
	_ = cmd.Usage()
	exitCode = 2
	return nil
}

// visibleSubcommands are the command's non-hidden subcommand names,
// in the order cobra lists them. Both Args validators name this set
// in their refusals, generated from the tree so neither can drift
// from the commands it describes (#290).
func visibleSubcommands(cmd *cobra.Command) []string {
	var names []string
	for _, c := range cmd.Commands() {
		if c.Hidden {
			continue
		}
		names = append(names, c.Name())
	}
	return names
}

// refuseUnknown is the Args validator for every command that
// carries subcommands: a word that is no subcommand is refused by
// name, and the valid set is named — generated from the tree, so
// the refusal cannot drift from the commands either (#290). Cobra's
// error path prints it with the usage; main exits 2.
func refuseUnknown(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf(
		"unknown command %q — the commands are %s; '%s --help' lists them",
		args[0], strings.Join(visibleSubcommands(cmd), ", "),
		cmd.CommandPath(),
	)
}

// daemonArgs is the root's Args validator: the daemon takes flags
// only, so a word that is neither flag nor subcommand — the first
// word or one left after the flags (#189's two shapes) — is
// refused by name, and the subcommand set is named. The old
// subcommandExit and strayPositional were the same refusal in two
// places; one validator covers both.
func daemonArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf(
		"unknown subcommand %q — the daemon takes flags only; the "+
			"subcommands are %s; 'guildhall --help' lists them",
		args[0], strings.Join(visibleSubcommands(cmd), ", "),
	)
}

// newRootCmd builds the whole tree: the daemon at the root and the
// one-shot operators beneath it. The daemon's flags live on the
// root command; each operator declares its own.
func newRootCmd() *cobra.Command {
	var opts *daemonOpts
	root := &cobra.Command{
		Use:   "guildhall",
		Short: "the guild's server: sign-in, the catalog, routing, the ledger",
		Long: `the guild's server: sign-in, the model catalog, request
routing, and the ledger. No subcommand, the daemon runs; the
one-shot operators below run instead of it.

the founder's and the members' HTTP acts — the catalog queue,
token mint and revoke, invitations — live in the "guild" command
(#191).`,
		Args: daemonArgs,
		RunE: wrapPlain(func(c *cobra.Command, a []string) int {
			return runDaemon(c, a, opts)
		}),
	}
	// The completion command is not one of guildhall's verbs; hiding
	// it keeps it out of the generated help and the Args refusals'
	// valid sets (#290).
	root.CompletionOptions.HiddenDefaultCmd = true
	opts = addDaemonFlags(root)
	root.AddCommand(
		newCatalogCmd(),
		newTokenCmd(),
		newMemberCmd(),
		newGiftCmd(),
		newBoxCmd(),
		newFlaggedCmd(),
		newReverseCmd(),
		newSweepCmd(),
		newLeaderboardCmd(),
	)
	return root
}

// newCatalogCmd: `guildhall catalog keygen` — the catalog's trust
// root (cli.go's runCatalogKeygen).
func newCatalogCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "the catalog's trust root",
		Args:  refuseUnknown,
		RunE:  parentUsage,
	}
	keygen := &cobra.Command{
		Use:   "keygen",
		Short: "mint the catalog's ed25519 signing key",
		RunE:  wrap(runCatalogKeygen),
	}
	keygen.Flags().StringP(
		"output", "o", "catalog-key.pem",
		"output path for the private key (PKCS#8 PEM, written 0600)",
	)
	cmd.AddCommand(keygen)
	return cmd
}

// newTokenCmd: `guildhall token issue` — the bootstrap and repair
// mint (cli.go's runTokenIssue).
func newTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "the member-token bootstrap and repair",
		Args:  refuseUnknown,
		RunE:  parentUsage,
	}
	issue := &cobra.Command{
		Use:   "issue",
		Short: "mint a member token — bootstrap, repair",
		RunE:  wrap(runTokenIssue),
	}
	issue.Flags().String(
		"member", "",
		"member name to bind the key to (required)",
	)
	issue.Flags().String(
		"ledger", "",
		"path to the ledger store (required; the table holds the hash)",
	)
	cmd.AddCommand(issue)
	return cmd
}

// newMemberCmd: `guildhall member ...` — the ledger acts that
// define the privilege set from outside it (member_cli.go).
func newMemberCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "member",
		Short: "the ledger acts that define the privilege set",
		Args:  refuseUnknown,
		RunE:  parentUsage,
	}
	memberFlags := func(c *cobra.Command, withReason bool) {
		c.Flags().String(
			"ledger", "", "path to the ledger store (required)",
		)
		if withReason {
			c.Flags().String(
				"reason", "",
				"the assembly's decision, recorded verbatim (required)",
			)
		}
	}
	elevate := &cobra.Command{
		Use:   "elevate <name>",
		Short: "record a late founding-cohort elevation",
		RunE:  wrap(runMemberElevate),
	}
	memberFlags(elevate, true)
	list := &cobra.Command{
		Use:   "list",
		Short: "one line per member, with provenance",
		RunE:  wrap(runMemberList),
	}
	memberFlags(list, false)
	disable := &cobra.Command{
		Use:   "disable <name>",
		Short: "sweep a member out of the credential stores",
		RunE:  wrap(runMemberDisable),
	}
	memberFlags(disable, false)
	cmd.AddCommand(elevate, list, disable)
	optOut := &cobra.Command{
		Use:   "opt-out <name>",
		Short: "exempt a member from the surplus sweep (#265)",
		RunE: wrap(func(c *cobra.Command, l *slog.Logger, a []string) int {
			return runMemberSweepOptOut(c, l, a, true)
		}),
	}
	memberFlags(optOut, true)
	optIn := &cobra.Command{
		Use:   "opt-in <name>",
		Short: "end the sweep exemption (#265)",
		RunE: wrap(func(c *cobra.Command, l *slog.Logger, a []string) int {
			return runMemberSweepOptOut(c, l, a, false)
		}),
	}
	memberFlags(optIn, true)
	drawCap := &cobra.Command{
		Use:   "draw-cap <name> <cap>",
		Short: "set the per-cycle draw cap (#266)",
		RunE:  wrap(runMemberDrawCap),
	}
	memberFlags(drawCap, true)
	cmd.AddCommand(optOut, optIn, drawCap)
	return cmd
}

// newGiftCmd: `guildhall gift <from> <to> <amount>` — the founder's
// gift (gift.go).
func newGiftCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gift <from> <to> <amount>",
		Short: "move groats between members — books open",
		RunE:  wrap(runGift),
	}
	cmd.Flags().String(
		"ledger", "", "path to the ledger store (required)",
	)
	cmd.Flags().String(
		"note", "", "one-line note for the journal entry",
	)
	cmd.Flags().Int64(
		"floor", -100,
		"the floor for a giver without a floors row — the assembly's "+
			"number, matching the daemon's --floor; ≤ 0",
	)
	return cmd
}

// newBoxCmd: `guildhall box` — the common box's depth (box.go).
func newBoxCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "box",
		Short: "the common box's depth — the club's account",
		RunE:  wrap(runBox),
	}
	cmd.Flags().String(
		"ledger", "", "path to the ledger store (required)",
	)
	return cmd
}

// newFlaggedCmd: `guildhall flagged` — the plausibility review queue
// (flagged.go).
func newFlaggedCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "flagged",
		Short: "the review queue — jobs the plausibility check flagged",
		RunE:  wrap(runFlagged),
	}
	cmd.Flags().String(
		"ledger", "", "path to the ledger store (required)",
	)
	return cmd
}

// newReverseCmd: `guildhall reverse` — the manual reversal of a
// flagged job (reverse.go).
func newReverseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reverse <job>",
		Short: "reverse a flagged job's credit — the founder's undo",
		RunE:  wrap(runReverse),
	}
	cmd.Flags().String(
		"ledger", "", "path to the ledger store (required)",
	)
	return cmd
}

// newSweepCmd: `guildhall sweep` — the hand-run sweep (sweep.go).
func newSweepCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sweep",
		Short: "hand-run sweep — preview or backfill",
		RunE:  wrap(runSweep),
	}
	cmd.Flags().String(
		"ledger", "", "path to the ledger store (required)",
	)
	cmd.Flags().Bool(
		"dry-run", false,
		"show the plan and write nothing — the preview with the books open",
	)
	cmd.Flags().String(
		"day", "",
		"sweep this UTC day (YYYY-MM-DD) — the backfill: replays the "+
			"journal as the day closed, for a day the hall missed; the "+
			"exemptions are read as they stand now",
	)
	cmd.Flags().Duration(
		"interval", defaultSweepInterval,
		"the sweep interval the daemon runs under — the bucket the day "+
			"falls in (default 24h)",
	)
	cmd.Flags().Int64(
		"slice-bp", defaultSweepSliceBP,
		"basis points of each surplus above the keep-back "+
			"(100 = 1%; default 100)",
	)
	cmd.Flags().Int64(
		"keepback", defaultSweepKeepBack,
		"groats of balance kept exempt from the sweep (default 0)",
	)
	return cmd
}

// newLeaderboardCmd: `guildhall leaderboard` — the operator's
// offline board (leaderboard.go).
func newLeaderboardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "leaderboard",
		Short: "the guild's one board: groats released, top places",
		RunE:  wrap(runLeaderboard),
	}
	cmd.Flags().String(
		"ledger", "", "path to the ledger store (required)",
	)
	return cmd
}

// daemonOpts carries the daemon's resolved flag values: the
// scalars as pointers pflag writes during parse, the flag groups
// (#117's invitations, #121's notices, #122's absence doorbell,
// #265's sweep) as their own resolved structs. addDaemonFlags
// declares every flag on the root command and returns the carrier.
type daemonOpts struct {
	addr              *string
	nodeTokensPath    *string
	auth              *bool
	memberTokensPath  *string
	apiKeysPath       *string
	tlsCert           *string
	tlsKeyPath        *string
	ledgerPath        *string
	backupDir         *string
	backupInterval    *time.Duration
	backupKeep        *int
	catalogPath       *string
	catalogKeyPath    *string
	releaseDir        *string
	rate              *int64
	floor             *int64
	drawCapDefault    *int64
	maxTokens         *int
	assuranceFloor    *string
	challengesPath    *string
	challengeInterval *time.Duration
	challengeRotate   *time.Duration
	maxTokS           *float64
	linkBase          *string
	guildName         *string
	configPath        *string
	showVersion       *bool
	inv               *inviteCfg
	notify            *notifyCfg
	absence           *absenceCfg
	sweep             *sweepCfg
}

// addDaemonFlags declares the daemon's whole flag line on the root
// command — the boot flags plus the four flag groups — and returns
// the resolved-value carrier. The descriptions are the ones the
// hand-written flag set carried; the help is generated from them.
func addDaemonFlags(cmd *cobra.Command) *daemonOpts {
	o := &daemonOpts{}
	fs := cmd.Flags()
	o.addr = fs.String("addr", halladdr.Listen(), "listen address")
	o.nodeTokensPath = fs.String(
		"node-tokens",
		"",
		"path to a pre-#232 node-tokens file to seed the ledger from "+
			"(JSON: node_id → token or {token, member}); the seed lands once — "+
			"node tokens live in the ledger, and the member API's "+
			"POST /nodes mints there (#242)",
	)
	o.auth = fs.Bool(
		"auth",
		true,
		"auth on the OpenAI surface (Bearer API keys from --api-keys; a "+
			"request without a valid token — a member token included — gets 401). "+
			"The dev loop passes --auth=false explicitly — auth is the default, "+
			"not the silent mode",
	)
	o.memberTokensPath = fs.String(
		"member-tokens",
		"",
		"path to a pre-#232 member-tokens file to seed the ledger from "+
			"(JSON of token-hash → {member, issued} — hashes only); the seed "+
			"lands once, so a revoke never resurrects; mint with "+
			"'guildhall token issue --member <name> --ledger <path>'",
	)
	o.apiKeysPath = fs.String(
		"api-keys",
		"",
		"path to a pre-#232 api-keys file to seed the ledger from (JSON of "+
			"token-hash → {member, label, issued} — hashes only); the seed lands "+
			"once — the OpenAI surface authenticates from the ledger: the member mints "+
			"with 'guild issue --label <app>', the founder mints for a member "+
			"with 'guild issue --member <name> --label <app>' and revokes "+
			"with 'guild revoke <member> <label>'",
	)
	o.tlsCert = fs.String(
		"tls-cert",
		"",
		"path to the TLS certificate chain (PEM) — with --tls-key, one listener "+
			"serves https/wss; operator-provided certs (ACME stays out: a fronting "+
			"proxy is the other road)",
	)
	o.tlsKeyPath = fs.String(
		"tls-key",
		"",
		"path to the TLS private key (PEM)",
	)
	o.ledgerPath = fs.String(
		"ledger",
		"",
		"path to the ledger store (SQLite: members, floors, the append-only "+
			"journal; the dev member is seeded at boot; the relay writes metering "+
			"rows (#33), spend entries (#34), and plausibility verdicts (#36))",
	)
	o.backupDir = fs.String(
		"backup-dir",
		"",
		"directory for nightly ledger snapshots (VACUUM INTO — a consistent copy "+
			"even under live writes; the guildhall snapshots itself, one less moving "+
			"part; empty: no backups)",
	)
	o.backupInterval = fs.Duration(
		"backup-interval",
		24*time.Hour,
		"time between ledger snapshots when --backup-dir is set (the nightly "+
			"cadence; the first snapshot runs at boot)",
	)
	o.backupKeep = fs.Int(
		"backup-keep",
		14,
		"snapshots kept in --backup-dir; older ones are pruned after each "+
			"snapshot (the newest always survives — retention never deletes the only "+
			"copy)",
	)
	o.catalogPath = fs.String(
		"catalog",
		"",
		"path to the founder-curated catalog file (JSON: version + model "+
			"manifests, PROTOCOL.md §4; loaded, signed, and published to nodes as "+
			"catalog.update — a model with a manifest entry is priced and banded by it)",
	)
	o.catalogKeyPath = fs.String(
		"catalog-key",
		"",
		"path to the guild's ed25519 signing key (PKCS#8 PEM, owner-only 0600; "+
			"signs the catalog — mint one with 'guildhall catalog keygen')",
	)
	o.releaseDir = fs.String(
		"release-dir",
		"",
		"path to the staged release dir (guild tarballs per platform, "+
			"SHA256SUMS, the pinned public key, guild.version; enables the "+
			"release channel: /release/<file> at stable URLs. "+
			"Integrity is checksum coverage at boot — the set's provenance "+
			"lives in wherever it came from (a Nix closure, or your staging)",
	)
	o.rate = fs.Int64(
		"rate",
		1,
		"groats per 1,000 tokens — the default rate for every model (0: the "+
			"guild is free, rows but no entries; per-model rates arrive with the "+
			"Book of Rates)",
	)
	o.floor = fs.Int64(
		"floor",
		-100,
		"groats — the floor for members without a floors row: the assembly's "+
			"number, curated by the founder in phase 0; ≤ 0",
	)
	o.drawCapDefault = fs.Int64(
		"draw-cap-default",
		0,
		"groats — the guild's draw cap for members with no draw_cap row "+
			"(#266): when the floor gate would refuse, the common box funds the "+
			"member up to this cap per sweep interval; 0 until the assembly "+
			"grants one",
	)
	o.maxTokens = fs.Int(
		"max-tokens",
		2048,
		"worst-case tokens a request that omits max_tokens is priced at in the "+
			"floor check",
	)
	o.assuranceFloor = fs.String(
		"assurance-floor",
		"declared",
		"the moot's dispatch floor (#84): the assurance rung — declared, "+
			"challenge-verified, hash-verified — a node's advertised model must meet "+
			"before the relay sends it a job; declared routes every rung the ads "+
			"carry, and a requester may tighten it per request with the "+
			"X-Guild-Assurance-Min header, never loosen it",
	)
	o.challengesPath = fs.String(
		"challenges",
		"",
		"path to the challenge probe file (#90, PROTOCOL.md §9: JSON — per model,"+
			" the pool of probe variants the signed sets are built from; the "+
			"scheduler dispatches them, judges the answers, and mints the "+
			"challenge-verified rung) — needs --catalog-key, the same guild key that "+
			"signs every set",
	)
	o.challengeInterval = fs.Duration(
		"challenge-interval",
		time.Hour,
		"spot-check cadence (#90): how long one challenge answer keeps a "+
			"node+model fresh, and the scheduler's tick — a node that never answers "+
			"hears its set again at every tick; the first tick runs at boot",
	)
	o.challengeRotate = fs.Duration(
		"challenge-rotate",
		24*time.Hour,
		"how often the live challenge set id rotates (#90): a fresh id re-signs "+
			"the set, lapses every verdict earned under the old one, and the nodes "+
			"earn the rung again",
	)
	o.maxTokS = fs.Float64(
		"max-tok-s",
		1e6,
		"tokens per second — the plausibility ceiling for models without a "+
			"catalog entry: a measured delivery rate above it flags the job "+
			"for review (0: unjudged). The default is the test tier, "+
			"generous enough that the mock engine's instant replies pass; "+
			"a model with a manifest entry is banded at its performance-class "+
			"tier instead",
	)
	o.linkBase = fs.String(
		"link-base",
		"",
		"the hall's public base URL (default: http://<addr>) — the origin the "+
			"front pages stamp into their one-liner; a reverse-proxy path "+
			"prefix here (https://host/guildhall) mounts the public pages under "+
			"it too; the proxy must still forward the hall's own routes (/node, "+
			"/v1, /release)",
	)
	o.guildName = fs.String(
		"guild-name",
		"inferguild",
		"the guild's name — the front door's headline (#115); each deployment "+
			"is an inferguild of its own, so the founder names theirs",
	)
	o.configPath = fs.String(
		"config",
		"",
		"path to a YAML config file carrying the hall's settings (#193); an "+
			"explicitly set flag still wins over the file, and with this unset the "+
			"hall boots on flags alone — the dev loop keeps working unchanged",
	)
	o.showVersion = fs.Bool(
		"version", false, "print name and version, exit 0",
	)
	// The invitation flags (#117): the four limits, the founder's
	// name, and the mail relay. Declared and resolved in one place
	// (addInviteFlags); the daemon validates and hands them to the
	// server unchanged.
	o.inv = addInviteFlags(fs)
	// The founder-notice flags (#121): the inbox that turns the
	// doorbell on, and its From override.
	o.notify = addNotifyFlags(fs)
	// The absence doorbell's flags (#122): the two quiet holds and
	// the tick. They ride the notify transport — no inbox, no
	// doorbell.
	o.absence = addAbsenceFlags(fs)
	// The surplus sweep's flags (#265): the interval, the slice, and
	// the keep-back. The assembly sets them; the hall executes.
	o.sweep = addSweepFlags(fs)
	return o
}

// runCatalogKeygen implements "guildhall catalog keygen": mints the
// guild's ed25519 signing key — the catalog's trust root (DESIGN:
// one guild key, one trust root). The private key is written
// owner-only and atomically; the public half prints to stdout as
// PEM, for the founder to pin wherever members verify catalogs
// (the daemon reads it with its verify-before-load, the next
// issue). An existing key file is refused: rotating the trust
// root is a deliberate act, not a re-run.
func runCatalogKeygen(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	out, _ := cmd.Flags().GetString("output")
	pub, err := catalog.GenerateKey(out)
	if err != nil {
		log.Error("catalog keygen failed", "err", err)
		return 1
	}
	log.Info("key written — the private half never leaves the guildhall",
		"path", out, "mode", "0600")
	fmt.Println(string(pub))
	return 0
}

// runTokenIssue implements "guildhall token issue": the operator's
// member-token surface (#53), a local file operation against the
// ledger — never the running server. The server only reads the
// store, and every lookup re-reads it, so a mint here takes effect
// at the next request with no restart and no race. It mints one
// member token and prints it to stdout — the only time the
// plaintext exists outside the member's client config; the
// ledger's table holds its hash alone. The revocation half moved
// to "guildhall member disable" (#186): the founder has no
// plaintext to revoke by, and the disable sweep covers the
// ledger's tables.
func runTokenIssue(cmd *cobra.Command, log *slog.Logger, args []string) int {
	if len(args) > 0 {
		_ = cmd.Usage()
		return 2
	}
	member, _ := cmd.Flags().GetString("member")
	ledgerPath, _ := cmd.Flags().GetString("ledger")
	if member == "" || ledgerPath == "" {
		_ = cmd.Usage()
		return 2
	}
	store, err := ledger.Open(ledgerPath)
	if err != nil {
		log.Error("token issue: opening the ledger", "err", err)
		return 1
	}
	defer store.Close()
	key, err := credstore.NewMemberTokens(store).Issue(member)
	if err != nil {
		log.Error("token issue: minting the token", "err", err)
		return 1
	}
	log.Info("token issued — printed once, never stored; the table holds "+
		"only its hash", "member", member, "ledger", ledgerPath)
	fmt.Println(key)
	return 0
}
