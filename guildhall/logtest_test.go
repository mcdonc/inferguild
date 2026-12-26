package main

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
