//go:build unix

package main

import "syscall"

// setCoreLimit is the core-dump discipline's first seam (#23): it is
// syscall.Setrlimit, held in a var so the unit test can observe the
// exact call. RLIMIT_CORE 0 forbids core dumps where the kernel
// consults the rlimit. The rlimit is the one half of the discipline
// that reaches the engine children: rlimits survive fork and exec.
var setCoreLimit = syscall.Setrlimit

func limitCoreDumps() error {
	if err := setCoreLimit(
		syscall.RLIMIT_CORE,
		&syscall.Rlimit{Cur: 0, Max: 0},
	); err != nil {
		return err
	}
	return setDumpable()
}
