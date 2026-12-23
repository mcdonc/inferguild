package release

// The recipe's tests (#148): the served page stamps the deployed
// guild's version, and the walkthrough the mail points at is the
// walkthrough JOINING.md carries — one canonical text, two
// readers, pinned together so they cannot drift.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRecipeHandlerStampsTheServedVersion(t *testing.T) {
	f := stageSet(t, nil)
	ch, err := openWith(t, f)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv := httptest.NewServer(ch.RecipeHandler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/markdown") {
		t.Errorf("content type %q", ct)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(bodyBytes)
	// The stamp is the deployed set's own version, read from the
	// same guild.version the installer reads — never a newer verb
	// set than the binary an agent is about to download.
	if !strings.Contains(body, "v0.1.0-3-gf0a2f63") {
		t.Errorf("the recipe never names the served version (got %.200q)",
			body)
	}
	for _, want := range []string{
		"setup probe", "setup locate", "setup check", "guild attach",
		"SHA256SUMS",
		// The portable form: macOS has no sha256sum, and the check
		// reads the sums file's matching line, not the tarball.
		"sha256sum -c -",
		"shasum -a 256 -c -",
		// The no-sudo posture (#248) is pinned in BOTH texts — the
		// doc half lives in TestRecipeAndJoiningTellOneStory.
		"nothing needs sudo",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the recipe lacks %q", want)
		}
	}
	// The enforcement, not the substring: the recipe's fetch block
	// refuses on a failed check (exit 1 before the tar).
	if i, j := strings.Index(body, "sha256sum -c -"),
		strings.Index(body, "tar -xzf"); i >= 0 && j > i {
		if !strings.Contains(body[i:j], "exit 1") {
			t.Errorf("the recipe's check does not stop the extraction")
		}
	} else {
		t.Errorf("the recipe lost its check or its extraction")
	}
}

// TestRecipeAndJoiningTellOneStory reads docs/JOINING.md and pins
// the shared steps: the mail points at the served recipe, and the
// doc's intake section walks the same five verbs. A recipe edit
// that leaves the doc behind (or the reverse) fails here, where
// the drift is one diff away — not in a member's mailbox weeks
// later.
func TestRecipeAndJoiningTellOneStory(t *testing.T) {
	joining, err := os.ReadFile("../../docs/JOINING.md")
	if err != nil {
		t.Fatalf("read JOINING.md: %v", err)
	}
	doc := string(joining)
	for _, want := range []string{
		"guild-recipe",
		"setup probe",
		"setup locate",
		"setup check",
		"guild attach",
		"hash lane only",
		// The verify step both texts carry (#243 round 3): the
		// fetch checks the tarball against the hall's sums.
		"SHA256SUMS",
		// The facts come before attach (#147's byte floor): both
		// texts fetch the binary first and attach with the four
		// facts, and both name the no-sudo posture (#248: the
		// daemon's user runs attach).
		"release/guild-$goos-$goarch.tar.gz",
		"--container <c>",
		"nothing needs sudo",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("JOINING.md's intake lacks %q", want)
		}
	}
	// The doc's steps are the recipe's steps, in order: an agent
	// that reads one must not meet a different order in the other.
	// The write verb stays in the doc as the "add or correct
	// models" escape hatch, but the intake itself is the four.
	order := []string{
		"setup probe", "setup locate", "setup check",
	}
	last := -1
	for _, step := range order {
		i := strings.Index(doc, step)
		if i < 0 || i < last {
			t.Errorf("%s out of order in JOINING.md (at %d, after %d)",
				step, i, last)
		}
		last = i
	}
	// The attach step itself: the intake's fifth step, after check.
	if i := strings.LastIndex(doc, "guild attach --engine-url"); i < last {
		t.Errorf("attach at %d, after check at %d — the intake ends with attach",
			i, last)
	}
	// The enforcement, not the substring: JOINING's fetch block
	// gates everything on the check — the tar AND the attach sit
	// inside the then-branch, the failure message in the else
	// (round 4's ungated subshell; round 5's ungated attach).
	then := strings.Index(doc, "; then\n")
	if then < 0 {
		t.Fatalf("JOINING's fetch block lost its if shape")
	}
	rest := doc[then:]
	els := strings.Index(rest, "\nelse")
	if els < 0 {
		t.Fatalf("JOINING's fetch block lost its else")
	}
	branch := rest[:els]
	for _, want := range []string{"tar -xzf", "./guild attach"} {
		if !strings.Contains(branch, want) {
			t.Errorf("JOINING's %q sits outside the then-branch",
				want)
		}
	}
	if !strings.Contains(doc, "checksum failed") {
		t.Errorf("JOINING's fetch block lost its failure message")
	}
	// The retired ceremony stays out of both texts (#242): no
	// guild.sh installer, no claim id, no approval step.
	for _, gone := range []string{
		"guild.sh", "awaiting_member", "guild link", "claim id",
	} {
		if strings.Contains(doc, gone) {
			t.Errorf("JOINING.md still carries %q (retired, #242)",
				gone)
		}
		if strings.Contains(RecipeText, gone) {
			t.Errorf("the recipe still carries %q (retired, #242)",
				gone)
		}
	}
}
