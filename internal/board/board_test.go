package board_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/board"
)

func renderLogin(t *testing.T, status int, d board.LoginData) string {
	t.Helper()
	rec := httptest.NewRecorder()
	board.RenderLogin(rec, status, d)
	return pageBody(t, rec, status)
}

func renderBoard(t *testing.T, status int, d board.BoardData) string {
	t.Helper()
	rec := httptest.NewRecorder()
	board.RenderBoard(rec, status, d)
	return pageBody(t, rec, status)
}

func pageBody(t *testing.T, rec *httptest.ResponseRecorder, status int) string {
	t.Helper()
	b, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("content type = %q, want text/html", ct)
	}
	if rec.Code != status {
		t.Errorf("status = %d, want %d", rec.Code, status)
	}
	return string(b)
}

func TestLoginRendersForm(t *testing.T) {
	body := renderLogin(t, http.StatusOK,
		board.LoginData{Base: "", Name: "testguild"})
	for _, want := range []string{
		"<title>log in — testguild</title>",
		`<form method="post" action="/login">`,
		`type="password" name="token"`,
		`<link rel="stylesheet" href="/style.css">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("login page lacks %q", want)
		}
	}
}

func TestLoginFormCarriesPrefix(t *testing.T) {
	body := renderLogin(t, http.StatusOK,
		board.LoginData{Base: "/hall", Name: "testguild"})
	if !strings.Contains(body, `action="/hall/login"`) {
		t.Errorf("prefixed login page lacks /hall/login action: %q", body)
	}
	if !strings.Contains(body, `href="/hall/style.css"`) {
		t.Errorf("prefixed login page lacks the prefixed stylesheet: %q", body)
	}
}

func TestBoardRendersRows(t *testing.T) {
	d := board.BoardData{
		Base: "", Name: "testguild", Member: "alice",
		WindowDays: 90, ReliabilityDays: 30,
		Rows: []board.Row{
			{Rank: 1, Member: "alice", Released: 40, Own: true,
				Reliability: "(uptime 93.33%, 3 of 10 jobs interrupted)"},
			{Rank: 2, Member: "bob", Released: 10},
		},
		NotShown: 3,
	}
	body := renderBoard(t, http.StatusOK, d)
	for _, want := range []string{
		"rolling 90 days",
		"rolling 30-day window",
		"<thead>",
		"<strong>alice</strong>",
		"<td>40</td>",
		"(uptime 93.33%, 3 of 10 jobs interrupted)",
		"Reading as <strong>alice</strong>",
		`<form method="post" action="/logout">`,
		"Not shown: 3 members beyond the cut",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("board page lacks %q", want)
		}
	}
}

func TestBoardEmpty(t *testing.T) {
	body := renderBoard(t, http.StatusOK,
		board.BoardData{Base: "", Name: "testguild", Member: "alice"})
	if !strings.Contains(body, "No members — the board is empty.") {
		t.Errorf("empty board = %q, want the empty sentence", body)
	}
}

// TestBoardEscapesMemberNames: everything user-derived passes
// through html/template's contextual auto-escaping.
func TestBoardEscapesMemberNames(t *testing.T) {
	d := board.BoardData{
		Base: "", Name: "testguild", Member: `<script>alert(1)</script>`,
		Rows: []board.Row{
			{Rank: 1, Member: "<b>alice</b>", Released: 40},
		},
	}
	body := renderBoard(t, http.StatusOK, d)
	if strings.Contains(body, "<b>alice</b>") ||
		strings.Contains(body, "<script>") {
		t.Errorf("the board page printed raw member names: %q", body)
	}
	if !strings.Contains(body, "&lt;b&gt;alice&lt;/b&gt;") {
		t.Errorf("the board page did not escape the member name: %q", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("the board page did not escape the reading member: %q", body)
	}
}
