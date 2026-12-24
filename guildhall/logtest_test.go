package main

// Test-side loggers for the CLI runners. The runners take a
// *slog.Logger now, so a test that calls one directly has to hand
// it one. discardLog throws the diagnostics away — for the tests
// that pin the exit code and the stdout report and never read
// stderr. captureLog builds the logger at call time against the
// os.Stderr in effect then, so building it inside a capture
// closure (captureStderr, captureOutput) makes the log lines ride
// the swapped pipe and the test read them back.

import (
	"io"
	"log/slog"
	"os"
)

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func captureLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}
