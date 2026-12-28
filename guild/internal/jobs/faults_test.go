package jobs_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/protocol"
)

func TestJobEngineBodyFaults(t *testing.T) {
	// The request body cannot be marshalled: a NaN temperature is
	// not a JSON number.
	job := testJobStart()
	nan := math.NaN()
	job.Request.Temperature = &nan
	events := collect(context.Background(),
		runner("http://127.0.0.1:1"), job)
	if len(events) != 1 {
		t.Fatalf("want one error event, got %d", len(events))
	}
	if _, ok := events[0].(*protocol.StreamError); !ok {
		t.Fatalf("want stream.error, got %T", events[0])
	}
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"build engine request") {
		t.Fatalf("message: %q",
			events[0].(*protocol.StreamError).Message)
	}
}

func TestJobUnreachableAndBadURL(t *testing.T) {
	// The resolver names a dead endpoint: the job fails as
	// unreachable.
	dead := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {}))
	dead.Close()
	events := collect(context.Background(),
		runner(dead.URL), testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one error event, got %d", len(events))
	}
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"engine unreachable") {
		t.Fatalf("message: %q",
			events[0].(*protocol.StreamError).Message)
	}
	// The resolver names a URL that cannot even build a request.
	events = collect(context.Background(),
		runner("http://exa mple\x7f.invalid"), testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one error event, got %d", len(events))
	}
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"build engine request") {
		t.Fatalf("message: %q",
			events[0].(*protocol.StreamError).Message)
	}
}

// The SSE lane's odd shapes: comment lines, a [DONE] with no
// finish chunk, an over-long line, and reasoning/tool deltas.
func TestJobSSEArms(t *testing.T) {
	// Comments and a [DONE] with no finish chunk: the finish reads
	// "stop".
	_, srv := startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			": keep-alive\n\n"+
				"data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
				"data: [DONE]\n\n")
	})
	events := collect(context.Background(), runner(srv.URL),
		testJobStart())
	done := events[len(events)-1].(*protocol.StreamDone)
	if done.FinishReason != "stop" {
		t.Fatalf("finish: %q", done.FinishReason)
	}
	// A data line past the frame bound: the scanner refuses it and
	// the job fails as a broken stream.
	_, srv = startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: \"")
		flusher.Flush()
		_, _ = fmt.Fprint(w, strings.Repeat("n",
			protocol.MaxFrameBytes+10))
		flusher.Flush()
	})
	events = collect(context.Background(), runner(srv.URL),
		testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one error event, got %d", len(events))
	}
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"engine stream failed") {
		t.Fatalf("message: %q",
			events[0].(*protocol.StreamError).Message)
	}
	// Reasoning and tool-call deltas ride as their own frames.
	_, srv = startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":"+
				"\"thinking...\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":"+
				"[{\"id\":\"call_1\",\"function\":{\"name\":\"f\"}}]"+
				"}}]}\n\n"+
				"data: [DONE]\n\n")
	})
	events = collect(context.Background(), runner(srv.URL),
		testJobStart())
	var sawReasoning, sawTool bool
	for _, e := range events {
		d, ok := e.(*protocol.StreamDelta)
		if !ok {
			continue
		}
		if d.Reasoning != "" {
			sawReasoning = true
		}
		if len(d.ToolCall) > 0 {
			sawTool = true
		}
	}
	if !sawReasoning || !sawTool {
		t.Fatalf("reasoning=%v tool=%v in %d events",
			sawReasoning, sawTool, len(events))
	}
}

// The JSON lane's garbage body: a bad response, not a clean empty
// completion.
func TestJobJSONGarbage(t *testing.T) {
	_, srv := startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("not json"))
	})
	events := collect(context.Background(), runner(srv.URL),
		testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one error event, got %d", len(events))
	}
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"bad engine response") {
		t.Fatalf("message: %q",
			events[0].(*protocol.StreamError).Message)
	}
}

// The in-band error's shapes: a bare string, and an object with no
// message field (the raw JSON stays legible).
func TestJobInBandErrorShapes(t *testing.T) {
	_, srv := startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			"data: {\"error\":\"bare string refusal\"}\n\n")
	})
	events := collect(context.Background(), runner(srv.URL),
		testJobStart())
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"bare string refusal") {
		t.Fatalf("bare string: %q",
			events[0].(*protocol.StreamError).Message)
	}
	_, srv = startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w,
			"data: {\"error\":{\"code\":400}}\n\n")
	})
	events = collect(context.Background(), runner(srv.URL),
		testJobStart())
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"400") {
		t.Fatalf("raw object: %q",
			events[0].(*protocol.StreamError).Message)
	}
}

// The engine's 429 is its own admission refusal: the job is
// rejected as overloaded, not failed.
func TestJobOverloaded(t *testing.T) {
	_, srv := startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	events := collect(context.Background(), runner(srv.URL),
		testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one reject, got %d", len(events))
	}
	rej, ok := events[0].(*protocol.JobReject)
	if !ok || rej.Reason != protocol.CodeOverloaded {
		t.Fatalf("reject: %+v", events[0])
	}
	// Any other failure status is a failure.
	_, srv = startCaptureEngine(t, func(
		w http.ResponseWriter, r *http.Request,
	) {
		w.WriteHeader(http.StatusBadGateway)
	})
	events = collect(context.Background(), runner(srv.URL),
		testJobStart())
	if !strings.Contains(events[0].(*protocol.StreamError).Message,
		"engine returned") {
		t.Fatalf("status: %q",
			events[0].(*protocol.StreamError).Message)
	}
}

var _ = jobs.Config{}
