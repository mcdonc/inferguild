//go:build unix

package main

import "syscall"

// setCoreLimit is the core-dump discipline's first seam (#23): it is
// syscall.Setrlimit, held in a var so the unit test can observe the
// exact call. RLIMIT_CORE 0 forbids core dumps where the kernel
// consults the rlimit.
var setCoreLimit = syscall.Setrlimit

// limitCoreDumps disarms core dumps two ways, both inherited by the
// engine children across fork/exec: RLIMIT_CORE 0, and
// non-dumpability (setDumpable). On Linux the second is the belt
// that holds on systemd distros — core_pattern is a pipe to
// systemd-coredump there, and the kernel does not consult RLIMIT_CORE
// for pipe handlers. A core dump is RAM on disk: a snapshot of a
// generation mid-flight. The beadle disarms before it spawns
// anything, which is why main calls this first. Best effort by
// design: a platform or sandbox that refuses gets a stderr line, not
// a refused start — a beadle that serves with core dumps possible
// beats one that refuses to run.
func limitCoreDumps() error {
	if err := setCoreLimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0}); err != nil {
		return err
	}
	return setDumpable()
}
