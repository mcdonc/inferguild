// Package testutil holds the wait helpers the suite shares
// (issue #454). Tests import it, so none of it links into the
// binaries.
//
// The helpers replace fixed sleeps: a test waits on a condition
// instead of on the wall clock, and a loaded runner slows the
// condition rather than the deadline.
package testutil

import (
	"testing"
	"time"
)

// pollInterval is how often the helpers re-check the condition.
const pollInterval = 2 * time.Millisecond

// Poll waits for cond to hold, failing the test on deadline.
func Poll(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(pollInterval)
	}
	t.Errorf("timed out waiting for %s", what)
}

// WaitFor waits for cond to hold within the default deadline,
// failing the test on timeout.
func WaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	end := time.Now().Add(2 * time.Second)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(pollInterval)
	}
	t.Fatalf("condition not met within 2s")
}
