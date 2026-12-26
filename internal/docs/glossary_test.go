// Package docs pins the documentation that must tell one story.
package docs

import (
	"os"
	"strings"
	"testing"
)

// TestReadmeAndGlossaryTellOneStory pins the README's Glossary
// section to docs/glossary.md. The published site carries the
// glossary as its own page and the README keeps an inline copy;
// two copies of one table drift without a guard. The shape follows
// TestRecipeAndJoiningTellOneStory in internal/release, which pins
// the release recipe to JOINING.md's story.
func TestReadmeAndGlossaryTellOneStory(t *testing.T) {
	readme := glossaryRows(t, "../../README.md", "## Glossary")
	page := glossaryRows(t, "../../docs/glossary.md", "# Glossary")
	if strings.Join(readme, "\n") == strings.Join(page, "\n") {
		return
	}
	t.Errorf("the README glossary and docs/glossary.md have drifted apart")
	for i := 0; i < len(readme) || i < len(page); i++ {
		var r, p string
		if i < len(readme) {
			r = readme[i]
		}
		if i < len(page) {
			p = page[i]
		}
		if r != p {
			t.Errorf("row %d: README %q vs docs/glossary.md %q", i, r, p)
		}
	}
}

// glossaryRows reads one file and returns the table rows of the
// section under heading: every table line from the heading to the
// next heading, squeezed to content (the alignment padding of the
// two copies need not match). The separator row is decoration and
// does not count.
func glossaryRows(t *testing.T, path, heading string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var rows []string
	inSection := false
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if !inSection {
			if trimmed == heading {
				inSection = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			break
		}
		if !strings.HasPrefix(trimmed, "|") {
			continue
		}
		row := squeezeRow(trimmed)
		if isSeparator(row) {
			continue
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		t.Fatalf("%s: no glossary table under %q", path, heading)
	}
	return rows
}

// squeezeRow splits a table row on the pipes and trims every cell,
// so rows compare on content rather than on column padding.
func squeezeRow(row string) string {
	cells := strings.Split(row, "|")
	out := make([]string, 0, len(cells))
	for _, c := range cells {
		c = strings.TrimSpace(c)
		if c != "" {
			out = append(out, c)
		}
	}
	return strings.Join(out, " | ")
}

// isSeparator reports whether a squeezed row is the table's dashed
// separator (dashes and colons only).
func isSeparator(row string) bool {
	return strings.Trim(row, " -|:") == ""
}
