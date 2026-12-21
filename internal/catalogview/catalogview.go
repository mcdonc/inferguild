// Package catalogview renders the Book of Rates for the two CLIs
// that read it (#180): guild catalog (the member's persisted,
// already-verified snapshot) and guild catalog list (the founder's
// view of the hall's own signed copy, over HTTP). One package, one
// row shape — the two surfaces print the same fields because they
// answer the same question about two copies of the same signed
// document.
//
// The view carries public data only: the catalog is the guild's
// price list, published to every node on connect and persisted
// 0644 member-side. Nothing here verifies a signature — the reader
// that produced the View already did (the daemon before writing,
// the hall at boot), and the display trusts it. A tampered snapshot
// mis-renders, nothing more; the serving gates arbitrate against
// verified bytes, never against a printed table.
package catalogview

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/mcdonc/inferguild/protocol"
)

// View is the whole rendered document: the signed snapshot's
// version, signature, and model list — the same fields the wire's
// catalog.update and the member-side catalog.json carry, minus the
// envelope.
type View struct {
	CatalogVersion int              `json:"catalog_version"`
	Signature      string           `json:"signature"`
	Catalog        protocol.Catalog `json:"catalog"`
}

// New assembles a View from a catalog.Service's Snapshot halves —
// the shape every producer (the hall's read route, the member's
// persisted file) hands over.
func New(version int, cat protocol.Catalog, signature string) View {
	return View{
		CatalogVersion: version,
		Signature:      signature,
		Catalog:        cat,
	}
}

// Render writes the view: --json pretty-prints the whole signed
// shape (files and artifacts included — an agent parses the full
// manifest), the default renders one row per model with the fields
// a member or operator reads a price list for. Models render in
// document order: the founder's curation, the same order every
// other surface keeps.
func Render(w io.Writer, v View, asJSON bool) error {
	if v.Catalog.Models == nil {
		// The zero Catalog carries no models slice; the JSON half
		// must print [], not null — an empty Book of Rates is a
		// real list with nothing in it.
		v.Catalog.Models = []protocol.ModelEntry{}
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tQUANT\tCONTEXT\tPRICE\tTIER\tRUNG\tCONTAINERS")
	for _, e := range v.Catalog.Models {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d:%d\t%s\t%s\t%s\n",
			e.ID, e.Quant, e.Context,
			e.Price.InPer1k, e.Price.OutPer1k,
			e.TierMin, rung(e), containers(e),
		)
	}
	return tw.Flush()
}

// rung is the entry's minimum routing rung (#118), "-" when the
// entry names none — the declared rung suffices.
func rung(e protocol.ModelEntry) string {
	if e.AssuranceMin == "" {
		return "-"
	}
	return e.AssuranceMin
}

// containers joins the entry's attached-node container formats —
// the shapes a member's own engine can load (#89). "-" when the
// entry carries none (transport files only).
func containers(e protocol.ModelEntry) string {
	if len(e.Artifacts) == 0 {
		return "-"
	}
	formats := make([]string, 0, len(e.Artifacts))
	for _, a := range e.Artifacts {
		formats = append(formats, a.Format)
	}
	return strings.Join(formats, ",")
}
