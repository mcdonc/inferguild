package halladdr

import "testing"

// TestDefaults pins the default address the two binaries and the
// docs all quote: loopback on Port, and the derived HTTP base and
// /node dial URL built from it (#194).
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
