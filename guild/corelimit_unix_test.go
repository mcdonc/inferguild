//go:build unix

package main

import (
	"syscall"
	"testing"
)

// TestLimitCoreDumpsPinsTheCall observes the discipline through the
// seams (#23): the resource must be RLIMIT_CORE with soft and hard
// both zero, and the second belt — non-dumpability — must be armed in
// the same call. No later edit can drop either or loosen the limits
// without failing this.
func TestLimitCoreDumpsPinsTheCall(t *testing.T) {
	var gotResource int
	var gotRlim *syscall.Rlimit
	dumpableCalls := 0
	origLimit, origDumpable := setCoreLimit, setDumpable
	setCoreLimit = func(resource int, rlim *syscall.Rlimit) error {
		gotResource = resource
		gotRlim = rlim
		return nil
	}
	setDumpable = func() error {
		dumpableCalls++
		return nil
	}
	t.Cleanup(func() { setCoreLimit, setDumpable = origLimit, origDumpable })

	if err := limitCoreDumps(); err != nil {
		t.Fatalf("limitCoreDumps: %v", err)
	}
	if gotResource != syscall.RLIMIT_CORE {
		t.Fatalf(
			"resource %d, want RLIMIT_CORE (%d)",
			gotResource,
			syscall.RLIMIT_CORE,
		)
	}
	if gotRlim == nil {
		t.Fatal("no rlimit passed")
	}
	if gotRlim.Cur != 0 || gotRlim.Max != 0 {
		t.Fatalf("rlimit %+v, want soft and hard both 0", *gotRlim)
	}
	if dumpableCalls != 1 {
		t.Fatalf(
			"dumpable belt called %d times, want 1 — the piped-core_pattern defense "+
				"dropped",
			dumpableCalls,
		)
	}
}
