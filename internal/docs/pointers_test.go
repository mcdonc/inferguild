package docs

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestRecipeURLIsOneURL pins the agent recipe's pointer to one URL
// (#596): the invite mail's RecipeURL constant, the joined page's
// pointer, and JOINING.md's intake links. The recipe is one docs
// page now; every pointer names it, and the docs nav carries the
// page.
func TestRecipeURLIsOneURL(t *testing.T) {
	mail, err := os.ReadFile("../../internal/invite/mail.go")
	if err != nil {
		t.Fatalf("read internal/invite/mail.go: %v", err)
	}
	m := regexp.MustCompile(`RecipeURL\s*=\s*"([^"]+)"`).
		FindStringSubmatch(string(mail))
	if m == nil {
		t.Fatal("internal/invite/mail.go carries no RecipeURL constant; " +
			"the guard scrapes the constant's text from that file")
	}
	url := m[1]
	for _, c := range []struct{ path, want string }{
		{"internal/foyer/pages/joined.html", url},
		{"JOINING.md", url},
		{"zensical.toml", `"recipe.md"`},
		{"docs/getting-an-invite.md", "recipe.md"},
		{"docs/using-the-api.md", "recipe.md"},
	} {
		data, err := os.ReadFile("../../" + c.path)
		if err != nil {
			t.Fatalf("read %s: %v", c.path, err)
		}
		if !strings.Contains(string(data), c.want) {
			t.Errorf("%s lacks %q (the recipe pointer from mail.go)",
				c.path, c.want)
		}
	}
}

// TestReleaseDownloadBaseIsOneURL pins the member's binary-download
// base to one URL (#596): the foyer's fetch-line constant and the
// docs' fences must agree. Every hall serves the same download
// pointer, so the copies drift without a guard. The catalog trust
// root is not part of this: it stays served from the hall (#596),
// so the guild CLI has no GitHub base to drift with.
func TestReleaseDownloadBaseIsOneURL(t *testing.T) {
	src, err := os.ReadFile("../../internal/foyer/signup.go")
	if err != nil {
		t.Fatalf("read internal/foyer/signup.go: %v", err)
	}
	// The constant may be split with string concatenation (the
	// 80-column gate, which gofmt will not wrap for us); join the
	// quoted parts back into the one URL.
	m := regexp.MustCompile(
		`releaseDownloadBase\s*=\s*((?:"[^"]*"\s*\+?\s*)+)`,
	).FindStringSubmatch(string(src))
	if m == nil {
		t.Fatal("internal/foyer/signup.go carries no releaseDownloadBase " +
			"constant; the guard scrapes the constant's text from there")
	}
	var parts []string
	for _, pm := range regexp.MustCompile(`"([^"]*)"`).
		FindAllStringSubmatch(m[1], -1) {
		parts = append(parts, pm[1])
	}
	foyer := strings.Join(parts, "")
	if !strings.HasPrefix(foyer, "https://github.com/") {
		t.Errorf("the download base %q is not a GitHub release URL",
			foyer)
	}
	for _, path := range []string{
		"JOINING.md", "docs/getting-an-invite.md", "docs/recipe.md",
	} {
		data, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if !strings.Contains(string(data), foyer) {
			t.Errorf("%s lacks the download base %q", path, foyer)
		}
	}
}

// TestRecipePageCarriesTheFetch pins the recipe docs page (#596's
// canonical home): the fetch rides the GitHub release with the
// checksum gate before the unpack, the attach keeps the
// <guildhall> placeholder (the page cannot know a member's hall),
// and the intake's whole story is there — the probe, the declared
// facts, the appliance lane. The retired vocabulary stays gone.
func TestRecipePageCarriesTheFetch(t *testing.T) {
	data, err := os.ReadFile("../../docs/recipe.md")
	if err != nil {
		t.Fatalf("read docs/recipe.md: %v", err)
	}
	doc := string(data)
	for _, want := range []string{
		"setup probe", "guild attach", "SHA256SUMS",
		"sha256sum -c -", "shasum -a 256 -c -",
		"nothing needs sudo",
		"<guildhall>",
		"releases/latest/download/guild-$goos-$goarch.tar.gz",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/recipe.md lacks %q", want)
		}
	}
	// The enforcement, not the substring: the recipe's fetch block
	// refuses on a failed check (exit 1 before the tar).
	if i, j := strings.Index(doc, "sha256sum -c -"),
		strings.Index(doc, "tar -xzf"); i >= 0 && j > i {
		if !strings.Contains(doc[i:j], "exit 1") {
			t.Errorf("the recipe's check does not stop the extraction")
		}
	} else {
		t.Errorf("the recipe lost its check or its extraction")
	}
	// The appliance lane (#481) is one story in the recipe: an
	// attach with no container and no path, with the serving box's
	// gpu stated in place of the files.
	for _, want := range []string{
		"appliance", "Olares One", "--gpu-name", "--gpu-memory-model",
		"declared rung",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/recipe.md lacks %q", want)
		}
	}
	for _, gone := range []string{
		"guild.sh", "awaiting_member", "guild link", "claim id",
		// The hash lane's vocabulary is gone (#539): the merged
		// lane drafts from declared facts, and the recipe may not
		// teach the deleted verbs or flags again.
		"setup locate", "setup check", "--container", "--path",
		"four facts", "hash lane",
	} {
		if strings.Contains(doc, gone) {
			t.Errorf("docs/recipe.md still carries %q (retired, #242)",
				gone)
		}
	}
}

// TestJoiningLinksTheRecipeInsteadOfCopying pins #596's decision:
// JOINING.md's intake section links to the recipe docs page instead
// of carrying a second copy. The probe step belongs to the recipe;
// the chapter points at it.
func TestJoiningLinksTheRecipeInsteadOfCopying(t *testing.T) {
	data, err := os.ReadFile("../../JOINING.md")
	if err != nil {
		t.Fatalf("read JOINING.md: %v", err)
	}
	doc := string(data)
	if strings.Contains(doc, "setup probe") {
		t.Error("JOINING.md carries a second copy of the recipe's steps")
	}
	if strings.Contains(doc, "<your guildhall>/guild-recipe") {
		t.Error("JOINING.md still points at the hall's retired recipe route")
	}
}
