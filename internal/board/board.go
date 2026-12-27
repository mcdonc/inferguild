// Package board is the leaderboard's browser half (issue #437):
// the login page a browser sees when it holds no session, and the
// board page a session reads. The hall's CLI half — the Bearer
// gate and the JSON reply — stays in the guildhall package beside
// the ledger reads it serves; this package owns only the pages,
// the same split the foyer holds: internal/board renders, the
// guildhall decides.
//
// The pages are server-rendered HTML through internal/web's shared
// layout (issue #142): html/template files compiled into the
// binary, contextual auto-escaping for everything user-derived, no
// JavaScript, one embedded stylesheet at /style.css. No route
// lives here — the guildhall mounts the login, logout, and board
// routes and calls these renders with the data it gathered.
package board

import (
	"embed"
	"net/http"

	"github.com/mcdonc/inferguild/internal/web"
)

//go:embed pages
var pageFiles embed.FS

// The two pages, parsed once at boot. Each clones web's layout and
// defines only its title and content; a template that cannot parse
// panics here, at startup, where a broken page belongs.
var (
	loginPage = web.MustPage(pageFiles, "pages/login.html")
	boardPage = web.MustPage(pageFiles, "pages/board.html")
)

// LoginData is the login page's render: the guild's name, and the
// mount prefix the layout's stylesheet href needs.
type LoginData struct {
	Base string
	Name string
}

// Row is one place on the board page: the member, the groats they
// released over the window, the reliability side column
// pre-formatted the way the CLI prints it, and whether the row is
// the reader's own.
type Row struct {
	Rank        int
	Member      string
	Released    int64
	Reliability string
	Own         bool
}

// BoardData is the board page's render: the top places, the count
// beyond the cut, the two windows the columns cover, and the
// member the session reads for.
type BoardData struct {
	Base            string
	Name            string
	Member          string
	WindowDays      int
	ReliabilityDays int
	Rows            []Row
	NotShown        int
}

// RenderLogin writes the login page at the given status.
func RenderLogin(w http.ResponseWriter, status int, d LoginData) {
	loginPage.Execute(w, status, d)
}

// RenderBoard writes the board page at the given status.
func RenderBoard(w http.ResponseWriter, status int, d BoardData) {
	boardPage.Execute(w, status, d)
}
