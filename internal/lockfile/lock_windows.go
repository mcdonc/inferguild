//go:build windows

package lockfile

import (
	"os"
	"syscall"
	"unsafe"
)

// kernel32 carries the byte-range lock calls the Windows side uses
// in place of flock. The raw DLL form keeps the repo's rule of no
// new dependency for a handful of syscalls; golang.org/x/sys
// wraps the same calls for exactly this use.
var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// lockfileExclusiveLock is LockFileEx's exclusive flag (winbase.h).
const lockfileExclusiveLock = 0x00000002

// lock takes an exclusive byte-range lock over the sidecar's whole
// range (0 to the platform's max uintptr pair — the sidecar is
// never written, so any shared range answers the same question:
// one writer at a time on this file). The handle is synchronous,
// and no FAIL_IMMEDIATELY flag is passed, so the call blocks until
// the current holder releases — flock's waiting semantics. A
// process death closes the handle, Windows drops the range with
// it, and a crashed writer cannot wedge the store.
func lock(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procLockFileEx.Call(
		uintptr(f.Fd()),
		lockfileExclusiveLock,
		0,
		^uintptr(0),
		^uintptr(0),
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return err
	}
	return nil
}

// unlock drops the byte-range lock. Exclusive's deferred
// close would release it anyway; the explicit drop keeps the
// release and the close from racing the next writer's open on the
// same path.
func unlock(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procUnlockFileEx.Call(
		uintptr(f.Fd()),
		0,
		^uintptr(0),
		^uintptr(0),
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return err
	}
	return nil
}
