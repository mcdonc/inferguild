package halladdr

import "testing"

func TestDefaults(t *testing.T) {
	if Port != 8093 {
		t.Errorf("Port = %d, want 8093", Port)
	}
	if got, want := Listen(), "127.0.0.1:8093"; got != want {
		t.Errorf("Listen() = %q, want %q", got, want)
	}
	if got, want := Base(), "http://127.0.0.1:8093"; got != want {
		t.Errorf("Base() = %q, want %q", got, want)
	}
	if got, want := Node(), "ws://127.0.0.1:8093/node"; got != want {
		t.Errorf("Node() = %q, want %q", got, want)
	}
}

func TestNodeURL(t *testing.T) {
	for base, want := range map[string]string{
		"":                            Node(),
		"http://hall.lan:8080":        "ws://hall.lan:8080/node",
		"http://hall.lan:8080/":       "ws://hall.lan:8080/node",
		"https://hall.example":        "wss://hall.example/node",
		"https://host/guildhall":      "wss://host/guildhall/node",
		"https://host/node":           "wss://host/node",
		"ws://hall.example":           "ws://hall.example/node",
		"wss://hall.example:443/node": "wss://hall.example:443/node",
		// http:// inside a path is not a scheme; it survives
		// untouched instead of being rewritten mid-string.
		"wss://host/http://x": "wss://host/http://x/node",
	} {
		if got := NodeURL(base); got != want {
			t.Errorf("NodeURL(%q) = %q, want %q", base, got, want)
		}
	}
}
