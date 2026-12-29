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

// pollInterval is how often the helpers re-check a condition.
const pollInterval = 2 * time.Millisecond

// WaitUntil reports whether cond comes to hold within deadline.
// It never fails the test. A waiter whose timeout must stop the
// test (its return value is read straight after, and the zero
// value would panic) checks the result and calls t.Fatalf itself,
// with the state a slow runner needs to see.
func WaitUntil(deadline time.Duration, cond func() bool) bool {
	return WaitUntilEvery(deadline, pollInterval, cond)
}

// WaitUntilEvery is WaitUntil for a condition that is expensive
// to evaluate (an HTTP round trip, a store read over a wire): the
// caller picks the re-check interval.
func WaitUntilEvery(deadline, every time.Duration, cond func() bool) bool {
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return true
		}
		time.Sleep(every)
	}
	return false
}

// Poll waits for cond to hold, failing the test on deadline. The
// failure reports and the test keeps running, so it suits waits
// whose zero value the next statements still handle. A waiter that
// returns the value it waited for must use WaitUntil with a fatal
// check instead, or a timeout panics on the zero return.
func Poll(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	if !WaitUntil(deadline, cond) {
		t.Errorf("timed out waiting for %s", what)
	}
}

// WaitFor waits for cond to hold within the default deadline,
// failing the test fatally on timeout: the test stops there.
func WaitFor(t *testing.T, cond func() bool) {
	t.Helper()
	if !WaitUntil(2*time.Second, cond) {
		t.Fatalf("condition not met within 2s")
	}
}
