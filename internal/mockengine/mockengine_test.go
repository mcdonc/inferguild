package mockengine_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/mockengine"
)

func startMock(
	t *testing.T,
	mutate func(*mockengine.Config),
) (*mockengine.Engine, *httptest.Server) {
	t.Helper()
	cfg := mockengine.Config{
		Models: []mockengine.Model{{ID: "mock-8b-q4", Parallel: 2}},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	e, err := mockengine.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e.Handler())
	t.Cleanup(srv.Close)
	return e, srv
}

func TestHealthToggle(t *testing.T) {
	e, srv := startMock(t, nil)
	for _, ok := range []bool{true, false, true} {
		e.SetHealthy(ok)
		resp, err := http.Get(srv.URL + "/health")
		if err != nil {
			t.Fatalf("GET /health: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if want := map[bool]int{true: 200, false: 503}[ok]; resp.StatusCode != want {
			t.Errorf(
				"SetHealthy(%v): status %d, want %d (body %s)",
				ok,
				resp.StatusCode,
				want,
				body,
			)
		}
	}
}

// TestSlotsAndModels pins the shape the supervisor counts and lists:
// the slot array is one entry per configured parallel slot, all
// free; the model list names the configured ids.
func TestSlotsAndModels(t *testing.T) {
	_, srv := startMock(t, func(c *mockengine.Config) {
		c.Models = []mockengine.Model{
			{ID: "m-a", Parallel: 2},
			{ID: "m-b", Parallel: 1},
		}
	})

	resp, err := http.Get(srv.URL + "/slots")
	if err != nil {
		t.Fatalf("GET /slots: %v", err)
	}
	var slots []struct {
		ID           int  `json:"id"`
		IsProcessing bool `json:"is_processing"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&slots); err != nil {
		t.Fatalf("decode slots: %v", err)
	}
	resp.Body.Close()
	if len(slots) != 3 {
		t.Fatalf("slots = %d, want 3 (2+1 parallel)", len(slots))
	}
	for i, s := range slots {
		if s.IsProcessing {
			t.Errorf("slot %d is_processing, want idle", i)
		}
	}

	resp, err = http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	resp.Body.Close()
	if len(list.Data) != 2 || list.Data[0].ID != "m-a" ||
		list.Data[1].ID != "m-b" {
		t.Errorf("models = %+v, want m-a and m-b", list.Data)
	}
}

func chat(t *testing.T, srv *httptest.Server, body string) (int, []byte) {
	t.Helper()
	resp, err := http.Post(
		srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestChatCompletionWhole(t *testing.T) {
	e, srv := startMock(t, nil)

	code, b := chat(
		t,
		srv,
		`{"model":"mock-8b-q4","messages":[{"role":"user","content":"bench"}],`+
			`"max_tokens":7}`,
	)
	if code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %s)", code, b)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
			PromptTokens     int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	if out.Usage.CompletionTokens != 7 {
		t.Errorf("completion_tokens = %d, want 7", out.Usage.CompletionTokens)
	}
	if out.Usage.PromptTokens < 1 {
		t.Errorf("prompt_tokens = %d, want at least 1", out.Usage.PromptTokens)
	}
	if got := strings.Count(out.Choices[0].Message.Content, "mock"); got != 7 {
		t.Errorf("content has %d tokens, want 7", got)
	}

	code, _ = chat(
		t,
		srv,
		`{"model":"nope","messages":[{"role":"user","content":"x"}]}`,
	)
	if code != http.StatusNotFound {
		t.Errorf("unknown model: status %d, want 404", code)
	}

	e.SetGenerating(false)
	code, _ = chat(
		t,
		srv,
		`{"model":"mock-8b-q4","messages":[{"role":"user","content":"x"}]}`,
	)
	if code != http.StatusInternalServerError {
		t.Errorf("generation disabled: status %d, want 500", code)
	}
	if code, _ := func() (int, []byte) {
		resp, err := http.Get(srv.URL + "/health")
		if err != nil {
			t.Fatalf("GET /health: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}(); code != http.StatusOK {
		t.Error(
			"generation failure must not break /health — that split is the point",
		)
	}
}

func TestChatCompletionStream(t *testing.T) {
	_, srv := startMock(t, nil)
	resp, err := http.Post(
		srv.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(
			`{"model":"mock-8b-q4","messages":[{"role":"user","content":"x"}],`+
				`"max_tokens":4,"stream":true}`,
		),
	)
	if err != nil {
		t.Fatalf("POST stream: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(
		ct,
		"text/event-stream",
	) {
		t.Fatalf("content-type %q, want text/event-stream", ct)
	}

	var events []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			events = append(events, strings.TrimPrefix(line, "data: "))
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan stream: %v", err)
	}
	if len(events) < 5 {
		t.Fatalf(
			"events = %d, want at least 5 (4 tokens + usage + DONE)",
			len(events),
		)
	}
	if events[len(events)-1] != "[DONE]" {
		t.Errorf("last event %q, want [DONE]", events[len(events)-1])
	}
	tokens := 0
	var finish string
	for _, ev := range events[:len(events)-2] {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(ev), &chunk); err != nil {
			t.Fatalf("decode chunk %q: %v", ev, err)
		}
		tokens++
		if len(chunk.Choices) == 1 && chunk.Choices[0].FinishReason != "" {
			finish = chunk.Choices[0].FinishReason
		}
	}
	if tokens != 4 {
		t.Errorf("delta chunks = %d, want 4", tokens)
	}
	if finish != "stop" {
		t.Errorf("finish_reason = %q, want stop", finish)
	}
	var usageChunk struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(
		[]byte(events[len(events)-2]),
		&usageChunk,
	); err != nil {
		t.Fatalf("decode usage chunk: %v", err)
	}
	if usageChunk.Usage.CompletionTokens != 4 {
		t.Errorf(
			"usage completion_tokens = %d, want 4",
			usageChunk.Usage.CompletionTokens,
		)
	}
}

func TestTokenDelayPacesGeneration(t *testing.T) {
	_, srv := startMock(t, func(c *mockengine.Config) {
		c.TokenDelay = 3 * time.Millisecond
	})
	start := time.Now()
	code, _ := chat(
		t,
		srv,
		`{"model":"mock-8b-q4","messages":[{"role":"user","content":"x"}],`+
			`"max_tokens":10}`,
	)
	if code != http.StatusOK {
		t.Fatalf("status %d, want 200", code)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Errorf("10 tokens at 3ms took %v — pacing not applied", elapsed)
	}
}

func TestNewRequiresModels(t *testing.T) {
	for name, cfg := range map[string]mockengine.Config{
		"no models": {},
		"empty id":  {Models: []mockengine.Model{{ID: "", Parallel: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := mockengine.New(cfg); err == nil {
				t.Error("want error, got nil")
			}
		})
	}
}

func TestBodyDecodeErrors(t *testing.T) {
	_, srv := startMock(t, nil)
	for _, body := range []string{"not json", `[1,2,3]`} {
		code, _ := chat(t, srv, body)
		if code != http.StatusBadRequest {
			t.Errorf("body %q: status %d, want 400", body, code)
		}
	}
}

// TestChatCompletionLogprobs pins the capture surface (#91): a
// request that asks for logprobs gets one entry per generated
// token — token text, logprob, and the requested alternatives — in
// a deterministic series, and a request that did not ask gets no
// logprobs at all.
func TestChatCompletionLogprobs(t *testing.T) {
	_, srv := startMock(t, nil)

	code, b := chat(
		t,
		srv,
		`{"model":"mock-8b-q4","messages":[{"role":"user","content":"profile"}],`+
			`"max_tokens":4,"logprobs":true,"top_logprobs":2}`,
	)
	if code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %s)", code, b)
	}
	var out struct {
		Choices []struct {
			Logprobs *struct {
				Content []struct {
					Token       string  `json:"token"`
					Logprob     float64 `json:"logprob"`
					TopLogprobs []struct {
						Token   string  `json:"token"`
						Logprob float64 `json:"logprob"`
					} `json:"top_logprobs"`
				} `json:"content"`
			} `json:"logprobs"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("decode completion: %v", err)
	}
	if len(out.Choices) != 1 || out.Choices[0].Logprobs == nil {
		t.Fatalf("no logprobs served: %s", b)
	}
	content := out.Choices[0].Logprobs.Content
	if len(content) != 4 {
		t.Fatalf("%d capture entries, want 4 (max_tokens)", len(content))
	}
	first := content[0]
	if first.Token != "tok0" || first.Logprob != -0.1 {
		t.Fatalf("first entry: %+v, want tok0 at -0.1", first)
	}
	if len(first.TopLogprobs) != 2 || first.TopLogprobs[0].Token != "alt0" ||
		first.TopLogprobs[0].Logprob != -0.6 {
		t.Fatalf("alternatives: %+v", first.TopLogprobs)
	}
	if content[3].Logprob != -0.4 {
		t.Fatalf(
			"fourth entry logprob = %v, want -0.4 (the series is fixed)",
			content[3].Logprob,
		)
	}

	code, b = chat(
		t,
		srv,
		`{"model":"mock-8b-q4","messages":[{"role":"user","content":"plain"}],`+
			`"max_tokens":2}`,
	)
	if code != http.StatusOK {
		t.Fatalf("status %d (body %s)", code, b)
	}
	if strings.Contains(string(b), `"logprobs"`) {
		t.Fatalf("an unasked completion served logprobs: %s", b)
	}
}

// deadRW is a ResponseWriter with no Flusher: the stream path must
// refuse it with the engine_error shape, not hang.
type deadRW struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func (w *deadRW) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *deadRW) Write(b []byte) (int, error) { return w.body.Write(b) }
func (w *deadRW) WriteHeader(code int)        { w.code = code }

func TestStreamingRefusesANonFlushingWriter(t *testing.T) {
	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "m", Parallel: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := &deadRW{}
	body := `{"model":"m","stream":true,"messages":[` +
		`{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(body))
	e.Handler().ServeHTTP(w, r)
	if w.code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", w.code)
	}
	if !strings.Contains(w.body.String(), "streaming unsupported") {
		t.Fatalf("body = %q", w.body.String())
	}
}

func TestEdgeKnobs(t *testing.T) {
	e, err := mockengine.New(mockengine.Config{
		Models: []mockengine.Model{{ID: "m", Parallel: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.SetVersion("")
	srv := httptest.NewServer(e.Handler())
	defer srv.Close()

	// A busy count above the slot total clamps: /slots reports
	// processing on every slot, never more.
	e.SetSlotsBusy(9)
	resp, err := http.Get(srv.URL + "/slots")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var slots []struct {
		ID           int  `json:"id"`
		IsProcessing bool `json:"is_processing"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&slots); err != nil {
		t.Fatal(err)
	}
	if len(slots) != 2 {
		t.Fatalf("slots = %d, want 2", len(slots))
	}
	for _, s := range slots {
		if !s.IsProcessing {
			t.Fatal("a clamped slot reports idle")
		}
	}

	// A prompt under four characters still counts one token: a
	// bare role with no content is the shortest legal shape.
	body := `{"model":"m","messages":[{"role":"a"}]}`
	resp2, err := http.Post(srv.URL+"/v1/chat/completions",
		"application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	r := resp2
	var completion struct {
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(r.Body).Decode(&completion); err != nil {
		t.Fatal(err)
	}
	if completion.Usage.PromptTokens != 1 {
		t.Fatalf("prompt tokens = %d, want 1",
			completion.Usage.PromptTokens)
	}
}
