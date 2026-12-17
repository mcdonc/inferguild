package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// The contention probe (issue #22): the portable detector of the
// member's own load. While the node serves, one single-token
// generation every ProbeInterval measures the time-to-first-token
// through the engine itself — no vendor API, which is why it works
// on every card (the portability claim is structural: the mock
// engine is the test, and it is an engine, not a driver). A
// collapse against the learned baseline is foreign load: the probe
// reports it (OnContention), the pause authority pauses, and this
// supervisor's Pause parks the children — VRAM freed. When probes
// recover (OnRecovery), the auto pause ends.
//
// Placement ("off the serving slots"): the probe targets an
// endpoint only when its last /slots answer showed a free slot, and
// asks for one token — never a slot the guild's jobs hold. With
// every slot busy the tick is skipped: the node is serving, and its
// own queue's wait is not foreign load. The idle case — no engine
// serving at all — skips too: no engine, no probe, no GPU touched.
//
// While an AUTO pause holds, the probe keeps measuring, because
// something still serves: URL mode's external engine (not ours to
// stop), or spawn mode's reload attempts — every ReloadInterval the
// children are unparked, health is re-probed, and the probe judges
// the attempt; a collapse parks them again, K clean probes resume.
// A MANUAL pause parks the probe itself: stickiness — no reading
// lifts what the member set by hand.
//
// The probe rides the Run loop's probe ticker, one attempt at a
// time (probeMu's TryLock coalesces overlaps — a probe wedged on
// its timeout does not pile up behind itself).

// probeTokens and probePrompt are the probe's scale: one token, the
// self-benchmark's request shape at minimum size (#16's machinery,
// reused). The reply's content does not matter; the clock does.
const probeTokens = 1
const probePrompt = "."

// ttftWindow is how many clean probes a baseline keeps, and
// ttftLearn is how many it needs before it judges: a collapse
// verdict against a one-sample "baseline" would be noise wearing a
// verdict's clothes.
const ttftWindow = 8
const ttftLearn = 3

// ttft is one endpoint's learned time-to-first-token: the windowed
// median of clean probes. Guarded by the supervisor's probeMu.
type ttft struct {
	samples []time.Duration
}

// sample folds one clean probe into the window.
func (b *ttft) sample(d time.Duration) {
	b.samples = append(b.samples, d)
	if len(b.samples) > ttftWindow {
		b.samples = b.samples[len(b.samples)-ttftWindow:]
	}
}

// ready reports whether the baseline has enough samples to judge.
func (b *ttft) ready() bool { return len(b.samples) >= ttftLearn }

// median is the baseline's value — the middle sample, robust to a
// single slow outlier (a GC pause, a scheduler hiccup).
func (b *ttft) median() time.Duration {
	if len(b.samples) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), b.samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[len(sorted)/2]
}

// reset drops the baseline — the engine stopped serving, and a
// baseline from before the outage is not evidence about after it.
func (b *ttft) reset() { b.samples = nil }

// probeContention is one probe tick: pick a target, measure, and
// report by state. See the file comment for the whole shape.
func (s *Supervisor) probeContention(ctx context.Context) {
	if s.cfg.OnContention == nil && s.cfg.OnRecovery == nil {
		return // unwired: no authority to decide, no GPU to touch
	}
	if !s.probeMu.TryLock() {
		return // the previous probe is still measuring; skip the tick
	}
	defer s.probeMu.Unlock()

	paused, auto := s.pausedState()
	if paused && !auto {
		return // manual pause: the probe parks (stickiness)
	}
	baseURL, model, ok := s.probeTarget()
	if !ok {
		s.maybeReloadAttempt()
		return
	}
	elapsed, err := s.probeModel(ctx, baseURL, model)
	b := s.baselineFor(baseURL)
	if err != nil {
		// An engine that errors is health's domain, not
		// contention's; the baseline it leaves behind is stale
		// until the engine serves again.
		b.reset()
		return
	}
	if !paused {
		if s.collapsed(b, elapsed) {
			if s.cfg.OnContention != nil {
				s.cfg.OnContention(fmt.Sprintf(
					"%s: time-to-first-token %s vs %s baseline (%.1fx)",
					model.ID, elapsed.Round(time.Millisecond), b.median().Round(time.Millisecond), s.cfg.ProbeCollapse))
			}
			return // a collapsed probe does not fold into the baseline
		}
		b.sample(elapsed)
		return
	}
	// Auto-paused, and something serves: the probe is the recovery
	// detector. A collapse parks a reload attempt (spawn mode) and
	// resets the streak; K clean probes report recovery.
	if s.collapsed(b, elapsed) {
		s.recoverRun = 0
		s.parkReloadAttempt()
		return
	}
	b.sample(elapsed)
	s.recoverRun++
	if s.recoverRun >= s.cfg.ProbeRecoverCount && s.cfg.OnRecovery != nil {
		s.recoverRun = 0
		s.cfg.OnRecovery()
	}
}

// collapsed judges one elapsed probe against a ready baseline: N×
// the median AND past the absolute floor — a floorless rule would
// let a 300µs baseline call 1.2ms foreign load.
func (s *Supervisor) collapsed(b *ttft, elapsed time.Duration) bool {
	if !b.ready() {
		return false // still learning: no verdict, no trigger
	}
	return elapsed >= time.Duration(s.cfg.ProbeCollapse*float64(b.median())) &&
		elapsed >= s.cfg.ProbeFloor
}

// probeTarget picks the next endpoint to measure: one with a live
// model and a free slot in the last health probe ("off the serving
// slots"), round-robin so a multi-model node spreads the load. No
// target — idle, or every slot busy serving — is ok=false.
func (s *Supervisor) probeTarget() (baseURL string, model ModelSpec, ok bool) {
	s.mu.Lock()
	slots := make(map[string]int, len(s.models))
	for _, m := range s.models {
		slots[m.ID] = m.SlotsFree
	}
	var candidates []endpoint
	for _, ep := range s.endpoints {
		for _, m := range ep.models {
			if slots[m.ID] > 0 {
				candidates = append(candidates, ep)
				break
			}
		}
	}
	s.mu.Unlock()
	if len(candidates) == 0 {
		return "", ModelSpec{}, false
	}
	ep := candidates[s.probeIdx%len(candidates)]
	s.probeIdx++
	// One model per endpoint, by construction (URL mode serves
	// exactly one; spawn mode gives each model its own process and
	// port), so the endpoint's first model is the model the slot
	// count named.
	return ep.baseURL, ep.models[0], true
}

// baselineFor returns the endpoint's baseline, creating it on first
// use. probeMu-held.
func (s *Supervisor) baselineFor(baseURL string) *ttft {
	b, ok := s.ttft[baseURL]
	if !ok {
		b = &ttft{}
		s.ttft[baseURL] = b
	}
	return b
}

// maybeReloadAttempt is the spawn-mode auto-pause's recovery try:
// with no engine serving (the children are parked), every
// ReloadInterval it unparks them — they reload, the health probe
// tracks them, the contention probe judges them. A collapse parks
// the attempt again; clean probes end the pause. The member just
// took the GPU, so the first attempt waits a full interval after
// the pause (Pause resets reloadTried).
func (s *Supervisor) maybeReloadAttempt() {
	paused, auto := s.pausedState()
	if !paused || !auto || s.cfg.URL != "" {
		return // not an auto-paused spawn-mode node
	}
	s.mu.Lock()
	due := time.Since(s.reloadTried) >= s.cfg.ReloadInterval
	if due {
		s.reloadTried = time.Now()
	}
	s.mu.Unlock()
	if !due {
		return
	}
	s.unparkChildren()
	s.log.Info("contention probe: reload attempt — is the coast clear?")
	if s.runCtx != nil {
		go s.probe(s.runCtx) // track the attempt's health at once
	}
}

// parkReloadAttempt reverses one attempt whose probes still
// collapse: the children die again (VRAM freed), the models leave
// the advertisement, and the next attempt waits the interval. The
// authority's state does not move — it was already auto-paused.
func (s *Supervisor) parkReloadAttempt() {
	if s.cfg.URL != "" {
		return // the external engine is not ours to park
	}
	s.mu.Lock()
	s.childrenWanted = false
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	s.reloadTried = time.Now()
	s.models = nil
	s.mu.Unlock()
	s.stopChildren()
	s.recompute(true)
	s.log.Info("contention probe: foreign load still present; reload parked")
}

// probeModel measures one model's time-to-first-token at probe
// scale: a non-streaming one-token completion, timed wall-clock —
// benchmarkModel's shape (the response arrives whole with an exact
// usage count; the clock is time.Now, because a probe measures real
// time or it measures nothing), at the benchmark's minimum size.
func (s *Supervisor) probeModel(ctx context.Context, baseURL string, m ModelSpec) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout)
	defer cancel()

	body, err := json.Marshal(map[string]any{
		"model":      m.ID,
		"messages":   []map[string]string{{"role": "user", "content": probePrompt}},
		"max_tokens": probeTokens,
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
		return 0, fmt.Errorf("probe request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("probe status %s", resp.Status)
	}
	var out struct {
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("probe response: %w", err)
	}
	if out.Usage.CompletionTokens < 1 {
		return 0, fmt.Errorf("engine reported %d completion tokens", out.Usage.CompletionTokens)
	}
	return time.Since(start), nil
}
