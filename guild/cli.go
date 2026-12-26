package main

// The CLI's shape (issue #290): one cobra tree, one command per
// verb. Help — the usage line, the subcommand list with one-line
// purposes, the per-flag descriptions — is generated from the
// declared tree, so it cannot drift from the commands the way the
// hand-written usageText did (#166, #172, #189). The verbs' own
// code stays where it was; this file carries the tree and the
// exit-code plumbing, and each verb's file declares its flags.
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

	"github.com/mcdonc/inferguild/internal/halladdr"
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
// against the os.Stderr in effect then. The daemon and the CLI
// verbs share that one text-handler logger; the test helpers swap
// os.Stderr around the tree run, so the log lines ride the swapped
// pipe and a test reads them back.
func wrap(
	run func(*cobra.Command, *slog.Logger, []string) int,
) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		exitCode = run(cmd, log, args)
		return nil
	}
}

// wrapPlain adapts a runner that takes no logger: the catalog
// view writes its refusals to the injected catalogErr and the
// setup verbs through the setup note channel, both left as they
// were (#288 kept those two off the logger). The code lands in
// exitCode, the same as wrap.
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

// refuseUnknown is the Args validator for every command that
// carries subcommands: a word that is no subcommand is refused by
// name, and the valid set is named — generated from the tree, so
// the refusal cannot drift from the commands either (#290). Cobra's
// error path prints it with the usage; main exits 2.
func refuseUnknown(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	var names []string
	for _, c := range cmd.Commands() {
		if c.Hidden {
			continue
		}
		names = append(names, c.Name())
	}
	return fmt.Errorf(
		"unknown command %q — the commands are %s; '%s --help' lists them",
		args[0], strings.Join(names, ", "), cmd.CommandPath(),
	)
}

// daemonOnly is the Args validator for `guild serve`: the daemon
// takes flags only, so a stray word — a typo or an argument in the
// wrong place (#189's shape) — is refused, not silently ignored.
// guildhall's daemon root refuses the same class of word
// (daemonArgs); this keeps the two trees agreeing on it.
func daemonOnly(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf(
		"unknown argument %q — the daemon takes flags only; "+
			"'guild serve --help' lists them",
		args[0],
	)
}

// The help tree's two scopes, the structure usageText carried. The
// founder's acts are flags and sub-verbs of the member verbs (the
// --member on issue, the pair on revoke, the queue under catalog),
// so they carry no group of their own.
const (
	memberGroup  = "member"
	servingGroup = "serving"
)

// newRootCmd builds the whole tree: the member verbs, the serving
// verbs, and the catalog's founder queue beneath it.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:     "guild",
		Version: version,
		Short:   "the member-side command: the member verbs, the serving daemon",
		Long: `guild carries three scopes on one binary (#157).

Member verbs act on the hall's Bearer API from the member's own
machine: join, attach, address, issue, revoke, tab, leaderboard,
and invite. The member token is typed, piped, or read from the
config — its token or tokenfile — never argv.

Founder verbs act on the same API, the founding cohort alone —
the founder's member token from $GUILD_TOKEN, the config's
token or tokenfile, stdin, or the prompt: the catalog queue under
catalog, and the founder's halves of issue and revoke.

Serving verbs run the daemon under the same roof: serve is the
daemon proper, setup the guided intake, catalog the offline
Book of Rates, and pause, resume, and status the running
daemon's control clients.

Every member and founder verb takes --hall URL (default
$GUILD_HALL or the dev hall). The member config file (#226)
carries the stable settings once — hall, the hall's URL, token,
the member token itself, and tokenfile, the path to the file
holding it. An explicitly set flag wins over the file; --config
names another.`,
		Args: refuseUnknown,
		RunE: parentUsage,
	}
	// The root's --version (#350): the build's version stamp, the
	// same line `guild serve --version` prints. The flag is declared
	// here so it carries the house description and no shorthand; with
	// Version set above, cobra's version handling prints the template
	// below and exits 0 before Args or RunE run — the bare
	// `guild --version` never reaches the usage refusal.
	root.Flags().Bool("version", false, "print name and version, exit 0")
	root.SetVersionTemplate("{{.Name}} {{.Version}}\n")
	// The completion command is not one of guild's verbs; hiding it
	// keeps it out of the generated help and the Args refusals'
	// valid sets (#290).
	root.CompletionOptions.HiddenDefaultCmd = true
	root.AddGroup(
		&cobra.Group{
			ID:    memberGroup,
			Title: "member verbs (the hall's Bearer API):",
		},
		&cobra.Group{
			ID:    servingGroup,
			Title: "serving verbs (the daemon):",
		},
	)
	root.AddCommand(
		// member verbs
		newJoinCmd(),
		newAttachCmd(),
		newNodesCmd(),
		newFleetCmd(),
		newAddressCmd(),
		newIssueCmd(),
		newRevokeCmd(),
		newTabCmd(),
		newLeaderboardCmd(),
		newInviteCmd(),
		// serving verbs
		newServeCmd(),
		newSetupCmd(),
		newCatalogCmd(),
		newControlCmd("pause", "pause the running daemon (sticky, until resume)"),
		newControlCmd("resume", "resume the paused daemon"),
		newStatusCmd(),
	)
	return root
}

// newJoinCmd: `guild join <invite-code>` — the flags are --hall,
// --config, and --name (join.go).
func newJoinCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "join <invite-code>",
		Short:   "redeem an invite; the member token prints once",
		GroupID: memberGroup,
		RunE:    wrap(runJoin),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("name", "",
		"display name to join as (default: the attested invitee, "+
			"offered at a prompt)")
	return cmd
}

// newAttachCmd: `guild attach` — the one-command intake (attach.go).
func newAttachCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach",
		Short: "mint this machine's node identity and configure the engine",
		Long: `attach mints this machine's node identity (the member token
from $GUILD_TOKEN, the config's token or tokenfile, stdin, or the
prompt)
and writes the engine config the daemon boots, then prints how to
start it. One model per run — a re-run keeps the models already in
the config (#81's map).

--adopt keeps a standing identity, never mints; --mint mints a
fresh identity even when one stands.`,
		GroupID: memberGroup,
		RunE:    wrap(runAttach),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("engine-url", "",
		"the engine's base URL — the local address of the AI server "+
			"this machine runs")
	cmd.Flags().String("state", defaultStateDir(),
		"the state directory the daemon reads (node.json, engine.json, "+
			"and catalog.pub live here)")
	cmd.Flags().String("engine", "",
		"the engine config path (default <state>/engine.json)")
	cmd.Flags().Bool("adopt", false,
		"keep a standing identity, never mint — fails when none "+
			"stands (the default already adopts)")
	cmd.Flags().Bool("mint", false,
		"mint a fresh identity even when one stands — the escape "+
			"hatch for a row the hall lost")
	cmd.Flags().String("engine-identity", "",
		"the engine's label, when the config does not carry one yet "+
			"(default: attached)")
	cmd.Flags().String("model", "",
		"the model this engine serves (one per run; the config keeps "+
			"prior models)")
	cmd.Flags().String("container", "",
		"the catalog format the engine loads: gguf, rad, safetensors, "+
			"exl2, exl3, nvfp4")
	cmd.Flags().String("path", "",
		"the directory the container lies in")
	cmd.Flags().String("quant", "",
		"the quantization the engine serves")
	cmd.Flags().Int("context", 0,
		"the context window the engine serves, tokens — derived from "+
			"the engine when it states one and this is absent (#246)")
	return cmd
}

// newNodesCmd: `guild nodes` and `guild nodes revoke <node-id>`
// (#245) — the member's read and cleanup of their node identities.
// The list is the parent's own act; the revoke is the subcommand.
func newNodesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "nodes",
		Short: "the machines holding live identities against your account",
		Long: `nodes lists the node identities minted against the
member's account — the node id, when it was issued, and the last
time the hall saw the machine. ` + "`guild nodes revoke <node-id>`" + `
kills one of them: its next hello fails auth, the daemon discards
the identity, and guild attach mints a fresh one.`,
		GroupID: memberGroup,
		Args:    refuseUnknown,
		RunE:    wrap(runNodes),
	}
	addMemberFlags(cmd)
	cmd.Flags().Bool("json", false, "print the hall's JSON verbatim")
	revoke := &cobra.Command{
		Use:   "revoke <node-id>",
		Short: "kill one of your node identities",
		Long: `revoke removes one of the member's own node identities
from the hall: the node's next hello fails auth, the daemon
discards the identity, and guild attach mints a fresh one. A node
bound to another member is a 404, the same sentence as an unknown
id — no oracle.`,
		RunE: wrap(runNodeRevoke),
	}
	addMemberFlags(revoke)
	cmd.AddCommand(revoke)
	return cmd
}

// newFleetCmd: `guild fleet` (#319) — the fleet: the connected
// nodes and the models they serve, the member's read of the hall's
// registry, guild-wide. --by-model groups by the catalog model;
// --json prints the hall's answer verbatim.
func newFleetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "fleet",
		Short:   "the fleet: nodes online and the models they serve",
		GroupID: memberGroup,
		RunE:    wrap(runFleet),
	}
	addMemberFlags(cmd)
	cmd.Flags().Bool("json", false, "print the hall's JSON verbatim")
	cmd.Flags().Bool("by-model", false,
		"group the nodes by the catalog model they serve")
	return cmd
}

// newAddressCmd: `guild address set <address>` (#128's act).
func newAddressCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "address",
		Short:   "re-point the account's address",
		GroupID: memberGroup,
		Args:    refuseUnknown,
		RunE:    parentUsage,
	}
	set := &cobra.Command{
		Use:   "set <address>",
		Short: "record the new address — self-executing, in the ledger",
		RunE:  wrap(runAddress),
	}
	addMemberFlags(set)
	cmd.AddCommand(set)
	return cmd
}

// newIssueCmd: `guild issue --label <app>` — and, with --member,
// the founder's mint for another member (#191).
func newIssueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "issue",
		Short:   "mint an API key for your apps (founder: --member <name>)",
		GroupID: memberGroup,
		RunE:    wrap(runIssue),
	}
	addMemberFlags(cmd)
	cmd.Flags().String("label", "",
		"the app the token names — the metering row carries it, so a "+
			"leak is attributable (required)")
	cmd.Flags().String("member", "",
		"mint for this member instead of yourself — the founder's "+
			"act, the founding cohort alone")
	return cmd
}

// newRevokeCmd: `guild revoke` — the member's own (the plaintext
// piped on stdin) or the founder's pair (revoke.go).
func newRevokeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "revoke [member label]",
		Short: "revoke an API key (founder: revoke <member> <label>)",
		Long: `revoke in two shapes. Bare, it is the member's own: the
token's plaintext on stdin (the agent recipe pipes it from where
the app stores it) or at the prompt. With a member and a label
pair it is the founder's act (#186): names alone, no plaintext,
because the founder never holds the secret.`,
		GroupID: memberGroup,
		RunE:    wrap(runRevoke),
	}
	addMemberFlags(cmd)
	return cmd
}

// newTabCmd: `guild tab` — the pull-record view (member.go).
func newTabCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "tab",
		Short:   "the pull-record view: the numbers, the records",
		GroupID: memberGroup,
		RunE:    wrap(runTab),
	}
	addMemberFlags(cmd)
	cmd.Flags().Bool("json", false, "print the hall's JSON verbatim")
	return cmd
}

// newLeaderboardCmd: `guild leaderboard` (#285).
func newLeaderboardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "leaderboard",
		Short:   "the guild's one board: groats released, top places",
		GroupID: memberGroup,
		RunE:    wrap(runLeaderboard),
	}
	addMemberFlags(cmd)
	cmd.Flags().Bool("json", false, "print the hall's JSON verbatim")
	return cmd
}

// newServeCmd: `guild serve` — the daemon proper (main.go).
func newServeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "serve",
		Short:   "run the daemon (the systemd unit's ExecStart)",
		GroupID: servingGroup,
		Args:    daemonOnly,
		RunE:    wrap(runDaemon),
	}
	cmd.Flags().String("guildhall", halladdr.Node(),
		"guildhall /node URL (plain ws:// in dev; TLS is a later subissue)")
	cmd.Flags().String("state", defaultStateDir(),
		"state directory: node.json holds the identity that guild attach "+
			"minted (0600); the directory is created when missing")
	cmd.Flags().String("engine", "",
		"path to the engine config (JSON: identity, url or command, "+
			"models); default <state>/engine.json — the config guild "+
			"attach wrote")
	cmd.Flags().String("catalog-key", "",
		"path to the guild catalog key's public half (PKCS#8/PKIX PEM); "+
			"default <state>/catalog.pub — the trust root guild attach "+
			"pinned. No key, no model loads: §4's verify-before-load")
	cmd.Flags().String("allowed-hosts", "",
		"path to the tripwire overlay file (#123): engine hosts the "+
			"founder excepted from the local-address rule — JSON with an "+
			`"engine_host_exceptions"`+" array, e.g. [\"10.0.0.5\"]; the "+
			"rule itself is built in (engine urls must point at this "+
			"machine)")
	cmd.Flags().Bool("version", false, "print name and version, exit 0")
	return cmd
}

// newControlCmd builds `guild pause` and `guild resume` — the
// daemon's control-socket clients (main.go's runControl).
func newControlCmd(verb, short string) *cobra.Command {
	cmd := &cobra.Command{
		Use:     verb,
		Short:   short,
		GroupID: servingGroup,
		RunE: wrap(func(c *cobra.Command, l *slog.Logger, a []string) int {
			return runControl(l, verb, c, a)
		}),
	}
	cmd.Flags().String("state", defaultStateDir(),
		"state directory (its guild.sock is the control socket)")
	return cmd
}

// newStatusCmd: `guild status` (#55) — the ledger numbers beside
// the serving state.
func newStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "status",
		Short:   "the member's ledger numbers and the serving state",
		GroupID: servingGroup,
		RunE:    wrap(runStatus),
	}
	cmd.Flags().String("state", defaultStateDir(),
		"state directory (its guild.sock is the control socket; its "+
			"node.json the ledger half's identity)")
	cmd.Flags().String("guildhall", halladdr.Base(),
		"the guildhall's HTTP base URL (https when it serves TLS)")
	cmd.Flags().String("config", "",
		"path to the member config file (#226): its hall fills --guildhall "+
			"when the command line left it alone; default "+
			"$XDG_CONFIG_HOME/guild/config.yaml, else "+
			"~/.config/guild/config.yaml")
	return cmd
}
