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
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/mcdonc/inferguild/internal/catalogview"
	"github.com/mcdonc/inferguild/internal/usage"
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
func runCatalogView(args []string) int {
	fs := flag.NewFlagSet("guild catalog", flag.ContinueOnError)
	usage.Set(fs, "guild catalog [--state <dir>] [--json]")
	state := fs.String("state", defaultStateDir(), "the state directory")
	asJSON := fs.Bool("json", false, "print the whole snapshot as JSON")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(catalogErr, "guild: catalog takes no arguments (got %q)\n",
			fs.Arg(0))
		return 2
	}

	pc, ok, err := readPersistedCatalog(*state)
	if err != nil {
		fmt.Fprintf(catalogErr, "guild: catalog: %v\n", err)
		return 1
	}
	if !ok {
		if *state == "" {
			fmt.Fprintf(catalogErr,
				"guild: catalog: manual dev mode keeps no state dir, so no "+
					"accepted catalog — pass --state, or link the daemon\n")
		} else {
			fmt.Fprintf(catalogErr,
				"guild: catalog: no accepted catalog in %s — not linked yet "+
					"(the daemon writes catalog.json when the hall's "+
					"catalog.update lands)\n", *state)
		}
		return 1
	}

	v := catalogview.New(pc.CatalogVersion, pc.Catalog, pc.Signature)
	if err := catalogview.Render(catalogOut, v, *asJSON); err != nil {
		fmt.Fprintf(catalogErr, "guild: catalog: %v\n", err)
		return 1
	}
	if !*asJSON && len(pc.Catalog.Models) == 0 {
		fmt.Fprintf(catalogOut,
			"(the accepted snapshot holds no models — the hall's Book of "+
				"Rates is empty)\n")
	}
	return 0
}
