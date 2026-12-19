// Benchmark half of the supervisor's health (DESIGN's "gates on a
// self-benchmark, not the nameplate"): a timed short generation per
// verified model, measuring the rate the advertisement carries. The
// shallow probe (engine.go) owns the other half.

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// benchTokens is the self-benchmark's size: DESIGN's "a 50-token
// measured run decides the node's throughput class".
const benchTokens = 50

// benchPrompt is what the benchmark asks for; the reply's content
// does not matter, only that the engine generates it.
const benchPrompt = "Say nothing but 'bench'."

// bench is the deep half of health: a timed short generation per
// model. One attempt at a time — the probe trigger and the interval
// tick can overlap, and the TryLock coalesces them instead of
// piling requests onto the member's GPU.
func (s *Supervisor) benchmark(ctx context.Context) {
	if s.pausedNow() {
		return // paused: no 50-token churn — the one-token probe is the gauge
	}
	if !s.benchMu.TryLock() {
		return
	}
	defer s.benchMu.Unlock()

	results := make(map[string]float64)
	var errs []string
	for _, ep := range s.endpoints {
		for _, m := range ep.models {
			// Refused models are not benchmarked (#43): a 50-token
			// generation on the member's GPU is real work, and the rate
			// of a model that may not serve measures nothing the
			// guildhall may route against.
			if _, _, _, ok := s.cfg.Verifier.Verified(m.ID); !ok {
				continue
			}
			rate, err := s.benchmarkModel(ctx, ep.baseURL, m)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", m.ID, err))
				continue
			}
			results[m.ID+"_tok_s"] = rate
		}
	}
	benchErr := strings.Join(errs, "; ")
	s.mu.Lock()
	if s.paused {
		// A pause landed while this benchmark's generations were in
		// flight: the result describes an engine the pause is
		// retiring, and writing it would both keep a bench in the
		// paused advertisement and let a post-resume node reach active
		// without re-proving itself (benchOK restored pre-empts the
		// re-benchmark trigger). Drop it — probe's
		// probesSuppressedLocked is the same fix for the health half.
		s.mu.Unlock()
		return
	}
	// A retry that lands the same verdict and the same rates as the
	// last attempt is not advertisement content — no poke for it, or
	// an all-failing benchmark would out-of-band-advertise at probe
	// cadence. A partially-succeeding retry (one model measured a
	// fresh rate) does poke: the rates moved. Bounded either way.
	changed := s.benchOK != (len(errs) == 0) || s.benchErr != benchErr ||
		!equalRates(s.bench, results)
	s.bench = results
	s.benchOK = len(errs) == 0
	s.benchErr = benchErr
	s.mu.Unlock()
	s.recompute(changed)
}

// benchmarkModel measures one model's generation rate: a
// non-streaming completion of benchTokens tokens, timed
// wall-clock. Non-streaming on purpose — the response arrives whole
// with an exact usage.completion_tokens, so the rate is a division,
// not an SSE chunk-counting approximation. The clock is time.Now,
// not an injectable one: a benchmark measures real time or it
// measures nothing. A /health-200 engine that cannot generate
// fails here — the deep check the shallow probe cannot make.
func (s *Supervisor) benchmarkModel(
	ctx context.Context,
	baseURL string,
	m ModelSpec,
) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.BenchTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]any{
		"model": m.ID,
		"messages": []map[string]string{
			{"role": "user", "content": benchPrompt},
		},
		"max_tokens": benchTokens,
		"stream":     false,
	})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	start := time.Now()
	resp, err := s.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("benchmark request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("benchmark status %s", resp.Status)
	}
	var out struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("benchmark response: %w", err)
	}
	elapsed := time.Since(start).Seconds()
	if out.Usage.CompletionTokens <= 0 {
		return 0, fmt.Errorf(
			"engine reported %d completion tokens",
			out.Usage.CompletionTokens,
		)
	}
	if elapsed <= 0 {
		return 0, errors.New("benchmark elapsed no time")
	}
	return float64(out.Usage.CompletionTokens) / elapsed, nil
}

// benchPassed reports whether a successful self-benchmark is
// currently valid.
func (s *Supervisor) benchPassed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.benchOK
}

// equalRates compares two benchmark rate maps for content equality.
func equalRates(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			return false
		}
	}
	return true
}
