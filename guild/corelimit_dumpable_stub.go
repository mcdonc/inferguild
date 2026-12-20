//go:build unix && !linux

package main

// setDumpable is a no-op off Linux: there is no prctl there, and the
// rlimit half of limitCoreDumps still applies. Crash reporters
// outside the kernel's core-dump path — macOS ReportCrash writing to
// ~/Library/Logs/DiagnosticReports — are OS properties, like swap
// (see DESIGN.md's privacy model).
var setDumpable = func() error { return nil }
