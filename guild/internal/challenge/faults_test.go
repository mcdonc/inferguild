package challenge_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/challenge"
	"github.com/mcdonc/inferguild/protocol"
)

// A dispatch whose engine answer stalls past the runner's budget:
// the read fails with the context ended, and the whole set goes
// silent — the scheduler re-dispatches.
func TestAbandonedProbeEmitsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			// The answer starts, then the body stalls until the
			// runner's budget runs out.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"delta":`))
			// The stall ends on its own timer too: a blocked
			// handler would hold the test's cleanup hostage.
			select {
			case <-r.Context().Done():
			case <-time.After(1 * time.Second):
			}
		}))
	t.Cleanup(srv.Close)

	r := challenge.New(challenge.Config{
		Resolve: func(model string) (string, bool) {
			return srv.URL, true
		},
		Verify:  passAll,
		Timeout: 200 * time.Millisecond,
		Log:     discard(),
	})
	emit := make(chan protocol.Message, 1)
	go r.Run(context.Background(), dispatch("mock-8b-q4",
		profileProbe("p1")),
		func(m protocol.Message) { emit <- m })
	select {
	case m := <-emit:
		t.Fatalf("an abandoned set emitted %T", m)
	case <-time.After(2 * time.Second):
		// The silence is the runner's contract.
	}
}

// A probe whose answer starts — the headers flushed, a partial
// body — then stalls: the read fails with the context ended, the
// probe result carries no error, and the whole set goes silent.
func TestFlushedThenStalledProbeEmitsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"delta":`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(1 * time.Second):
			}
		}))
	t.Cleanup(srv.Close)

	r := challenge.New(challenge.Config{
		Resolve: func(model string) (string, bool) {
			return srv.URL, true
		},
		Verify:  passAll,
		Timeout: 200 * time.Millisecond,
		Log:     discard(),
	})
	emit := make(chan protocol.Message, 1)
	go r.Run(context.Background(), dispatch("mock-8b-q4",
		profileProbe("p1")),
		func(m protocol.Message) { emit <- m })
	select {
	case m := <-emit:
		t.Fatalf("a stalled set emitted %T", m)
	case <-time.After(2 * time.Second):
		// The silence is the runner's contract.
	}
}
