package dial

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestBackoffSchedule(t *testing.T) {
	d := New(
		Config{
			MinBackoff: 10 * time.Millisecond,
			MaxBackoff: 40 * time.Millisecond,
		},
	)
	want := []time.Duration{10, 20, 40, 40, 40, 40, 40}
	for i, w := range want {
		if got := d.backoff(i + 1); got != w*time.Millisecond {
			t.Errorf("backoff(%d) = %v, want %v", i+1, got, w*time.Millisecond)
		}
	}

	if got := d.backoff(0); got != 10*time.Millisecond {
		t.Errorf("backoff(0) = %v, want 10ms", got)
	}

	def := New(Config{})
	for i, w := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		if got := def.backoff(i + 1); got != w*time.Second {
			t.Errorf(
				"default backoff(%d) = %v, want %v",
				i+1,
				got,
				w*time.Second,
			)
		}
	}
}

func TestFullJitterBounds(t *testing.T) {
	const b = 10 * time.Millisecond
	low, high := false, false
	for i := 0; i < 1000; i++ {
		j := fullJitter(b)
		if j < 0 || j >= b {
			t.Fatalf("jitter draw %v outside [0, %v)", j, b)
		}
		if j < b/2 {
			low = true
		} else {
			high = true
		}
	}
	if !low || !high {
		t.Error("jitter never drew from both halves of the range")
	}
}

func TestCapacityRequired(t *testing.T) {
	cfg := Config{
		URL:         "ws://127.0.0.1:1/node",
		Credentials: stubCreds{id: "n_t", tok: "tok_t"},
		Heartbeat:   time.Millisecond,
	}
	d := New(cfg)
	err := d.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf(
			"Run = %v, want the no-capacity-source configuration error",
			err,
		)
	}
}

type stubCreds struct{ id, tok string }

func (s stubCreds) Current() (string, string, bool) { return s.id, s.tok, true }
func (s stubCreds) Save(string, string) error       { return nil }
func (s stubCreds) Clear() error                    { return nil }
