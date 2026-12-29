package jobs_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// A cancellation mid-stream: the scanner's buffer still holds
// frames the client has not processed when the context ends, so the
// loop's context check fires and the run returns quietly.
func TestCancelMidStream(t *testing.T) {
	const frames = 30
	_, srv := startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// One write: the whole burst lands in the scanner's buffer
		// in a single read.
		for i := 0; i < frames; i++ {
			_, _ = fmt.Fprintf(w,
				"data: {\"choices\":[{\"delta\":{\"content\":\"f%d\"}}]}\n\n", i)
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// The stream then stalls until the client cancels.
		<-r.Context().Done()
	})
	defer srv.Close()

	r := runner(srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The emit is slow: the cancel lands with most of the burst
	// still buffered, and the next scan answers from the buffer
	// with the context already ended.
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, testJobStart(), func(m protocol.Message) {
			time.Sleep(20 * time.Millisecond)
			_ = m
		})
	}()
	// Let the burst buffer before the cancel lands.
	time.Sleep(60 * time.Millisecond)
	cancel()
	select {
	case <-done:
		// The run returned on the ended context.
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not return after the cancel")
	}
}

// An empty data payload: the SSE lane skips it and carries on to
// the real frame.
func TestEmptyDataPayloadSkipped(t *testing.T) {
	_, srv := startCaptureEngine(t, func(
		w http.ResponseWriter, _ *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w,
			"data:\n\n"+
				"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
				"data: [DONE]\n\n")
	})
	defer srv.Close()

	msgs := collect(context.Background(), runner(srv.URL), testJobStart())
	var deltas int
	for _, m := range msgs {
		if d, ok := m.(*protocol.StreamDelta); ok && d.Text == "hi" {
			deltas++
		}
	}
	if deltas != 1 {
		t.Fatalf("deltas = %d, want 1 — the empty payload broke the lane",
			deltas)
	}
}
