package docs

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestDocsURLIsOneURL pins the two hardcoded copies of the docs
// URL to one another: the invite mail's DocsURL constant and the
// foyer front page's link. The docs site is one fixed URL for
// every hall, not per-hall config, and two copies drift without a
// guard. The shape follows TestReadmeAndGlossaryTellOneStory:
// read both files, compare the copy each carries.
func TestDocsURLIsOneURL(t *testing.T) {
	mail, err := os.ReadFile("../../internal/invite/mail.go")
	if err != nil {
		t.Fatalf("read internal/invite/mail.go: %v", err)
	}
	page, err := os.ReadFile("../../internal/foyer/pages/front.html")
	if err != nil {
		t.Fatalf("read internal/foyer/pages/front.html: %v", err)
	}
	m := regexp.MustCompile(`DocsURL\s*=\s*"([^"]+)"`).
		FindStringSubmatch(string(mail))
	if m == nil {
		t.Fatal(`internal/invite/mail.go carries no DocsURL constant`)
	}
	if href := `href="` + m[1] + `"`; !strings.Contains(string(page), href) {
		t.Errorf("the foyer front page lacks the mail's docs URL %q", m[1])
	}
}
