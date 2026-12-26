package main

// The CLI's test plumbing (issue #290): execGuildhall drives the
// real cobra tree the way the binary does — the same dispatch, the
// same flags, the same help — with both streams through pipes and
// the exit code back. The verb tests go through it, so what they
// pin is the shipped surface, not a side door.

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
)

// execGuildhall runs the guildhall tree with args and returns the
// exit code plus the captured stdout and stderr. A runner's code
// travels through exitCode; an error from cobra itself (an unknown
// command or flag) is a usage error, exit 2 — the same mapping main
// runs.
func execGuildhall(
	t *testing.T, args ...string,
) (code int, out, errOut string) {
	t.Helper()
	root := newRootCmd()
	root.SetArgs(args)
	return execRoot(t, root)
}

// execRoot runs one command tree through the pipe capture. The
// runners write to os.Stdout and os.Stderr directly and cobra's own
// output (help, refusals) to its writers — os.Stdout and os.Stderr
// by default — so both streams go through pipes for the run.
func execRoot(
	t *testing.T, root *cobra.Command,
) (code int, out, errOut string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	rOut, wOut, err1 := os.Pipe()
	rErr, wErr, err2 := os.Pipe()
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	os.Stdout, os.Stderr = wOut, wErr
	var outBuf, errBuf bytes.Buffer
	doneOut := make(chan struct{})
	doneErr := make(chan struct{})
	go func() { _, _ = io.Copy(&outBuf, rOut); close(doneOut) }()
	go func() { _, _ = io.Copy(&errBuf, rErr); close(doneErr) }()
	exitCode = 0
	execErr := root.Execute()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = wOut.Close()
	_ = wErr.Close()
	<-doneOut
	<-doneErr
	_ = rOut.Close()
	_ = rErr.Close()
	if execErr != nil {
		return 2, outBuf.String(), errBuf.String()
	}
	return exitCode, outBuf.String(), errBuf.String()
}

// TestRootVersion pins the root --version (#350): the daemon root
// carries the flag (addDaemonFlags), and runDaemon prints the
// version stamp and exits 0 before any boot work — the same line
// every stamped build reports.
func TestRootVersion(t *testing.T) {
	code, out, errOut := execGuildhall(t, "--version")
	if code != 0 {
		t.Fatalf("guildhall --version: exit %d, want 0", code)
	}
	if errOut != "" {
		t.Fatalf("guildhall --version: stderr %q, want empty", errOut)
	}
	if want := "guildhall " + version + "\n"; out != want {
		t.Fatalf("guildhall --version: stdout %q, want %q", out, want)
	}
}
