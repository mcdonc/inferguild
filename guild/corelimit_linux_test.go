//go:build linux

package main

import (
	"syscall"
	"testing"
)

func TestSetDumpablePinsTheCall(t *testing.T) {
	var got [5]uintptr
	orig := prctl
	prctl = func(option, arg2, arg3, arg4, arg5 uintptr) error {
		got = [5]uintptr{option, arg2, arg3, arg4, arg5}
		return nil
	}
	t.Cleanup(func() { prctl = orig })

	if err := setDumpable(); err != nil {
		t.Fatalf("setDumpable: %v", err)
	}
	if got[0] != uintptr(syscall.PR_SET_DUMPABLE) {
		t.Fatalf(
			"prctl option %d, want PR_SET_DUMPABLE (%d)",
			got[0],
			syscall.PR_SET_DUMPABLE,
		)
	}
	if got[1] != 0 || got[2] != 0 || got[3] != 0 || got[4] != 0 {
		t.Fatalf("prctl args %v, want zeroes after the option", got[1:])
	}
}
