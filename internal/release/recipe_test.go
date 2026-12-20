package release

// The recipe's tests (#148): the served page stamps the deployed
// beadle's version, and the walkthrough the mail points at is the
// walkthrough JOINING.md carries — one canonical text, two
// readers, pinned together so they cannot drift.

import (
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
	buf := make([]byte, 1<<16)
	n, _ := resp.Body.Read(buf)
	body := string(buf[:n])
	// The stamp is the deployed set's own version, read from the
	// same beadle.version the installer reads — never a newer verb
	// set than the binary an agent is about to download.
	if !strings.Contains(body, "v0.1.0-3-gf0a2f63") {
		t.Errorf("the recipe never names the served version (got %.200q)",
			body)
	}
	for _, want := range []string{
		"setup probe", "setup locate", "setup check", "setup write",
		"awaiting_member",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the recipe lacks %q", want)
		}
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
		"beadle-recipe",
		"setup probe",
		"setup locate",
		"setup check",
		"setup write",
		"awaiting_member",
		"hash lane only",
		// The facts come before the install (#147's byte floor):
		// both texts fetch the binary first and install with the
		// four facts, and both name the sudo requirement.
		"release/beadle-$goos-$goarch.tar.gz",
		"--container <c>",
		"run under sudo",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("JOINING.md's intake lacks %q", want)
		}
	}
	// The doc's five steps are the recipe's five steps, in order:
	// an agent that reads one must not meet a different order in
	// the other.
	order := []string{
		"setup probe", "setup locate", "setup check", "setup write",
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
}
