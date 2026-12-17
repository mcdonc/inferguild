//go:build linux

package main

import "syscall"

// prctl is the Linux seam for the dumpable belt: a var so the test
// can pin the exact call. The stdlib has no syscall.Prctl (that one
// lives in golang.org/x/sys), so this is the raw Syscall6 form — no
// new dependency for one call. Signature mirrors the kernel's prctl:
// option first, then the four argument slots.
var prctl = func(option, arg2, arg3, arg4, arg5 uintptr) error {
	// The sixth syscall slot is prctl's unused fifth argument; prctl
	// reads five, Syscall6 passes six, zero fills the difference.
	_, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, option, arg2, arg3, arg4, arg5, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// setDumpable makes the beadle non-dumpable, and every engine child
// with it — dumpability is inherited across fork/exec and reset only
// by credential changes, which the beadle never makes after startup.
// This is the belt that closes the piped core_pattern route (see
// limitCoreDumps). It also blocks ptrace and /proc/<pid>/mem reads by
// same-user processes: one less way to snoop the beadle's RAM, which
// serves the same posture.
var setDumpable = func() error {
	return prctl(syscall.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
