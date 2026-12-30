package release

// The index page (#464): the release set's browsing surface. The
// channel serves files at stable URLs; the index is the page a
// visitor lands on at the bare /release — every served artifact,
// its size, and a link to the file. The listing is the channel's
// own whitelist: what the boot verified is what the page shows,
// and nothing else.

import (
	"embed"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/mcdonc/inferguild/internal/web"
)

//go:embed pages
var pageFiles embed.FS

// indexPage renders through the hall's one layout (#142), like
// every page. MustPage panics at boot on a template that cannot
// parse — a broken template is a build error, not a runtime one.
var indexPage = web.MustPage(pageFiles, "pages/index.html")

// IndexHandler serves the set's index page (#464). The bare
// /release is a permanent redirect to the directory: the page's
// links are relative, so they resolve against the trailing-slash
// shape. /release/ renders the listing. Deeper paths are not the
// set's shape and answer 404 like every unlisted path.
func (c *Channel) IndexHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !getOrHead(r) {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "release: GET only", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/release":
			target := "/release/"
			if q := r.URL.RawQuery; q != "" {
				target += "?" + q
			}
			// The query travels the redirect the same way
			// OldRouteHandler's does: the package's one shape.
			http.Redirect(w, r, target, http.StatusMovedPermanently)
		case "/release/":
			indexPage.Execute(w, http.StatusOK, indexData{
				// The stylesheet href is a walk-up, not the mount
				// prefix: the channel is served at /release and
				// behind whatever path the proxy carries, and ".."
				// resolves to the hall's /style.css mount in both
				// shapes.
				Base:    "..",
				Version: c.version,
				Groups:  c.indexGroups(),
			})
		default:
			http.NotFound(w, r)
		}
	})
}

// indexData is the page's render: the served version and the
// listing's groups.
type indexData struct {
	Base    string
	Version string
	Groups  []indexGroup
}

// indexGroup is one heading's table. An empty group renders no
// heading — the page shows what is staged, nothing invented.
type indexGroup struct {
	Name string
	Rows []indexRow
}

type indexRow struct {
	File string
	Size string
}

// indexGroups sorts the served whitelist into the page's tables:
// the member bundles, the hall bundles, and the rest of the set —
// the checksums, the version stamp, the trust root. The order
// within a group is the file name's, so the page is stable across
// renders.
func (c *Channel) indexGroups() []indexGroup {
	names := make([]string, 0, len(c.artifacts))
	for name := range c.artifacts {
		names = append(names, name)
	}
	slices.Sort(names)

	var guild, hall, rest []indexRow
	for _, name := range names {
		row := indexRow{
			File: name,
			Size: humanBytes(c.artifacts[name].size),
		}
		switch {
		case strings.HasPrefix(name, "guild-") &&
			strings.HasSuffix(name, ".tar.gz"):
			guild = append(guild, row)
		case strings.HasPrefix(name, "guildhall-") &&
			strings.HasSuffix(name, ".tar.gz"):
			hall = append(hall, row)
		default:
			rest = append(rest, row)
		}
	}

	var groups []indexGroup
	if len(guild) > 0 {
		groups = append(groups,
			indexGroup{Name: "guild bundles", Rows: guild})
	}
	if len(hall) > 0 {
		groups = append(groups,
			indexGroup{Name: "guildhall bundles", Rows: hall})
	}
	if len(rest) > 0 {
		groups = append(groups,
			indexGroup{Name: "the rest of the set", Rows: rest})
	}
	return groups
}

// humanBytes renders a size the way a directory index would: bytes
// under 1000 as-is, above it in KB, MB, GB, or TB with one decimal.
func humanBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	value := float64(n)
	i := 0
	for value >= 1000 && i < len(units)-1 {
		value /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}
