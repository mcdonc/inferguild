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
