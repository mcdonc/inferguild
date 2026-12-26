package main

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
)

func execGuild(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	root := newRootCmd()
	root.SetArgs(args)
	return execRoot(t, root)
}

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

func serveOptsFrom(t *testing.T, args ...string) *daemonOpts {
	t.Helper()
	cmd := newServeCmd()
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatalf("serve ParseFlags(%q): %v", args, err)
	}
	return resolveDaemonOpts(cmd)
}

func TestRootVersion(t *testing.T) {
	code, out, errOut := execGuild(t, "--version")
	if code != 0 {
		t.Fatalf("guild --version: exit %d, want 0", code)
	}
	if errOut != "" {
		t.Fatalf("guild --version: stderr %q, want empty", errOut)
	}
	if want := "guild " + version + "\n"; out != want {
		t.Fatalf("guild --version: stdout %q, want %q", out, want)
	}

	code, out, errOut = execGuild(t, "serve", "--version")
	if code != 0 {
		t.Fatalf("guild serve --version: exit %d, want 0", code)
	}
	if errOut != "" {
		t.Fatalf("guild serve --version: stderr %q, want empty", errOut)
	}
	if want := "guild " + version + "\n"; out != want {
		t.Fatalf("guild serve --version: stdout %q, want %q", out, want)
	}
}
