// selftest.go — the audit proving its own detection, e2elane
// --selftest's shape: a deliberately broken bundle must fail the
// check, and the same bundle with its dependencies satisfied must
// pass. The fixtures need no compiler: a dynamic ELF (the audit
// binary itself, or the shell when the build is cgo-less) is the
// engine stand-in; unmet, its DT_NEEDED entries are the violation,
// and stub files carrying the missing names in lib/ are the repair.
// The audit resolves names statically (a member of lib/ or bin/
// with that name), so a stub is a legitimate stand-in here exactly
// as it is in the tests.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func selfTest() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("the selftest plants a linux ELF (running %s/%s)",
			runtime.GOOS, runtime.GOARCH)
	}
	donor, ok := donorELF()
	if !ok {
		return fmt.Errorf(
			"no dynamic ELF donor found (tried the audit binary and /bin/sh)",
		)
	}
	dir, err := os.MkdirTemp("", "engine-audit-selftest")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "lib"), 0o755); err != nil {
		return err
	}

	// 1. The layout pins: an empty bundle must fail even though it
	// carries no unresolved dependency — the audit also pins the
	// launch shape the bundled loader needs.
	if failsNot(dir) {
		return fmt.Errorf(
			"an empty bundle passed the audit — the layout pins are dead",
		)
	}

	// 2. The negative control: the engine stand-in is a dynamic
	// ELF whose DT_NEEDED entries resolve nowhere in the empty
	// lib/. The wrapper and the layout go in; the needs stay unmet.
	needed, err := plantUnmet(dir, donor)
	if err != nil {
		return err
	}
	if vs := check(dir, CPU); len(vs) == 0 {
		return fmt.Errorf(
			"a bundle with unmet DT_NEEDED entries passed: %v",
			needed,
		)
	} else {
		// The failure must be the DT_NEEDED verdicts, not the layout
		// pins alone: each unmet need is named in a verdict, or the
		// negative control proves nothing about dependency detection.
		joined := strings.Join(vs, "\n")
		for _, n := range needed {
			if !strings.Contains(joined, n) {
				return fmt.Errorf(
					"the broken bundle failed, but no verdict names the unmet need %q — %v",
					n,
					vs,
				)
			}
		}
	}

	// 3. The repair: one stub per unmet need plus the loader the
	// launch shape wants. The same bundle must pass now.
	if err := stubAll(dir, needed); err != nil {
		return err
	}
	if vs := check(dir, CPU); len(vs) != 0 {
		return fmt.Errorf("the repaired bundle still fails: %v", vs)
	}

	// 4. The repair must be real: pulling one stub back out fails
	// the audit again.
	last := needed[len(needed)-1]
	if err := os.Remove(filepath.Join(dir, "lib", last)); err != nil {
		return err
	}
	if failsNot(dir) {
		return fmt.Errorf("a bundle missing %q passed the audit", last)
	}
	return nil
}

// failsNot inverts check: true when the audit FAILS the bundle (the
// expected verdict in the selftest's broken stages).
func failsNot(dir string) bool {
	return len(check(dir, CPU)) == 0
}

// donorELF finds the selftest's engine stand-in: a readable ELF with
// DT_NEEDED entries. The audit binary itself is usually one, but a
// cgo-less build is static; the shell is a dynamic donor on every
// Linux this lane runs on (the Nix bash, the runners' dash).
func donorELF() (string, bool) {
	if me, err := os.Executable(); err == nil {
		if needed, err := readNeeded(me); err == nil && len(needed) > 0 {
			return me, true
		}
	}
	needed, err := readNeeded("/bin/sh")
	if err == nil && len(needed) > 0 {
		return "/bin/sh", true
	}
	return "", false
}

// plantUnmet stages the broken bundle: the engine stand-in with its
// needs unmet, the wrapper beside it, libc and the loader in lib/
// (the layout pins alone must not be what fails here). It returns
// the unmet needs the repair will satisfy.
func plantUnmet(dir, donor string) ([]string, error) {
	body, err := os.ReadFile(donor)
	if err != nil {
		return nil, err
	}
	engine := filepath.Join(dir, "bin", "llama-server")
	if err := os.WriteFile(engine, body, 0o755); err != nil {
		return nil, err
	}
	needed, err := readNeeded(engine)
	if err != nil {
		return nil, err
	}
	if len(needed) == 0 {
		return nil, fmt.Errorf(
			"the planted ELF carries no DT_NEEDED — the negative control is vacuous",
		)
	}
	wrapper := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(
		filepath.Join(dir, "bin", "llama-server-run"),
		[]byte(wrapper),
		0o755,
	); err != nil {
		return nil, err
	}
	// The launch-shape stubs go in only when they are not the
	// donor's own needs: a libc-only donor (a CGO Go binary's usual
	// shape) with libc pre-planted has nothing unmet, and the
	// negative control passes vacuously — the runner CI caught
	// exactly that. Skipping the collision leaves the need unmet and
	// the layout pin for it unmet too; the repair satisfies both.
	for _, name := range []string{"libc.so.6", "ld-linux-x86-64.so.2"} {
		planted := false
		for _, n := range needed {
			if n == name {
				planted = true
				break
			}
		}
		if planted {
			continue
		}
		if err := os.WriteFile(
			filepath.Join(dir, "lib", name),
			[]byte("stub"),
			0o644,
		); err != nil {
			return nil, err
		}
	}
	return needed, nil
}

// stubAll satisfies every unmet need with a stub member of lib/.
func stubAll(dir string, needed []string) error {
	for _, n := range needed {
		p := filepath.Join(dir, "lib", n)
		if _, err := os.Stat(p); err == nil {
			continue // the layout stage already placed it
		}
		if err := os.WriteFile(p, []byte("stub"), 0o644); err != nil {
			return err
		}
	}
	return nil
}
