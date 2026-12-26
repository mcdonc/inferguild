package jobs_test

// The JSON lane's error shape (issue #366's metering-accuracy
// probe): an OpenAI-compatible engine that answers 200
// application/json with an error object in the body — the shape
// several compat shims produce for in-band failures — must surface
// as stream.error, not as a clean empty completion billed as
// success.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/protocol"
)

func TestRunJSONEngineErrorBodyIsAnError(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"error":{"message":"model not loaded","code":500}}`,
				),
			)
		},
	)
	events := collect(context.Background(), runner(srv.URL), testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one event, got %d: %+v", len(events), events)
	}
	e, ok := events[0].(*protocol.StreamError)
	if !ok {
		t.Fatalf(
			"an in-band engine error became %T — a clean empty completion, "+
				"billed as success",
			events[0],
		)
	}
	if e.Code != protocol.CodeEngineError ||
		e.Message != "engine error: model not loaded" {
		t.Fatalf("error %+v", e)
	}
}

// TestRunJSONEngineErrorBodyWithChoices pins the precedence: a body
// carrying both an error object and choice content is an error —
// the engine's own failure word wins over partial content.
func TestRunJSONEngineErrorBodyWithChoices(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(
				w,
				`{"choices":[{"index":0,"message":{"role":"assistant",`+
					`"content":"half a reply"},"finish_reason":"stop"}],`+
					`"error":{"message":"aborted mid-generation"}}`,
			)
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
	if !strings.Contains(e.Message, "aborted mid-generation") {
		t.Fatalf("error %+v", e)
	}
}

// TestRunSSEErrorChunkStillBounded pins the SSE lane's in-band
// error beside the JSON one: an error chunk mid-stream ends the job
// as stream.error with the engine's message.
func TestRunSSEErrorChunkStillBounded(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(
				w,
				"data: {\"error\":{\"message\":\"detokenization failed\"}}\n\n",
			)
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
	if !strings.Contains(e.Message, "detokenization failed") {
		t.Fatalf("error %+v", e)
	}
}

// TestRunJSONEngineErrorStringShape pins the shim that answers with
// a bare string: still stream.error, and the message is the string
// itself, not a decode failure's gibberish.
func TestRunJSONEngineErrorStringShape(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"error":"model not loaded"}`)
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
	if want := "engine error: model not loaded"; e.Message != want {
		t.Fatalf("message = %q, want %q", e.Message, want)
	}
}

// TestRunJSONEngineErrorNullIsNotAnError pins the null guard: an
// engine that echoes `"error": null` on success is a success.
func TestRunJSONEngineErrorNullIsNotAnError(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(
				w,
				`{"choices":[{"index":0,"message":{"role":"assistant",`+
					`"content":"fine"},"finish_reason":"stop"}],`+
					`"error":null}`,
			)
		},
	)
	events := collect(context.Background(), runner(srv.URL), testJobStart())
	if len(events) != 2 {
		t.Fatalf("want delta + done, got %d: %+v", len(events), events)
	}
	if _, ok := events[0].(*protocol.StreamDelta); !ok {
		t.Fatalf("want a delta, got %T", events[0])
	}
}

// TestRunSSEErrorStringShape pins the SSE lane's twin: a bare-string
// error chunk is stream.error with the string itself, not a decode
// failure's gibberish.
func TestRunSSEErrorStringShape(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"error\":\"detokenization failed\"}\n\n")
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
	if want := "engine error: detokenization failed"; e.Message != want {
		t.Fatalf("message = %q, want %q", e.Message, want)
	}
}
