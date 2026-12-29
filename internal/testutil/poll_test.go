package testutil_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/testutil"
)

func TestPollHolds(t *testing.T) {
	testutil.Poll(t, "an immediate condition", time.Second,
		func() bool { return true })
	testutil.WaitFor(t, func() bool { return true })
}

// TestPollTimeoutPaths covers the helpers' timeout branches, which
// the green suite never reaches on its own: the child (this test
// binary re-run with an env marker, the lockfile crash test's
// pattern) waits on a condition that never holds, so both helpers
// report their failure, and the parent checks both reports arrived.
// The child's failure is the point, so the parent only reads its
// output. The context bounds a hung child, so the parent never
// waits past the suite's patience.
func TestPollTimeoutPaths(t *testing.T) {
	const what = "a condition that never holds"
	if os.Getenv("TESTUTIL_TIMEOUT_CHILD") == "1" {
		testutil.Poll(t, what, 10*time.Millisecond, func() bool { return false })
		testutil.WaitFor(t, func() bool { return false })
		return
	}
	// Forward the coverage directory when the parent runs under one,
	// so the child's counters land in the same place and the timeout
	// branches count as covered.
	args := []string{"-test.run=^TestPollTimeoutPaths$"}
	for _, a := range os.Args {
		if strings.HasPrefix(a, "-test.gocoverdir=") {
			args = append(args, a)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), "TESTUTIL_TIMEOUT_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the child should have failed, but it passed: %s", out)
	}
	for _, want := range []string{
		"timed out waiting for " + what,
		"condition not met within 2s",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the child's report lacks %q:\n%s", want, out)
		}
	}
}
