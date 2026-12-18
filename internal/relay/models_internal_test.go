package relay

import "testing"

// TestPrettyModelRuneSafe pins the label's display-name rules at
// the edges: digit-led segments uppercase whole (14b → 14B),
// word-led segments capitalize by whole rune (not byte — a non-
// ASCII id must not split), and undecodable segments pass through
// untouched. The id is the founder's curation; the label is
// presentation, but the JSON it rides must stay valid.
func TestPrettyModelRuneSafe(t *testing.T) {
	for id, want := range map[string]string{
		"qwen3-14b-q4": "Qwen3 14B Q4",
		"llama-3-8b":   "Llama 3 8B",
		"égorge-8b":    "Égorge 8B",
		"m-\xffodge":   "M \xffodge", // invalid UTF-8: verbatim, no byte split
	} {
		if got := prettyModel(id); got != want {
			t.Fatalf("prettyModel(%q) = %q, want %q", id, got, want)
		}
	}
}
