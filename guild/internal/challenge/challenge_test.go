package challenge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/challenge"
	"github.com/mcdonc/inferguild/internal/mockengine"
	"github.com/mcdonc/inferguild/protocol"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func zero() *float64 {
	z := 0.0
	return &z
}

func profileProbe(id string) protocol.ChallengeProbe {
	return protocol.ChallengeProbe{
		ID:   id,
		Kind: protocol.ChallengeLogprob,
		Messages: []protocol.ChatMessage{
			{Role: "user", Content: json.RawMessage(`"repeat: alpha beta"`)},
		},
		MaxTokens:   8,
		Temperature: zero(),
		TopLogprobs: 2,
	}
}

func canaryProbe(id string) protocol.ChallengeProbe {
	return protocol.ChallengeProbe{
		ID:   id,
		Kind: protocol.ChallengeCanary,
		Messages: []protocol.ChatMessage{
			{Role: "user", Content: json.RawMessage(`"say gamma"`)},
		},
		MaxTokens: 4,
	}
}

func dispatch(
	model string,
	probes ...protocol.ChallengeProbe,
) *protocol.ChallengeDispatch {
	return &protocol.ChallengeDispatch{
		Challenge: "ch_test",
		Model:     model,
		Signature: "ed25519:stub",
		Probes:    probes,
	}
}

func passAll(*protocol.ChallengeDispatch) error { return nil }

type harness struct {
	r        *challenge.Runner
	engine   *mockengine.Engine
	srv      *httptest.Server
	requests chan string
	authMu   sync.Mutex
	auth     string // the last probe's Authorization header (#153)
}

func startHarness(t *testing.T, mut func(cfg *challenge.Config)) *harness {
	t.Helper()
	eng, err := mockengine.New(
		mockengine.Config{
			Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
		},
	)
	if err != nil {
		t.Fatalf("mockengine: %v", err)
	}
	h := &harness{
		engine:   eng,
		requests: make(chan string, 32),
	}
	engineSrv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/chat/completions" {
				h.authMu.Lock()
				h.auth = r.Header.Get("Authorization")
				h.authMu.Unlock()
				b, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(
					bytes.NewReader(b),
				)
				select {
				case h.requests <- string(b):
				default:
				}
			}
			eng.Handler().ServeHTTP(w, r)
		}),
	)
	t.Cleanup(engineSrv.Close)

	cfg := challenge.Config{
		Resolve: func(model string) (string, bool) {
			if model == "mock-8b-q4" {
				return engineSrv.URL, true
			}
			return "", false
		},
		Verify: passAll,
		Log:    discard(),
	}
	if mut != nil {
		mut(&cfg)
	}
	h.r = challenge.New(cfg)
	h.srv = engineSrv
	return h
}

func run(
	t *testing.T,
	h *harness,
	d *protocol.ChallengeDispatch,
) *protocol.ChallengeResult {
	t.Helper()
	emit := make(chan protocol.Message, 1)
	go h.r.Run(context.Background(), d, func(m protocol.Message) { emit <- m })
	select {
	case m := <-emit:
		res, ok := m.(*protocol.ChallengeResult)
		if !ok {
			t.Fatalf("emitted %T, want *protocol.ChallengeResult", m)
		}
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("runner emitted nothing within 2s")
		return nil
	}
}

func runSilent(t *testing.T, h *harness, d *protocol.ChallengeDispatch) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		h.r.Run(
			context.Background(),
			d,
			func(protocol.Message) { t.Error("refused set emitted a result") },
		)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not return within 2s")
	}

	// The refusal paths log and return; the engine must have seen
	// no probe (the channel still holds nothing but the harness's
	// buffer — drain to be sure nothing raced in).
	for {
		select {
		case req := <-h.requests:
			t.Fatalf("refused set reached the engine: %s", req)
		default:
			return
		}
	}
}

func TestLogprobCapture(t *testing.T) {
	h := startHarness(t, nil)
	res := run(t, h, dispatch("mock-8b-q4", profileProbe("p1")))

	if res.Challenge != "ch_test" || res.Model != "mock-8b-q4" {
		t.Fatalf("result identity: %+v", res)
	}
	if len(res.Probes) != 1 || res.Probes[0].Probe != "p1" {
		t.Fatalf("probe results: %+v", res.Probes)
	}
	pr := res.Probes[0]
	if pr.Error != "" {
		t.Fatalf("probe failed: %s", pr.Error)
	}
	if len(pr.Logprobs) != 8 {
		t.Fatalf(
			"captured %d tokens, want 8 (the probe's max_tokens)",
			len(pr.Logprobs),
		)
	}
	tok := pr.Logprobs[0]
	if tok.Token != "tok0" || tok.Logprob != -0.1 {
		t.Fatalf("first entry: %+v", tok)
	}
	if len(tok.Top) != 2 {
		t.Fatalf("captured %d alternatives, want the probe's 2", len(tok.Top))
	}
	if tok.Top[0].Token != "alt0" || tok.Top[0].Logprob != -0.6 {
		t.Fatalf("first alternative: %+v", tok.Top[0])
	}
	if pr.FinishReason != "stop" {
		t.Fatalf("finish reason %q", pr.FinishReason)
	}
	if pr.Text != "" {
		t.Fatalf("a logprob capture leaked the completion text: %q", pr.Text)
	}

	select {
	case req := <-h.requests:
		var body map[string]any
		if err := json.Unmarshal([]byte(req), &body); err != nil {
			t.Fatalf("engine request is not JSON: %v", err)
		}
		if body["model"] != "mock-8b-q4" {
			t.Fatalf("engine request model: %v", body["model"])
		}
		if body["stream"] != false {
			t.Fatalf(
				"engine request stream: %v — a capture is one whole body",
				body["stream"],
			)
		}
		if body["logprobs"] != true || body["top_logprobs"] != float64(2) {
			t.Fatalf(
				"engine request logprobs ask: %v / %v",
				body["logprobs"],
				body["top_logprobs"],
			)
		}
		if body["temperature"] != float64(0) {
			t.Fatalf("engine request temperature: %v", body["temperature"])
		}
	default:
		t.Fatal("the engine saw no probe request")
	}
}

func TestCanaryCapture(t *testing.T) {
	h := startHarness(t, nil)
	res := run(t, h, dispatch("mock-8b-q4", canaryProbe("c1")))
	pr := res.Probes[0]
	if pr.Error != "" {
		t.Fatalf("probe failed: %s", pr.Error)
	}
	if pr.Text == "" {
		t.Fatal("canary captured no text")
	}
	if len(pr.Logprobs) != 0 {
		t.Fatalf("canary captured logprobs: %+v", pr.Logprobs)
	}
	select {
	case req := <-h.requests:
		if strings.Contains(req, "logprobs") {
			t.Fatalf("canary asked the engine for logprobs: %s", req)
		}
	default:
		t.Fatal("the engine saw no probe request")
	}
}

func TestMixedSetPreservesOrder(t *testing.T) {
	h := startHarness(t, nil)
	res := run(
		t,
		h,
		dispatch(
			"mock-8b-q4",
			profileProbe("p1"),
			canaryProbe("c1"),
			profileProbe("p2"),
		),
	)
	if len(res.Probes) != 3 {
		t.Fatalf("%d probe results, want 3", len(res.Probes))
	}
	wantIDs := []string{"p1", "c1", "p2"}
	for i, id := range wantIDs {
		if res.Probes[i].Probe != id {
			t.Fatalf(
				"result %d is probe %q, want %q",
				i,
				res.Probes[i].Probe,
				id,
			)
		}
	}
}

func TestRefusesBadSignature(t *testing.T) {
	h := startHarness(t, func(cfg *challenge.Config) {
		cfg.Verify = func(d *protocol.ChallengeDispatch) error {
			if d.Signature != "ed25519:good" {
				return errBadSig
			}
			return nil
		}
	})
	runSilent(t, h, dispatch("mock-8b-q4", profileProbe("p1")))
}

var errBadSig = errStub{"signature does not verify"}

type errStub struct{ s string }

func (e errStub) Error() string { return e.s }

func TestRefusesBadShape(t *testing.T) {
	h := startHarness(t, nil)

	tooMany := dispatch("mock-8b-q4")
	for i := 0; i <= protocol.MaxChallengeProbes; i++ {
		tooMany.Probes = append(tooMany.Probes, canaryProbe("x"))
	}
	runSilent(t, h, tooMany)

	badKind := dispatch("mock-8b-q4", profileProbe("p1"))
	badKind.Probes[0].Kind = "attention"
	runSilent(t, h, badKind)
}

func TestRefusesUnknownModel(t *testing.T) {
	h := startHarness(t, nil)
	runSilent(t, h, dispatch("gone-model", canaryProbe("c1")))
}

func TestProbeFailureIsRecorded(t *testing.T) {
	h := startHarness(t, nil)

	first := make(chan struct{}, 1)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			select {
			case first <- struct{}{}:
			default:
				h.engine.SetGenerating(false)
			}
		}
		h.engine.Handler().ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	defer srv.Close()
	h.r = challenge.New(challenge.Config{
		Resolve: func(string) (string, bool) { return srv.URL, true },
		Verify:  passAll,
		Log:     discard(),
	})

	res := run(
		t,
		h,
		dispatch("mock-8b-q4", canaryProbe("c1"), canaryProbe("c2")),
	)
	if res.Probes[0].Error != "" || res.Probes[0].Text == "" {
		t.Fatalf("first probe should have answered: %+v", res.Probes[0])
	}
	if res.Probes[1].Error == "" {
		t.Fatalf("second probe should have failed honestly: %+v", res.Probes[1])
	}
	if !strings.Contains(res.Probes[1].Error, "engine") {
		t.Fatalf("failure names the engine: %q", res.Probes[1].Error)
	}
}

func TestRunAbandonsOnContext(t *testing.T) {
	h := startHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	emitted := false
	h.r.Run(
		ctx,
		dispatch("mock-8b-q4", canaryProbe("c1")),
		func(protocol.Message) { emitted = true },
	)
	if emitted {
		t.Fatal("a cancelled run emitted a result")
	}
}

func TestRefusesWithoutVerifier(t *testing.T) {
	h := startHarness(t, func(cfg *challenge.Config) {
		cfg.Verify = nil
	})
	runSilent(t, h, dispatch("mock-8b-q4", canaryProbe("c1")))
}

func TestOversizedCaptureFailsItsProbe(t *testing.T) {
	h := startHarness(t, nil)

	giant := make([]byte, 512*1024)
	for i := range giant {
		giant[i] = byte('a' + i%26)
	}
	giantServed := false
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		if r.URL.Path == "/v1/chat/completions" && !giantServed {
			giantServed = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-giant", "object": "chat.completion",
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": string(giant),
					},
					"finish_reason": "stop",
				}},
				"usage": map[string]int{
					"prompt_tokens":     5,
					"completion_tokens": 1,
				},
			})
			return
		}
		h.engine.Handler().ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	defer srv.Close()
	h.r = challenge.New(challenge.Config{
		Resolve: func(string) (string, bool) { return srv.URL, true },
		Verify:  passAll,
		Log:     discard(),
	})

	res := run(
		t,
		h,
		dispatch("mock-8b-q4", canaryProbe("c_giant"), canaryProbe("c_small")),
	)
	if res.Probes[0].Error == "" {
		t.Fatalf("the giant capture should fail its probe: %+v", res.Probes[0])
	}
	if !strings.Contains(res.Probes[0].Error, "budget") {
		t.Fatalf("the failure names the budget: %q", res.Probes[0].Error)
	}
	if res.Probes[1].Error != "" || res.Probes[1].Text == "" {
		t.Fatalf("the small probe still answers: %+v", res.Probes[1])
	}
	frame, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if len(frame) >= protocol.MaxFrameBytes {
		t.Fatalf(
			"the result frame is %d bytes; the budget must keep it under the hub's %d",
			len(frame),
			protocol.MaxFrameBytes,
		)
	}
}

// TestOversizedErrorMessageFailsItsProbe pins the budget's error
// path (review #97, delta round): an engine that answers 200 with a
// body-sized error object rides the same check — the probe fails
// with the budget line, never a megabyte of engine's words. The
// filler sits under the response read cap but over the per-probe
// budget: past the read cap the body truncates to a decode error
// and the budget would never run — the vacuous shape the round-3
// review caught.
func TestOversizedErrorMessageFailsItsProbe(t *testing.T) {
	h := startHarness(t, nil)

	big := strings.Repeat(
		"engine error filler — ",
		3200,
	)
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"message": big, "type": "engine_error"},
		})
	})
	srv := httptest.NewServer(wrapped)
	defer srv.Close()
	h.r = challenge.New(challenge.Config{
		Resolve: func(string) (string, bool) { return srv.URL, true },
		Verify:  passAll,
		Log:     discard(),
	})

	res := run(t, h, dispatch("mock-8b-q4", profileProbe("p_err")))
	if res.Probes[0].Error == "" {
		t.Fatal("the oversized error outcome should fail its probe")
	}
	if !strings.HasPrefix(res.Probes[0].Error, "probe outcome is ") {
		t.Fatalf(
			"the failure must be the budget line, got %q",
			res.Probes[0].Error,
		)
	}
	if len(res.Probes[0].Error) > 200 {
		t.Fatalf(
			"the failure line is not short: %d bytes",
			len(res.Probes[0].Error),
		)
	}
	frame, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if len(frame) >= protocol.MaxFrameBytes {
		t.Fatalf(
			"the result frame is %d bytes; the budget must keep it under the hub's %d",
			len(frame),
			protocol.MaxFrameBytes,
		)
	}
}

// TestRunnerFaults pins the run's own refusals: a probe the encoder
// refuses, a base URL the request builder refuses, an engine that
// is unreachable, one that answers garbage, one that hangs while
// the context dies, and a resolver that answers nothing.
func TestRunnerFaults(t *testing.T) {
	nan := math.NaN()
	nanProbe := profileProbe("p_nan")
	nanProbe.Temperature = &nan

	// A NaN temperature refuses the encoder.
	h := startHarness(t, nil)
	res := run(t, h, dispatch("mock-8b-q4", nanProbe))
	if res == nil || !strings.Contains(joinErrors(res), "build engine request") {
		t.Fatalf("NaN probe result = %+v", res)
	}

	// A base URL that does not parse refuses the request builder.
	h = startHarness(t, func(c *challenge.Config) {
		c.Resolve = func(string) (string, bool) { return "://bad", true }
	})
	res = run(t, h, dispatch("mock-8b-q4", profileProbe("p1")))
	if res == nil || !strings.Contains(joinErrors(res), "build engine request") {
		t.Fatalf("bad URL result = %+v", res)
	}

	// A dead engine is unreachable.
	h = startHarness(t, func(c *challenge.Config) {
		dead := httptest.NewServer(http.NotFoundHandler())
		dead.Close()
		c.Resolve = func(string) (string, bool) { return dead.URL, true }
	})
	res = run(t, h, dispatch("mock-8b-q4", profileProbe("p1")))
	if res == nil || !strings.Contains(joinErrors(res), "engine unreachable") {
		t.Fatalf("dead engine result = %+v", res)
	}

	// An engine that answers garbage fails the read.
	garbage := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not json"))
		},
	))
	t.Cleanup(garbage.Close)
	h = startHarness(t, func(c *challenge.Config) {
		c.Resolve = func(string) (string, bool) { return garbage.URL, true }
	})
	res = run(t, h, dispatch("mock-8b-q4", profileProbe("p1")))
	if res == nil || !strings.Contains(joinErrors(res), "read engine response") {
		t.Fatalf("garbage engine result = %+v", res)
	}

	// A hanging engine under a dying context abandons the set.
	// The handler releases on the test's own signal too: a leaked
	// handler would hold the server's Close forever.
	release := make(chan struct{})
	hang := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		},
	))
	t.Cleanup(hang.Close)

	// A truncated body under a dying context abandons the set too:
	// the read fails mid-decode. Both handlers release on the same
	// signal, closed before either server's Close waits (LIFO).
	truncate := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"choices":[`))
			<-release
		},
	))
	t.Cleanup(truncate.Close)
	t.Cleanup(func() { close(release) })
	h = startHarness(t, func(c *challenge.Config) {
		c.Resolve = func(string) (string, bool) { return hang.URL, true }
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.r.Run(ctx, dispatch("mock-8b-q4", profileProbe("p1")),
			func(protocol.Message) {})
	}()
	// Let Run reach the request before the cancel lands.
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the canceled run did not end")
	}

	h = startHarness(t, func(c *challenge.Config) {
		c.Resolve = func(string) (string, bool) {
			return truncate.URL, true
		}
	})
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		h.r.Run(ctx2, dispatch("mock-8b-q4", profileProbe("p1")),
			func(protocol.Message) {})
	}()
	// Let Run reach the request before the cancel lands.
	time.Sleep(50 * time.Millisecond)
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("the canceled truncated run did not end")
	}
}

// TestNewFillsDefaults pins the zero-field completion.
func TestNewFillsDefaults(t *testing.T) {
	r := challenge.New(challenge.Config{
		Resolve: func(string) (string, bool) { return "", false },
	})
	if r == nil {
		t.Fatal("New returned nil")
	}
}

func joinErrors(res *protocol.ChallengeResult) string {
	var b strings.Builder
	for _, p := range res.Probes {
		if p.Error != "" {
			b.WriteString(p.Error)
			b.WriteString("; ")
		}
	}
	return b.String()
}

// TestChallengeProbeCarriesTheEngineKey pins #153's challenge-path
// wiring: a resolved key rides as the probe request's Authorization
// header. A nil resolver sends no header — the optional key stays
// optional.
func TestChallengeProbeCarriesTheEngineKey(t *testing.T) {
	cases := []struct {
		name string
		key  func(string) string
		want string
	}{
		{
			name: "a resolved key stamps the probe",
			key:  func(string) string { return "sk-challenge" },
			want: "Bearer sk-challenge",
		},
		{
			name: "a nil resolver sends no header",
			key:  nil,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startHarness(t, func(cfg *challenge.Config) {
				cfg.Key = tc.key
			})
			run(t, h, dispatch("mock-8b-q4", canaryProbe("c1")))
			h.authMu.Lock()
			got := h.auth
			h.authMu.Unlock()
			if got != tc.want {
				t.Errorf("Authorization = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestChallengeRedirectIsRefused: an engine endpoint is a fixed
// process. Following a redirect would carry the member's credential
// to an endpoint nobody configured, so the probe fails with the
// honest reason instead.
func TestChallengeRedirectIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/login", http.StatusFound)
		},
	))
	defer srv.Close()
	h := startHarness(t, func(cfg *challenge.Config) {
		cfg.Resolve = func(string) (string, bool) {
			return srv.URL, true
		}
	})
	res := run(t, h, dispatch("mock-8b-q4", canaryProbe("c1")))
	if len(res.Probes) != 1 {
		t.Fatalf("probes = %d, want 1", len(res.Probes))
	}
	if !strings.Contains(res.Probes[0].Error,
		"the engine answered a redirect") {
		t.Fatalf("probe error = %q, want the redirect refusal",
			res.Probes[0].Error)
	}
}
