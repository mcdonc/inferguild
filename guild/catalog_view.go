// The member-side catalog reader (#180): `guild catalog` prints the
// state dir's accepted snapshot — the file the daemon wrote when a
// verified catalog.update landed (#148). The catalog is the guild's
// public price list and the verb is its reader: offline, no
// guildhall, no new trust surface — the daemon verified the
// signature before anything reached the file, and the verb renders
// public data it did not check, the read side's settled posture.
//
// The rendering itself is catalogview's (shared with the
// founder-side `guild catalog list` over HTTP), so both surfaces
// print the same fields for the same document.

package main

import (
	"fmt"
	"io"
	"os"

	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/spf13/cobra"
)

// catalogOut is the catalog view's writer, catalogErr its refusal
// writer; vars so tests capture both without a subprocess
// (statusOut's pattern).
var (
	catalogOut io.Writer = os.Stdout
	catalogErr io.Writer = os.Stderr
)

// runCatalogView answers `guild catalog`: the persisted snapshot as
// a table, or --json for the whole signed shape. Exit codes follow
// the house rule: 2 a command-line mistake, 1 an unreadable or
// absent catalog, 0 success.
func runCatalogView(cmd *cobra.Command, args []string) int {
	state, _ := cmd.Flags().GetString("state")
	asJSON, _ := cmd.Flags().GetBool("json")
	if len(args) > 0 {
		fmt.Fprintf(catalogErr, "guild: catalog takes no arguments (got %q)\n",
			args[0])
		return 2
	}

	pc, ok, err := readPersistedCatalog(state)
	if err != nil {
		fmt.Fprintf(catalogErr, "guild: catalog: %v\n", err)
		return 1
	}
	if !ok {
		if state == "" {
			fmt.Fprintf(catalogErr,
				"guild: catalog: manual dev mode keeps no state dir, so no "+
					"accepted catalog — pass --state, or link the daemon\n")
		} else {
			fmt.Fprintf(catalogErr,
				"guild: catalog: no accepted catalog in %s — not linked yet "+
					"(the daemon writes catalog.json when the hall's "+
					"catalog.update lands)\n", state)
		}
		return 1
	}

	v := catalogview.New(pc.CatalogVersion, pc.Catalog, pc.Signature)
	if err := catalogview.Render(catalogOut, v, asJSON); err != nil {
		fmt.Fprintf(catalogErr, "guild: catalog: %v\n", err)
		return 1
	}
	if !asJSON && len(pc.Catalog.Models) == 0 {
		fmt.Fprintf(catalogOut,
			"(the accepted snapshot holds no models — the hall's Book of "+
				"Rates is empty)\n")
	}
	return 0
}

// newCatalogCmd: `guild catalog` — the node-side offline view
// (#180) with the founder's queue verbs beneath it (#191). The
// parent takes the view's flags and its own run; the subcommands
// are the founder's HTTP reads and decisions.
func newCatalogCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "catalog",
		Short: "the Book of Rates: offline view, founder queue beneath",
		Long: `catalog with no sub-verb is the offline view: the state dir's
accepted snapshot, rendered from the daemon's verified file (#180).

The subcommands are the founder's queue (#191): proposals, approve,
deny, and list — the hall's accepted Book of Rates over HTTP, under
the founder's member token.`,
		GroupID: servingGroup,
		RunE:    wrapPlain(runCatalogView),
		Args:    refuseUnknown,
	}
	cmd.Flags().String("state", defaultStateDir(), "the state directory")
	cmd.Flags().Bool("json", false, "print the whole snapshot as JSON")
	cmd.AddCommand(
		newCatalogProposalsCmd(),
		newCatalogApproveCmd(),
		newCatalogDenyCmd(),
		newCatalogListCmd(),
	)
	return cmd
}
