//go:build unix

package main

import (
	"syscall"
	"testing"
)

// TestLimitCoreDumpsPinsTheCall observes the discipline through the
// seam (#23): the resource must be RLIMIT_CORE, and both the soft
// and the hard limit must be zero. No later edit can drop the call
// or loosen either limit without failing this.
func TestLimitCoreDumpsPinsTheCall(t *testing.T) {
	var gotResource int
	var gotRlim *syscall.Rlimit
	orig := setCoreLimit
	setCoreLimit = func(resource int, rlim *syscall.Rlimit) error {
		gotResource = resource
		gotRlim = rlim
		return nil
	}
	t.Cleanup(func() { setCoreLimit = orig })

	if err := limitCoreDumps(); err != nil {
		t.Fatalf("limitCoreDumps: %v", err)
	}
	if gotResource != syscall.RLIMIT_CORE {
		t.Fatalf("resource %d, want RLIMIT_CORE (%d)", gotResource, syscall.RLIMIT_CORE)
	}
	if gotRlim == nil {
		t.Fatal("no rlimit passed")
	}
	if gotRlim.Cur != 0 || gotRlim.Max != 0 {
		t.Fatalf("rlimit %+v, want soft and hard both 0", *gotRlim)
	}
}
