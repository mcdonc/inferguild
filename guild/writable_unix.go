//go:build !windows

package main

import (
	"fmt"
	"syscall"
)

// probeWritable asks the kernel whether this user may write into
// dir: access(2) with W_OK, a read-only probe that changes nothing
// on the filesystem. The wrapped refusal names the mending act —
// resolveIdentity prints it verbatim at boot. posixWOK is POSIX's
// write-access mode: Go 1.27 dropped syscall's mode constants, and
// the value is fixed by the interface (faccessat/at-fdcwd
// semantics), not the platform.
const posixWOK = 0x2

func probeWritable(dir string) error {
	if err := syscall.Access(dir, posixWOK); err != nil {
		return fmt.Errorf("not writable by this user (%w) — "+
			"chown it to the daemon's user, "+
			"or run `guild attach` as them", err)
	}
	return nil
}
