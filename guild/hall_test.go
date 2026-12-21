package main

// The member verbs' test plumbing: stdout and stderr through pipes
// with the exit code kept, the same shape the guildhall package's
// CLI tests use.

import (
	"io"
	"os"
	"testing"
)

// captureVerb runs fn with os.Stdout through a pipe and returns the
// captured text plus fn's exit code.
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
	code := fn()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got.exit, got.code = string(b), code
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
	code := fn()
	os.Stderr = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	got.err, got.code = string(b), code
	return got
}
