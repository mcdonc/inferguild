package engine

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// syncBuffer is a mutex-guarded buffer (the external test package's
// pattern, duplicated small here because this file tests internals).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// capture is a slog handler that appends every record's message and
// attrs to a buffer — enough to assert what lineLog forwarded.
func capture() (*syncBuffer, *slog.Logger) {
	buf := &syncBuffer{}
	return buf, slog.New(slog.NewTextHandler(buf, nil))
}

// TestLineLogTruncates pins the stderr forwarder's bound: a write
// without newlines emits one truncated line at maxLine and resets
// (a chatty engine cannot grow the beadle's memory), and a long line
// split by a later newline yields the truncated head plus the tail.
func TestLineLogTruncates(t *testing.T) {
	t.Run("no newline in sight", func(t *testing.T) {
		buf, log := capture()
		w := &lineLog{log: log, model: "m"}
		big := bytes.Repeat([]byte("x"), maxLine+4096)
		if n, err := w.Write(big); err != nil || n != len(big) {
			t.Fatalf("Write: %d, %v", n, err)
		}
		if strings.Count(buf.String(), "engine stderr") != 1 {
			t.Fatalf(
				"forwarded %d lines, want 1 (truncated):\n%s",
				strings.Count(buf.String(), "engine stderr"),
				buf,
			)
		}
		if !strings.Contains(buf.String(), strings.Repeat("x", 32)) {
			t.Error("the truncated line lost its content")
		}
		// The buffer reset: a follow-up small write accumulates afresh.
		if _, err := w.Write([]byte("tail")); err != nil {
			t.Fatal(err)
		}
		if len(w.buf) != len("tail") {
			t.Errorf("buffer = %d bytes after reset, want 4", len(w.buf))
		}
	})

	t.Run("overflow then newline", func(t *testing.T) {
		buf, log := capture()
		w := &lineLog{log: log, model: "m"}
		_, _ = w.Write(bytes.Repeat([]byte("a"), maxLine+100))
		_, _ = w.Write([]byte("the tail\n"))
		lines := strings.Count(buf.String(), "engine stderr")
		if lines != 2 {
			t.Fatalf(
				"forwarded %d lines, want 2 (truncated head + tail):%s",
				lines,
				buf,
			)
		}
		if !strings.Contains(buf.String(), "the tail") {
			t.Error("the post-truncation tail was dropped")
		}
	})

	t.Run("empty and whitespace lines are skipped", func(t *testing.T) {
		buf, log := capture()
		w := &lineLog{log: log, model: "m"}
		_, _ = w.Write([]byte("  \n\nreal line\n"))
		if got := strings.Count(buf.String(), "engine stderr"); got != 1 {
			t.Errorf("forwarded %d lines, want 1 (noise skipped)", got)
		}
	})
}
