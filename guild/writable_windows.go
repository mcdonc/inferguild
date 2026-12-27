//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// probeWritable tries the real thing: create and remove a scratch
// directory inside dir. Windows has no access(2), and the ACL
// checkers imitate it badly (effective rights differ from the
// token's view); a create answers exactly the question serving
// asks — can this process make files there. The remove is retried:
// a just-created directory can resist deletion for a beat when an
// indexer or a virus scanner holds a handle on it, and a transient
// hold must not stop a boot. A crash between the create and the
// remove can leave a .guild-probe-* directory behind; nothing
// reads the state dir's whole listing, so it is litter, not
// corruption. The refusal wording matches the unix side's shape
// so resolveIdentity prints one story at boot.
func probeWritable(dir string) error {
	probe, err := os.MkdirTemp(dir, ".guild-probe-")
	if err != nil {
		return fmt.Errorf("not writable by this user (%w) — "+
			"give the daemon's user write access to it, "+
			"or run `guild attach` as them", err)
	}
	var rmErr error
	for range 5 {
		if rmErr = os.Remove(probe); rmErr == nil {
			return nil
		}
		// Something else removing the probe first (a scanner
		// quarantining it) is success for this probe's purpose:
		// the directory is gone either way.
		if errors.Is(rmErr, fs.ErrNotExist) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("writable but not manageable (%w) — "+
		"the daemon cannot clean up in a directory it cannot "+
		"remove its own files from", rmErr)
}
