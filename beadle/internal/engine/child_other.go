//go:build !linux

package engine

import "syscall"

// sysProcAttr is the non-Linux half of the orphan guard: there is no
// Pdeathsig off Linux, so a hard-killed beadle's children are left
// to the service manager's process tracking; a graceful shutdown
// still kills them here.
func sysProcAttr() *syscall.SysProcAttr { return nil }
