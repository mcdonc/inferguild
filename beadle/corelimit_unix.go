//go:build unix

package main

import "syscall"

// setCoreLimit is the core-dump discipline's seam (#23): it is
// syscall.Setrlimit, held in a var so the unit test can observe the
// exact call. RLIMIT_CORE 0 forbids core dumps for the beadle — and,
// because a child inherits its parent's limits across fork/exec, for
// every engine child spawned after it. A core dump is RAM on disk: a
// snapshot of a generation mid-flight. The beadle disarms before it
// spawns anything, which is why main calls this first.
var setCoreLimit = syscall.Setrlimit

// limitCoreDumps sets RLIMIT_CORE to zero, soft and hard — soft-only
// could be raised back, and a nonzero hard limit would let a child
// re-arm itself. Best effort by design: a platform or sandbox that
// refuses the limit gets a stderr line, not a refused start — a
// beadle that serves with core dumps possible beats one that refuses
// to run.
func limitCoreDumps() error {
	return setCoreLimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0})
}
