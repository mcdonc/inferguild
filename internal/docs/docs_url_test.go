package docs

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestDocsURLIsOneURL pins every copy of the docs URL to one
// another: the invite mail's DocsURL constant, the foyer front
// page's link, the README's link, HACKING.md's, and the
// getting-an-invite chapter's. The docs site is one fixed URL
// for every hall, not per-hall config, and the copies drift
// without a guard. The guard scrapes the constant's text out of
// mail.go, then checks the other files carry that URL. The shape
// follows TestReadmeAndGlossaryTellOneStory: read the files,
// compare the copy each carries.
func TestDocsURLIsOneURL(t *testing.T) {
	mail, err := os.ReadFile("../../internal/invite/mail.go")
	if err != nil {
		t.Fatalf("read internal/invite/mail.go: %v", err)
	}
	m := regexp.MustCompile(`DocsURL\s*=\s*"([^"]+)"`).
		FindStringSubmatch(string(mail))
	if m == nil {
		t.Fatal("internal/invite/mail.go carries no DocsURL constant; " +
			"the guard scrapes the constant's text from that file")
	}
	url := m[1]
	for _, c := range []struct{ path, want string }{
		{"internal/foyer/pages/front.html", `href="` + url + `"`},
		{"README.md", url},
		{"HACKING.md", url},
		{"docs/getting-an-invite.md", url},
	} {
		data, err := os.ReadFile("../../" + c.path)
		if err != nil {
			t.Fatalf("read %s: %v", c.path, err)
		}
		if !strings.Contains(string(data), c.want) {
			t.Errorf("%s lacks the docs URL %q from mail.go",
				c.path, url)
		}
	}
}
