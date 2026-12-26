package relay

import "testing"

func TestPrettyModelRuneSafe(t *testing.T) {
	for id, want := range map[string]string{
		"qwen3-14b-q4": "Qwen3 14B Q4",
		"llama-3-8b":   "Llama 3 8B",
		"égorge-8b":    "Égorge 8B",
		"m-\xffodge":   "M \xffodge",
	} {
		if got := prettyModel(id); got != want {
			t.Fatalf("prettyModel(%q) = %q, want %q", id, got, want)
		}
	}
}
