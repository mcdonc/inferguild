//go:build windows

package main

import (
	"fmt"
	"os"
)

// probeWritable tries the real thing: create and remove a scratch
// directory inside dir. Windows has no access(2), and the ACL
// checkers imitate it badly (effective rights differ from the
// token's view); a create answers exactly the question serving
// asks — can this process make files there. The probe leaves
// nothing behind: the remove runs the moment the create succeeds,
// and a failure either way is the refusal, wrapped like the unix
// side's so resolveIdentity prints one shape at boot.
func probeWritable(dir string) error {
	probe, err := os.MkdirTemp(dir, ".guild-probe-")
	if err != nil {
		return fmt.Errorf("not writable by this user (%w) — "+
			"give the daemon's user write access to it, "+
			"or run `guild attach` as them", err)
	}
	if err := os.Remove(probe); err != nil {
		return fmt.Errorf("writable but not manageable (%w) — "+
			"the daemon cannot keep state in a directory it "+
			"cannot clean", err)
	}
	return nil
}
