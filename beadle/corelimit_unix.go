//go:build unix

package main

import "syscall"

// setCoreLimit is the core-dump discipline's first seam (#23): it is
// syscall.Setrlimit, held in a var so the unit test can observe the
// exact call. RLIMIT_CORE 0 forbids core dumps where the kernel
// consults the rlimit. The rlimit is the one half of the discipline
// that reaches the engine children: rlimits survive fork and exec.
var setCoreLimit = syscall.Setrlimit

// limitCoreDumps disarms core dumps for the beadle's own process two
// ways: RLIMIT_CORE 0, and non-dumpability (setDumpable). On Linux
// the second is the belt that holds on systemd distros — core_pattern
// is a pipe to systemd-coredump there, and the kernel does not
// consult RLIMIT_CORE for pipe handlers. The engine children inherit
// the rlimit half only; execve resets the dumpable flag, so a child
// keeps the file-pattern protection but not the pipe protection (see
// setDumpable for the residual and where it closes). A core dump is
// RAM on disk: a snapshot of a generation mid-flight. The beadle
// disarms before it spawns anything, which is why main calls this
// first. Best effort by design: a platform or sandbox that refuses
// gets a stderr line, not a refused start — a beadle that serves with
// core dumps possible beats one that refuses to run.
func limitCoreDumps() error {
	if err := setCoreLimit(
		syscall.RLIMIT_CORE,
		&syscall.Rlimit{Cur: 0, Max: 0},
	); err != nil {
		return err
	}
	return setDumpable()
}
