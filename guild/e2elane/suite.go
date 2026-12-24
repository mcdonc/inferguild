package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The pinned prompt set and sampling constants. Every number here is
// a lane constant on purpose: the golden files only make sense
// against the exact requests that produced them, and a request edit
// must be a golden re-pin, never a silent drift.
const (
	// systemPrompt and userPrompt are the template golden's messages;
	// userPromptAlone drives the completion golden.
	systemPrompt  = "You are a storyteller."
	userPrompt    = "Say OK."
	storyPrompt   = "Once upon a time"
	pinnedSeed    = 42
	pinnedTokens  = 16
	pinnedModelID = "stories260K"

	// The reasoning check forces the emission with a grammar: the
	// output text is the literal, so the extraction behavior — not
	// the model's verbal habits — is what varies. The expectations
	// below are mechanical slices of the literal (everything between
	// the tags, everything after them), verified exact against the
	// pinned build.
	reasoningGrammar    = `root ::= "<think> slot two busy </think> The end."`
	reasoningWant       = " slot two busy "
	reasoningContentGap = " The end."

	// prefillFloor is the pathological-regression floor for the smoke
	// model's prefill on a runner-class CPU (measured in the
	// thousands of tokens per second; 50 catches a build that
	// suddenly cannot prefill at all). The measured value itself is
	// recorded to the lane report, not asserted.
	prefillFloor = 50

	// thinkTemplate declares the markers the deepseek reasoning
	// format extracts: template-source detection keys on the
	// reasoning_content reference, and the rendered prompt leaves
	// the assistant turn open for the forced emission.
	thinkTemplate = "{%- for message in messages -%}" +
		"{%- if message.reasoning_content -%}" +
		"{{- '<|im_start|>' + message['role'] + '\\n<think>\\n' + " +
		"message['reasoning_content'] + '\\n</think>\\n' + " +
		"message['content'] + '<|im_end|>\\n' -}}" +
		"{%- else -%}" +
		"{{- '<|im_start|>' + message['role'] + '\\n' + " +
		"message['content'] + '<|im_end|>\\n' -}}" +
		"{%- endif -%}" +
		"{%- endfor -%}" +
		"{%- if add_generation_prompt -%}" +
		"{{- '<|im_start|>assistant\\n' -}}" +
		"{%- endif -%}"

	laneTimeout = 60 * time.Second
)

// goldens holds the lane's model-dependent expected outputs. They are
// loaded up front — a missing golden is a lane misconfiguration, not
// a check result.
type goldens struct {
	dir        string
	write      bool
	template   []byte // checkTemplate's expected rendered prompt
	completion []byte // checkCompletion's expected content, stream and not
	loaded     []string
}

func loadGoldens(dir string, write bool) (*goldens, error) {
	g := &goldens{dir: dir, write: write}
	names := []string{"template.txt", "completion.txt"}
	for _, n := range names {
		p := filepath.Join(dir, n)
		b, err := os.ReadFile(p)
		if err != nil {
			if write {
				b = nil
			} else {
				return nil, fmt.Errorf(
					"golden %s missing (re-pin with --write-golden after a deliberate "+
						"engine move): %w",
					p,
					err,
				)
			}
		}
		switch n {
		case "template.txt":
			g.template = b
		case "completion.txt":
			g.completion = b
		}
		if write {
			g.loaded = append(g.loaded, n)
		}
	}
	return g, nil
}

// put writes the golden files in --write-golden mode.
func (g *goldens) put(log *slog.Logger) error {
	if !g.write {
		return nil
	}
	if err := os.MkdirAll(g.dir, 0o755); err != nil {
		return err
	}
	pairs := []struct {
		name string
		b    []byte
	}{{"template.txt", g.template}, {"completion.txt", g.completion}}
	for _, p := range pairs {
		path := filepath.Join(g.dir, p.name)
		if err := os.WriteFile(path, p.b, 0o644); err != nil {
			return err
		}
		log.Info(
			"engine-lane: golden written",
			"path",
			path,
			"bytes",
			len(p.b),
		)
	}
	return nil
}

// err fails the lane when --write-golden left a golden unwritten: a
// re-pin run must produce every golden, or it pinned nothing.
func (g *goldens) err() error {
	if !g.write {
		return nil
	}
	for _, n := range []string{"template.txt", "completion.txt"} {
		p := filepath.Join(g.dir, n)
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("golden %s was not written: %w", p, err)
		}
	}
	return nil
}

// checkTemplate compares golden/template.txt with /apply-template's
// render of the pinned messages — the pinned GGUF's own chat
// template, byte for byte.
func checkTemplate(ctx context.Context, base string, gold *goldens) error {
	var out struct {
		Prompt string `json:"prompt"`
	}
	body := fmt.Sprintf(
		`{"messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`,
		systemPrompt,
		userPrompt,
	)
	if err := postJSON(ctx, base+"/apply-template", body, &out); err != nil {
		return err
	}
	if gold.write {
		gold.template = []byte(out.Prompt)
		return nil
	}
	if out.Prompt != string(gold.template) {
		return fmt.Errorf(
			"rendered prompt drifted from the golden:\n got: %q\nwant: %q",
			out.Prompt,
			string(gold.template),
		)
	}
	return nil
}

// checkCompletion pins a greedy generation: pinned prompt, pinned
// seed and temperature and max_tokens, pinned threads — the content
// must be the golden, byte for byte.
func checkCompletion(ctx context.Context, base string, gold *goldens) error {
	resp, err := chat(ctx, base, completionBody(false))
	if err != nil {
		return err
	}
	if len(resp.Choices) != 1 {
		return fmt.Errorf("choices = %d, want 1", len(resp.Choices))
	}
	content := resp.Choices[0].Message.Content
	if resp.Usage.PromptTokens <= 0 ||
		resp.Usage.CompletionTokens != pinnedTokens {
		return fmt.Errorf(
			"usage = %+v, want prompt > 0 and completion == %d",
			resp.Usage,
			pinnedTokens,
		)
	}
	if resp.Timings == nil {
		return errors.New("no timings block in the completion response")
	}
	if gold.write {
		gold.completion = []byte(content)
		return nil
	}
	if content != string(gold.completion) {
		return fmt.Errorf(
			"completion drifted from the golden:\n got: %q\nwant: %q",
			content,
			string(gold.completion),
		)
	}
	return nil
}

// checkCompletionStream pins the same generation over the SSE path:
// the deltas must concatenate to the golden text — the path job
// serving relays.
func checkCompletionStream(
	ctx context.Context,
	base string,
	gold *goldens,
) error {
	text, err := streamText(ctx, base, completionBody(true))
	if err != nil {
		return err
	}
	if gold.write {
		// The stream and non-stream bodies are the same tokens; the
		// non-stream check already pinned the golden.
		return nil
	}
	if text != string(gold.completion) {
		return fmt.Errorf(
			"streamed completion drifted from the golden:\n got: %q\nwant: %q",
			text,
			string(gold.completion),
		)
	}
	return nil
}

// checkSlots asserts the engine's own slot reporting: one slot per
// configured parallel session, ids 0..n-1, and a context each — the
// admission signal §3 names, sane on the pinned build.
func checkSlots(ctx context.Context, base string, parallel int) error {
	var slots []struct {
		ID           int  `json:"id"`
		NCtx         int  `json:"n_ctx"`
		IsProcessing bool `json:"is_processing"`
	}
	if err := getJSON(ctx, base+"/slots", &slots); err != nil {
		return err
	}
	if len(slots) != parallel {
		return fmt.Errorf("/slots = %d entries, want %d", len(slots), parallel)
	}
	for i, s := range slots {
		if s.ID != i {
			return fmt.Errorf("slot %d has id %d", i, s.ID)
		}
		if s.NCtx <= 0 {
			return fmt.Errorf(
				"slot %d carries no context (n_ctx = %d)",
				i,
				s.NCtx,
			)
		}
	}
	return nil
}

// checkHealth is the shallow probe's shape: /health answers ok.
func checkHealth(ctx context.Context, base string) error {
	var h struct {
		Status string `json:"status"`
	}
	if err := getJSON(ctx, base+"/health", &h); err != nil {
		return err
	}
	if h.Status != "ok" {
		return fmt.Errorf("/health status = %q, want ok", h.Status)
	}
	return nil
}

// checkPrefill records the pinned model's prefill: a fresh prompt
// (the suffix defeats the server's KV cache) must prefill at a sane
// rate, and the measured timings go to the lane report — the
// recorded number is the artifact, the floor the only assertion.
func checkPrefill(ctx context.Context, base string) (*engineTimings, error) {
	body := fmt.Sprintf(
		`{"model":%q,"messages":[{"role":"user","content":"Once upon a time, in `+
			`a land far away, there lived a prefill probe %d."}],"max_tokens":%d,`+
			`"temperature":0,"seed":%d,"stream":false}`,
		pinnedModelID,
		time.Now().UnixNano(),
		pinnedTokens,
		pinnedSeed,
	)
	resp, err := chat(ctx, base, body)
	if err != nil {
		return nil, err
	}
	t := resp.Timings
	if t == nil {
		return nil, errors.New("no timings block in the prefill response")
	}
	if t.PromptN <= 0 || t.PromptMS <= 0 {
		return nil, fmt.Errorf(
			"prefill timings = %+v, want prompt_n and prompt_ms > 0",
			t,
		)
	}
	if t.PromptPerSecond < prefillFloor {
		return nil, fmt.Errorf(
			"prefill %.1f tok/s is under the %d tok/s floor (timings: %+v)",
			t.PromptPerSecond,
			prefillFloor,
			t,
		)
	}
	return &engineTimings{
		PromptN:            t.PromptN,
		PromptMS:           t.PromptMS,
		PromptPerSecond:    t.PromptPerSecond,
		PredictedN:         t.PredictedN,
		PredictedPerSecond: t.PredictedPerSecond,
	}, nil
}

// checkReasoning pins marker extraction: the grammar-forced emission
// must come back split — the inside of the tags as reasoning_content,
// everything after them as content — exactly, both halves.
func checkReasoning(ctx context.Context, base string) error {
	resp, err := chat(ctx, base, reasoningBody(false))
	if err != nil {
		return err
	}
	if len(resp.Choices) != 1 {
		return fmt.Errorf("choices = %d, want 1", len(resp.Choices))
	}
	m := resp.Choices[0].Message
	if m.ReasoningContent != reasoningWant || m.Content != reasoningContentGap {
		return fmt.Errorf(
			"reasoning split drifted:\n reasoning: %q (want %q)\n content: %q (want %q)",
			m.ReasoningContent,
			reasoningWant,
			m.Content,
			reasoningContentGap,
		)
	}
	return nil
}

// checkReasoningStream pins the same split over the SSE path — the
// path job serving relays: reasoning deltas and content deltas must
// each concatenate to their exact half.
func checkReasoningStream(ctx context.Context, base string) error {
	text, reasoning, err := streamReasoning(ctx, base, reasoningBody(true))
	if err != nil {
		return err
	}
	if reasoning != reasoningWant || text != reasoningContentGap {
		return fmt.Errorf(
			"streamed reasoning split drifted:\n reasoning: %q (want %q)\n content: "+
				"%q (want %q)",
			reasoning,
			reasoningWant,
			text,
			reasoningContentGap,
		)
	}
	return nil
}

// completionBody is the golden generation's request — identical
// bodies for the stream and non-stream pins.
func completionBody(stream bool) string {
	return fmt.Sprintf(
		`{"model":%q,"messages":[{"role":"user","content":%q}],"max_tokens":%d,`+
			`"temperature":0,"seed":%d,"stream":%t}`,
		pinnedModelID,
		storyPrompt,
		pinnedTokens,
		pinnedSeed,
		stream,
	)
}

// reasoningBody is the grammar-forced request.
func reasoningBody(stream bool) string {
	return fmt.Sprintf(
		`{"model":%q,"messages":[{"role":"user","content":%q}],"max_tokens":%d,`+
			`"temperature":0,"seed":%d,"grammar":%q,"stream":%t}`,
		pinnedModelID,
		userPrompt,
		pinnedTokens*4,
		pinnedSeed,
		reasoningGrammar,
		stream,
	)
}

// engineTimings is the recorded prefill artifact's shape.
type engineTimings struct {
	PromptN            int64   `json:"prompt_n"`
	PromptMS           float64 `json:"prompt_ms"`
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedN         int64   `json:"predicted_n"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
}

// chatResponse is the slice of the OpenAI response the checks read.
type chatResponse struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
	Timings *struct {
		PromptN            int64   `json:"prompt_n"`
		PromptMS           float64 `json:"prompt_ms"`
		PromptPerSecond    float64 `json:"prompt_per_second"`
		PredictedN         int64   `json:"predicted_n"`
		PredictedMS        float64 `json:"predicted_ms"`
		PredictedPerSecond float64 `json:"predicted_per_second"`
	} `json:"timings"`
}

// chat POSTs one completion body and decodes the response.
func chat(ctx context.Context, base, body string) (*chatResponse, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		base+"/v1/chat/completions",
		strings.NewReader(body),
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: laneTimeout}
	httpResp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		return nil, fmt.Errorf(
			"chat: status %d: %s",
			httpResp.StatusCode,
			string(b),
		)
	}
	var out chatResponse
	if err := json.NewDecoder(httpResp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode chat response: %w", err)
	}
	return &out, nil
}

// streamText drains one SSE stream into its concatenated content.
func streamText(ctx context.Context, base, body string) (string, error) {
	text, _, err := stream(ctx, base, body)
	return text, err
}

// streamReasoning drains one SSE stream into its concatenated
// reasoning and content halves.
func streamReasoning(
	ctx context.Context,
	base, body string,
) (string, string, error) {
	return stream(ctx, base, body)
}

// stream drains an SSE chat completion: content and reasoning deltas
// concatenated, the [DONE] sentinel required.
func stream(ctx context.Context, base, body string) (string, string, error) {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		base+"/v1/chat/completions",
		strings.NewReader(body),
	)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: laneTimeout}
	httpResp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		return "", "", fmt.Errorf(
			"stream: status %d: %s",
			httpResp.StatusCode,
			string(b),
		)
	}
	var text, reasoning strings.Builder
	sc := bufio.NewScanner(httpResp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	sawDone := false
	for sc.Scan() {
		line := sc.Text()
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if payload == "[DONE]" {
			sawDone = true
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return "", "", fmt.Errorf("decode chunk: %w", err)
		}
		for _, c := range chunk.Choices {
			text.WriteString(c.Delta.Content)
			reasoning.WriteString(c.Delta.ReasoningContent)
		}
	}
	if err := sc.Err(); err != nil {
		return "", "", err
	}
	if !sawDone {
		return "", "", errors.New("stream ended without [DONE]")
	}
	return text.String(), reasoning.String(), nil
}

// getJSON is a GET with a decode.
func getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: laneTimeout}
	httpResp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		return fmt.Errorf(
			"GET %s: status %d: %s",
			url,
			httpResp.StatusCode,
			string(b),
		)
	}
	if err := json.NewDecoder(httpResp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", url, err)
	}
	return nil
}

// postJSON is a POST with a decode.
func postJSON(ctx context.Context, url, body string, out any) error {
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		url,
		bytes.NewReader([]byte(body)),
	)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: laneTimeout}
	httpResp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(httpResp.Body, 512))
		return fmt.Errorf(
			"POST %s: status %d: %s",
			url,
			httpResp.StatusCode,
			string(b),
		)
	}
	if err := json.NewDecoder(httpResp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", url, err)
	}
	return nil
}
