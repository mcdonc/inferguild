package jobs_test

// #379: the engine's 429 is its own admission backpressure — all
// slots busy — not a job failure. The runner answers it as §7's
// job.reject {"reason": "overloaded"} so the gateway reroutes, the
// client sees the retryable 503 instead of a 502, and #276's
// rolling ratio learns the node runs over capacity. Every other
// failure status stays a job failure (stream.error).

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

// TestRun429RejectsOverloaded pins the mapping: an engine that
// answers 429 (its admission cap, reached through traffic the
// daemon's gate does not count) produces one job.reject with the
// overloaded reason — never a stream.error.
func TestRun429RejectsOverloaded(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "all slots busy", http.StatusTooManyRequests)
		},
	)
	events := collect(context.Background(), runner(srv.URL), testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one event, got %d: %+v", len(events), events)
	}
	rej, ok := events[0].(*protocol.JobReject)
	if !ok {
		t.Fatalf(
			"an engine 429 became %T — a job failure, not the §7 reject",
			events[0],
		)
	}
	if rej.Job != "j_1" || rej.Reason != protocol.CodeOverloaded {
		t.Fatalf("reject %+v, want j_1 overloaded", rej)
	}
}

// TestRunOtherFailureStatusStaysJobFailure pins the "only the 429"
// half: a 503 from the engine is a job failure, the shape the
// client sees as a 502 — not a reject the gateway would reroute.
func TestRunOtherFailureStatusStaysJobFailure(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "engine down", http.StatusServiceUnavailable)
		},
	)
	events := collect(context.Background(), runner(srv.URL), testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one event, got %d: %+v", len(events), events)
	}
	e, ok := events[0].(*protocol.StreamError)
	if !ok {
		t.Fatalf("want stream.error, got %T", events[0])
	}
	if e.Code != protocol.CodeEngineError ||
		!strings.Contains(e.Message, "503") {
		t.Fatalf("error %+v", e)
	}
}
