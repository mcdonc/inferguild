//go:build !unix

package main

// limitCoreDumps is a no-op off unix: Windows has no RLIMIT_CORE —
// crash dumps live in the Windows Error Reporting layer, out of
// reach from Go. The discipline's platform enforcement there belongs
// to the hardened-sandbox install item, not to the beadle's own
// startup.
func limitCoreDumps() error { return nil }
