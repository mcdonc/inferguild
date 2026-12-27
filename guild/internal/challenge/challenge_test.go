package challenge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
