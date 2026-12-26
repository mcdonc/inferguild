package main

// The member verbs' test plumbing: stdout and stderr through pipes
// with the exit code kept, the same shape the guildhall package's
// CLI tests use. The reader drains a goroutine from the start, so
// output wider than the pipe's 64 KiB buffer cannot wedge a verb
// mid-write.

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
)

// captureLog returns a logger writing to the current os.Stderr.
// Build it inside a capture closure — the ones captureVerbErr and
// swapStdStreams set up — so the log lines ride the pipe and the
// test can assert on them. Built outside a closure it writes to the
// real stderr instead.
func captureLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

// discardLog returns a logger that throws everything away — for
// tests that exercise a verb's exit code or stdout, not its log.
func discardLog() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

// captureVerb runs fn with os.Stdout through a pipe and returns the
// captured text plus fn's exit code. The drain goroutine copies
// into the buffer from the start; the read waits on it, so the
// swap restores even when fn fails the test.
func captureVerb(t *testing.T, fn func() int) (got struct {
	exit string
	code int
}) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	code := fn()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	_ = r.Close()
	got.exit, got.code = buf.String(), code
	return got
}

// captureVerbErr runs fn with os.Stderr through a pipe and returns
// the captured text plus fn's exit code.
func captureVerbErr(t *testing.T, fn func() int) (got struct {
	err  string
	code int
}) {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	code := fn()
	os.Stderr = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	_ = r.Close()
	got.err, got.code = buf.String(), code
	return got
}

// TestPlainStderrWrap pins the emitter's contract (#356): the
// "guild: " prefix on the first line of every note, the two-space
// hanging indent on continuations, the 80-column bound, words kept
// whole and in order, and empty input lines dropped. The short case
// is a golden; the wrapping cases are properties, so the exact wrap
// point can shift without breaking the contract they pin.
func TestPlainStderrWrap(t *testing.T) {
	// A short line passes through with the prefix and nothing else.
	got := captureVerbErr(t, func() int {
		plainStderr("if it leaks: guild revoke")
		return 0
	}).err
	if want := "guild: if it leaks: guild revoke\n"; got != want {
		t.Errorf("short line = %q, want %q", got, want)
	}

	// Empty and whitespace-only input lines produce no output.
	got = captureVerbErr(t, func() int {
		plainStderr("", "   ", "\t")
		return 0
	}).err
	if got != "" {
		t.Errorf("empty lines produced %q, want nothing", got)
	}

	// A long note wraps: the bound holds, the prefix and indent
	// shape holds, and the words survive whole and in order.
	long := "warning: /home/member/.config/guild/config.yaml carries " +
		"the member token but is not owner-only (mode 0644). " +
		strings.Repeat("tail ", 20)
	got = captureVerbErr(t, func() int {
		plainStderr(long)
		return 0
	}).err
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("the long note did not wrap: %q", got)
	}
	if !strings.HasPrefix(lines[0], "guild: ") {
		t.Errorf("the first line lacks the prefix: %q", lines[0])
	}
	for _, l := range lines {
		if len(l) > 80 {
			t.Errorf("a wrapped line exceeds 80 columns: %q", l)
		}
	}
	for _, l := range lines[1:] {
		if !strings.HasPrefix(l, "  ") {
			t.Errorf("a continuation line lacks the indent: %q", l)
		}
	}
	var outWords []string
	for _, l := range lines {
		body := strings.TrimPrefix(strings.TrimPrefix(l, "guild: "), "  ")
		outWords = append(outWords, strings.Fields(body)...)
	}
	wantWords := strings.Fields(long)
	if strings.Join(outWords, " ") != strings.Join(wantWords, " ") {
		t.Errorf("words changed:\n got %q\nwant %q", outWords, wantWords)
	}

	// A single word wider than the width stands whole on its own
	// line rather than splitting: the short lead stays on the first
	// line, the wide word takes the continuation alone.
	wide := strings.Repeat("x", 90)
	got = captureVerbErr(t, func() int {
		plainStderr("fix: " + wide)
		return 0
	}).err
	lines = strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 2 || lines[0] != "guild: fix:" ||
		lines[1] != "  "+wide {
		t.Errorf("the wide word did not stand on its own line: %q", got)
	}

	// Every input line gets its own prefix and wrap.
	got = captureVerbErr(t, func() int {
		plainStderr("first note here", "second note here")
		return 0
	}).err
	if want := "guild: first note here\nguild: second note here\n"; got != want {
		t.Errorf("two lines = %q, want %q", got, want)
	}
}
