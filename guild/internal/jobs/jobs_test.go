package jobs_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mcdonc/inferguild/guild/internal/jobs"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

func testJobStart() *protocol.JobStart {
	return &protocol.JobStart{
		Job:   "j_1",
		Model: "mock-8b-q4",
		Request: protocol.ChatRequest{
			Messages: []protocol.ChatMessage{
				{Role: "user", Content: []byte(`"hello guild"`)},
			},
		},
	}
}

func collect(
	ctx context.Context,
	r *jobs.Runner,
	job *protocol.JobStart,
) []protocol.Message {
	var mu sync.Mutex
	var out []protocol.Message
	r.Run(ctx, job, func(m protocol.Message) {
		mu.Lock()
		defer mu.Unlock()
		out = append(out, m)
	})
	return out
}

type lastEngineBody struct {
	mu   sync.Mutex
	body []byte
}

func (l *lastEngineBody) get() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.body
}

func startCaptureEngine(
	t *testing.T,
	chat http.HandlerFunc,
) (*lastEngineBody, *httptest.Server) {
	t.Helper()
	cap := &lastEngineBody{}
	mux := http.NewServeMux()
	mux.HandleFunc(
		"/v1/chat/completions",
		func(w http.ResponseWriter, r *http.Request) {
			b := make([]byte, 0, 1024)
			buf := make([]byte, 1024)
			for {
				n, err := r.Body.Read(buf)
				b = append(b, buf[:n]...)
				if err != nil {
					break
				}
			}
			cap.mu.Lock()
			cap.body = b
			cap.mu.Unlock()
			chat(w, r)
		},
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return cap, srv
}

func fixedResolver(url string) func(string) (string, bool) {
	return func(string) (string, bool) { return url, true }
}

func runner(url string) *jobs.Runner {
	return jobs.New(jobs.Config{Resolve: fixedResolver(url)})
}

func TestRunNormalizesSSE(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, piece := range []string{
				`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
				`{"choices":[{"index":0,"delta":{"content":"hello "}}]}`,
				`{"choices":[{"index":0,"delta":{"content":"guild"}}]}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":2,` +
					`"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}}`,
			} {
				fmt.Fprintf(w, "data: %s\n\n", piece)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		},
	)

	events := collect(context.Background(), runner(srv.URL), testJobStart())
	var text strings.Builder
	var done *protocol.StreamDone
	for _, m := range events {
		switch ev := m.(type) {
		case *protocol.StreamDelta:
			text.WriteString(ev.Text)
			if ev.MID != "" || ev.Type != "" {
				t.Fatalf(
					"delta carries envelope fields; the session stamps those: %+v",
					ev.Envelope,
				)
			}
		case *protocol.StreamDone:
			done = ev
		default:
			t.Fatalf("unexpected event %T", m)
		}
	}
	if text.String() != "hello guild" {
		t.Fatalf("text %q", text.String())
	}
	if done == nil {
		t.Fatalf("no stream.done")
	}
	if done.FinishReason != "stop" {
		t.Fatalf("finish %q", done.FinishReason)
	}
	if done.UsageReport.PromptTokens != 2 ||
		done.UsageReport.OutputTokens != 2 ||
		done.UsageReport.CachedPromptTokens != 1 {
		t.Fatalf("usage %+v", done.UsageReport)
	}
	if done.Job != "j_1" {
		t.Fatalf("job id %q", done.Job)
	}
}

func TestEngineRequestBody(t *testing.T) {
	cap, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(
				w,
				"data: %s\n\n",
				`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			)
			fmt.Fprintf(
				w,
				"data: %s\n\n",
				`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":0}}`,
			)
			fmt.Fprint(w, "data: [DONE]\n\n")
		},
	)

	job := testJobStart()

	if err := json.Unmarshal(
		[]byte(`{"x_guild_note":"keep me","user":"pinned-1",`+
			`"messages":[{"role":"user","content":"hi"}],"stream":false}`),
		&job.Request,
	); err != nil {
		t.Fatalf("decode client body: %v", err)
	}
	collect(context.Background(), runner(srv.URL), job)

	body := string(cap.get())
	for _, want := range []string{
		`"x_guild_note":"keep me"`,
		`"user":"pinned-1"`,
		`"model":"mock-8b-q4"`,
		`"stream":true`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("engine body missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, `"stream":false`) {
		t.Fatalf("stream:false relayed to the engine: %s", body)
	}
}

func TestRunEngineError(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		},
	)
	events := collect(context.Background(), runner(srv.URL), testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one event, got %d", len(events))
	}
	e, ok := events[0].(*protocol.StreamError)
	if !ok {
		t.Fatalf("want stream.error, got %T", events[0])
	}
	if e.Code != protocol.CodeEngineError ||
		!strings.Contains(e.Message, "502") {
		t.Fatalf("error %+v", e)
	}

	_, srv2 := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(
				w,
				"data: %s\n\n",
				`{"choices":[{"index":0,"delta":{"content":"partial"}}]}`,
			)

		},
	)
	events = collect(context.Background(), runner(srv2.URL), testJobStart())
	if len(events) != 2 {
		t.Fatalf("want delta + error, got %d", len(events))
	}
	if e, ok := events[1].(*protocol.StreamError); !ok ||
		!strings.Contains(e.Message, "[DONE]") {
		t.Fatalf("want EOF error naming the missing [DONE], got %+v", events[1])
	}

	unresolved := jobs.New(
		jobs.Config{Resolve: func(string) (string, bool) { return "", false }},
	)
	events = collect(context.Background(), unresolved, testJobStart())
	if len(events) != 1 {
		t.Fatalf("want one event, got %d", len(events))
	}
	if e, ok := events[0].(*protocol.StreamError); !ok ||
		!strings.Contains(e.Message, "mock-8b-q4") {
		t.Fatalf("want unresolvable-model error, got %+v", events[0])
	}
}

func TestRunJSONEngine(t *testing.T) {
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"choices":[{"index":0,"message":{"role":"assistant",` +
						`"content":"whole reply"},"finish_reason":"stop"}],` +
						`"usage":{"prompt_tokens":1,"completion_tokens":2,` +
						`"prompt_tokens_details":{"cached_tokens":1}}}`,
				),
			)
		},
	)
	events := collect(context.Background(), runner(srv.URL), testJobStart())
	if len(events) != 2 {
		t.Fatalf("want delta + done, got %d", len(events))
	}
	d, ok := events[0].(*protocol.StreamDelta)
	if !ok || d.Text != "whole reply" {
		t.Fatalf("delta %+v", events[0])
	}
	done, ok := events[1].(*protocol.StreamDone)
	if !ok || done.UsageReport.OutputTokens != 2 ||
		done.UsageReport.CachedPromptTokens != 1 {
		t.Fatalf("done %+v", events[1])
	}
}

func TestRunCancelledEmitsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	_, srv := startCaptureEngine(
		t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(
				w,
				"data: %s\n\n",
				`{"choices":[{"index":0,"delta":{"content":"one"}}]}`,
			)
			cancel()

			<-r.Context().Done()
		},
	)
	events := collect(ctx, runner(srv.URL), testJobStart())
	for _, m := range events {
		if _, ok := m.(*protocol.StreamError); ok {
			t.Fatalf(
				"cancelled job emitted stream.error (§5: neither done nor error)",
			)
		}
		if _, ok := m.(*protocol.StreamDone); ok {
			t.Fatalf(
				"cancelled job emitted stream.done (§5: neither done nor error)",
			)
		}
	}
}

func TestRunAgainstMockengine(t *testing.T) {
	eng, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 1}},
	})
	if err != nil {
		t.Fatalf("mockengine: %v", err)
	}
	srv := httptest.NewServer(eng.Handler())
	t.Cleanup(srv.Close)

	events := collect(context.Background(), runner(srv.URL), testJobStart())
	var text strings.Builder
	var done *protocol.StreamDone
	for _, m := range events {
		switch ev := m.(type) {
		case *protocol.StreamDelta:
			text.WriteString(ev.Text)
		case *protocol.StreamDone:
			done = ev
		case *protocol.StreamError:
			t.Fatalf("stream.error: %+v", ev)
		}
	}
	if !strings.HasPrefix(text.String(), "mock") || text.String() == "" {
		t.Fatalf("reply %q", text.String())
	}
	if done == nil || done.FinishReason != "stop" ||
		done.UsageReport.OutputTokens == 0 {
		t.Fatalf("done %+v", done)
	}
}
