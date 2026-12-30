package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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

// TestRunLogsLifecycle pins #416: at the daemon's default log level
// the runner logs one line before the job and one after it — the
// start, then the outcome: the finish reason, the error code and
// message, or the cancellation (§5's silent job). Each subtest steps
// the clock by its own duration, so a hardcoded elapsed constant
// cannot satisfy all three while the logger carries nil
// HandlerOptions — the shape the daemon builds — pinning the lines'
// visibility at the default level.
func TestRunLogsLifecycle(t *testing.T) {
	logged := func(url string, step time.Duration) (*jobs.Runner, *bytes.Buffer) {
		base := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
		calls := 0
		buf := &bytes.Buffer{}
		r := jobs.New(jobs.Config{
			Resolve: fixedResolver(url),
			Now: func() time.Time {
				calls++
				if calls == 1 {
					return base
				}
				return base.Add(step)
			},
			Log: slog.New(slog.NewTextHandler(buf, nil)),
		})
		return r, buf
	}
	wantLines := func(t *testing.T, buf *bytes.Buffer, wants ...string) {
		t.Helper()
		out := buf.String()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("log missing %s:\n%s", want, out)
			}
		}
	}

	t.Run("finished", func(t *testing.T) {
		_, srv := startCaptureEngine(
			t,
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},"+
					"\"finish_reason\":\"stop\"}]}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
			},
		)
		run, buf := logged(srv.URL, 1500*time.Millisecond)
		collect(context.Background(), run, testJobStart())
		wantLines(t, buf,
			`msg="job started"`,
			`msg="job finished"`,
			`finish=stop`,
			`elapsed=1.5s`,
		)
	})

	t.Run("failed", func(t *testing.T) {
		_, srv := startCaptureEngine(
			t,
			func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusBadGateway)
			},
		)
		run, buf := logged(srv.URL, 2300*time.Millisecond)
		collect(context.Background(), run, testJobStart())
		wantLines(t, buf,
			`msg="job started"`,
			`msg="job failed"`,
			"code="+protocol.CodeEngineError,
			`err="engine returned 502 Bad Gateway"`,
			`elapsed=2.3s`,
		)
	})

	t.Run("cancelled", func(t *testing.T) {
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
		run, buf := logged(srv.URL, 900*time.Millisecond)
		collect(ctx, run, testJobStart())
		wantLines(t, buf,
			`msg="job started"`,
			`msg="job cancelled"`,
			`err="context canceled"`,
			`elapsed=900ms`,
		)
		out := buf.String()
		if strings.Contains(out, `msg="job finished"`) ||
			strings.Contains(out, `msg="job failed"`) {
			t.Errorf(
				"cancelled job logged a terminal outcome:\n%s", out,
			)
		}
	})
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

// TestRunStampsEngineKey pins #153's job-path wiring: a resolved
// answer rides as the engine request's Authorization header. A nil
// resolver or an empty answer sends no header — the optional key
// stays optional, and the header never rides empty.
func TestRunStampsEngineKey(t *testing.T) {
	cases := []struct {
		name string
		key  func(string) string
		want string
	}{
		{
			name: "a resolved answer stamps the header",
			key:  func(string) string { return "sk-job-key" },
			want: "Bearer sk-job-key",
		},
		{
			name: "a nil resolver sends no header",
			key:  nil,
			want: "",
		},
		{
			name: "an empty answer sends no header",
			key:  func(string) string { return "" },
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var gotAuth string
			_, srv := startCaptureEngine(t, func(
				w http.ResponseWriter, r *http.Request,
			) {
				mu.Lock()
				gotAuth = r.Header.Get("Authorization")
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: [DONE]\n\n")
			})
			r := jobs.New(jobs.Config{
				Resolve: fixedResolver(srv.URL),
				Key:     tc.key,
			})
			collect(context.Background(), r, testJobStart())
			mu.Lock()
			defer mu.Unlock()
			if gotAuth != tc.want {
				t.Errorf("Authorization = %q, want %q",
					gotAuth, tc.want)
			}
		})
	}
}

// TestJobRedirectIsRefused: an engine endpoint is a fixed process.
// A redirect means the url is wrong or a proxy fronts it, and
// following one would carry the member's credential to an endpoint
// nobody configured. The job fails with the honest reason.
func TestJobRedirectIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/login", http.StatusFound)
		},
	))
	defer srv.Close()
	r := jobs.New(jobs.Config{Resolve: fixedResolver(srv.URL)})
	events := collect(context.Background(), r, testJobStart())
	var found bool
	for _, m := range events {
		if ev, ok := m.(*protocol.StreamError); ok &&
			strings.Contains(ev.Message,
				"the engine answered a redirect") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no redirect refusal among the events: %+v", events)
	}
}
