// Package challenge is the daemon's half of the ladder's
// challenge rung (#91, PROTOCOL.md §9): it answers the guildhall's
// challenge.dispatch — one fixed probe set for one model — by
// running each probe against the engine's OpenAI surface and
// reporting the capture back in one challenge.result frame. The
// two probe kinds are the ladder's evidence: a logprob probe
// captures the per-token logprobs and the requested alternatives
// (the OpenAI `logprobs` field, which vLLM and llama.cpp both
// serve), and a canary probe captures the completion text.
//
// The capture claims nothing. The guildhall compares it against
// the catalog's reference profiles within the per-quant tolerance
// bands (#92) and mints the verdict — the rung's word stays the
// guildhall's, so a node can never self-certify.
//
// The probes carry member-shaped content, so the package sits
// under the RAM-only discipline (#23): no file-writing code, and
// nothing content-bearing in a log line — ids and counts only.
package challenge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/guild/internal/mdns"
	"github.com/mcdonc/inferguild/protocol"
)

// DefaultTimeout bounds one set's whole run — every probe, one
// dispatch. The scheduler re-dispatches a set that never answers,
// but a wedged engine should not hold the node's pause gate for
// that long either: the bound is politeness on both ends. An
// engine that needs longer than five minutes for eight short
// generations is not answering challenges today.
const DefaultTimeout = 5 * time.Minute

// maxCapture bounds one probe's response read — the hub's default
// frame limit, the same budget the job runner reads with. A
// compliant engine answers a capped probe well inside it.
const maxCapture = protocol.MaxFrameBytes

// maxProbeCapture bounds one probe's marshaled outcome — capture,
// text, or engine error alike: the hub's frame limit divided across
// the probe cap, halved. Every probe at the budget answers inside
// one frame with room for the envelope and the rest of the set. A
// compliant outcome sits far under it; an engine that returns
// body-sized text, token lists, or error messages is broken or
// hostile, and the probe fails honestly rather than shipping a
// frame the guildhall drops unread.
const maxProbeCapture = protocol.MaxFrameBytes / protocol.MaxChallengeProbes / 2

// Config tunes a Runner. The zero value is completed in New.
type Config struct {
	// Resolve maps the dispatch's model to the engine base URL
	// serving it — the engine supervisor's endpoints
	// (engine.EngineURL), the same resolver the job path uses. A
	// model with no endpoint is a set the daemon cannot answer: it
	// is refused, and the scheduler learns from the silence.
	Resolve func(model string) (baseURL string, ok bool)

	// Key returns the credential the engine serving the dispatch's
	// model demands (#153), or "" for none. Optional: a nil Key — or
	// an empty answer — sends no Authorization header. The key is
	// transport detail, stamped on the engine request and nothing
	// else.
	Key func(model string) string

	// Verify checks the dispatch's guild signature — main wires
	// catalog.VerifyChallenge against the pinned key's public half.
	// Nil is the fail-closed shape, the same as a dialer with no
	// Catalog callback: no verifier, no answers — every dispatch is
	// refused by absence.
	Verify func(d *protocol.ChallengeDispatch) error

	Client *http.Client // default: no timeout — the run ctx and Timeout bound it

	// Timeout bounds one set's whole run. Zero is DefaultTimeout.
	Timeout time.Duration

	Now func() time.Time
	Log *slog.Logger // default: discard (main installs one)
}

// Runner answers challenge dispatches. Use it as a dial.Config
// Challenges callback:
//
//	dial.Config{Challenges: challenge.New(cfg).Run}
type Runner struct {
	cfg Config
	log *slog.Logger
}

// noRedirect refuses a redirect on the challenge's engine call: an
// engine is a fixed process, named by the config's url, and a
// redirect means the url is wrong or a proxy fronts it. Following
// one would carry the member's credential to an endpoint nobody
// configured.
func noRedirect(
	req *http.Request, _ []*http.Request,
) error {
	return fmt.Errorf(
		"the engine answered a redirect to %s — a challenge is "+
			"sent to the engine the config names, and nowhere else",
		req.URL)
}

// New builds a Runner, completing cfg's zero fields.
func New(cfg Config) *Runner {
	if cfg.Client == nil {
		// #522: the engine's url may carry an mDNS host; the
		// challenge's dialer resolves it over the LAN before the
		// system resolver gets it.
		cfg.Client = &http.Client{
			CheckRedirect: noRedirect,
			Transport:     mdns.Transport(),
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Runner{cfg: cfg, log: cfg.Log}
}

// Run answers one challenge dispatch and emits one challenge.result
// frame — per probe, its capture or its honest failure. The emitted
// message carries no envelope: the session stamps mid/ts on send
// (the Capacity pattern). A refused set — bad signature, bad shape,
// no engine — emits nothing: the scheduler learns from the silence
// and re-dispatches, and the daemon never half-answers a set it
// cannot fully attribute. A ctx that ends mid-run also emits
// nothing: the engine request aborts, and a capture cut short would
// read as a verdict the guildhall cannot place.
func (r *Runner) Run(
	ctx context.Context,
	d *protocol.ChallengeDispatch,
	emit func(protocol.Message),
) {
	if r.cfg.Verify == nil {
		r.log.Warn("challenge dispatch refused; no verifier wired",
			"challenge", d.Challenge, "model", d.Model)
		return
	}
	if err := r.cfg.Verify(d); err != nil {
		r.log.Warn("challenge dispatch refused: signature",
			"challenge", d.Challenge, "model", d.Model, "err", err)
		return
	}
	if err := protocol.ValidateChallenge(d); err != nil {
		r.log.Warn("challenge dispatch refused: shape",
			"challenge", d.Challenge, "model", d.Model, "err", err)
		return
	}
	baseURL, ok := r.cfg.Resolve(d.Model)
	if !ok {
		r.log.Warn("challenge dispatch refused: no engine endpoint",
			"challenge", d.Challenge, "model", d.Model)
		return
	}
	// The engine's credential (#153), when the model's engine demands
	// one. A nil Key resolver or an empty answer sends no header.
	apiKey := ""
	if r.cfg.Key != nil {
		apiKey = r.cfg.Key(d.Model)
	}
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()

	r.log.Info("challenge run started",
		"challenge", d.Challenge, "model", d.Model, "probes", len(d.Probes))
	results := make([]protocol.ProbeResult, 0, len(d.Probes))
	for i := range d.Probes {
		res := r.runProbe(ctx, baseURL, apiKey, d.Model, &d.Probes[i])
		if ctx.Err() != nil {
			r.log.Info("challenge run abandoned",
				"challenge", d.Challenge, "model", d.Model, "err", ctx.Err())
			return
		}
		results = append(results, r.budgeted(res))
	}
	emit(&protocol.ChallengeResult{
		Challenge: d.Challenge,
		Model:     d.Model,
		Probes:    results,
	})
	r.log.Info("challenge run answered",
		"challenge", d.Challenge, "model", d.Model, "probes", len(results))
}

func (r *Runner) runProbe(
	ctx context.Context,
	baseURL, apiKey, model string,
	p *protocol.ChallengeProbe,
) protocol.ProbeResult {
	res := protocol.ProbeResult{Probe: p.ID}
	body, err := probeBody(model, p)
	if err != nil {
		res.Error = "build engine request: " + err.Error()
		return res
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		res.Error = "build engine request: " + err.Error()
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := r.cfg.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return res // abandoned — Run emits nothing for the whole set
		}
		res.Error = "engine unreachable: " + err.Error()
		return res
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		res.Error = "engine returned " + resp.Status
		return res
	}
	cap, err := readCapture(resp)
	if err != nil {
		if ctx.Err() != nil {
			return res
		}
		res.Error = "read engine response: " + err.Error()
		return res
	}
	if cap.errMessage != "" {
		res.Error = "engine error: " + cap.errMessage
		return res
	}
	res.FinishReason = cap.finish
	if p.Kind == protocol.ChallengeCanary {
		// the canary's answer is the capture; a logprob probe's text is implicit in
		// its tokens
		res.Text = cap.text
	} else {
		// a canary captures text, not logprobs — engine noise is not evidence
		res.Logprobs = cap.logprobs
	}
	res.UsageReport = cap.usage
	return res
}

func (r *Runner) budgeted(res protocol.ProbeResult) protocol.ProbeResult {
	b, err := json.Marshal(res)
	if err != nil {
		return protocol.ProbeResult{
			Probe:       res.Probe,
			UsageReport: res.UsageReport,
			Error:       "marshal probe outcome: " + err.Error(),
		}
	}
	if len(b) <= maxProbeCapture {
		return res
	}
	return protocol.ProbeResult{
		Probe:       res.Probe,
		UsageReport: res.UsageReport,
		Error: fmt.Sprintf(
			"probe outcome is %d bytes; the per-probe budget is %d",
			len(b),
			maxProbeCapture,
		),
	}
}

// capture is one probe's decoded engine answer: the OpenAI fields
// the result carries, minus the envelope the daemon owns.
type capture struct {
	finish   string
	text     string
	logprobs []protocol.TokenLogprob
	usage    protocol.UsageReport
	// errMessage is OpenAI's error object when the engine answered
	// 200 with one — an engine-level refusal inside a clean status.
	errMessage string
}

func readCapture(resp *http.Response) (capture, error) {
	var cap capture
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string          `json:"finish_reason"`
			Logprobs     *choiceLogprobs `json:"logprobs"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxCapture))
	if err := dec.Decode(&body); err != nil {
		return cap, err
	}
	if body.Error != nil {
		cap.errMessage = body.Error.Message
		return cap, nil
	}
	if len(body.Choices) > 0 {
		c := &body.Choices[0]
		cap.finish = c.FinishReason
		cap.text = c.Message.Content
		if c.Logprobs != nil {
			cap.logprobs = c.Logprobs.content()
		}
	}
	if body.Usage != nil {
		cap.usage = protocol.UsageReport{
			PromptTokens: body.Usage.PromptTokens,
			OutputTokens: body.Usage.CompletionTokens,
		}
	}
	return cap, nil
}

// choiceLogprobs is the OpenAI logprobs object of one choice: the
// per-generated-token entries the capture forwards.
type choiceLogprobs struct {
	Content []contentToken `json:"content"`
}

// contentToken is one entry of logprobs.content.
type contentToken struct {
	Token       string     `json:"token"`
	Logprob     float64    `json:"logprob"`
	TopLogprobs []altToken `json:"top_logprobs"`
}

// altToken is one alternative in an entry's top_logprobs list.
type altToken struct {
	Token   string  `json:"token"`
	Logprob float64 `json:"logprob"`
}

func (c *choiceLogprobs) content() []protocol.TokenLogprob {
	out := make([]protocol.TokenLogprob, 0, len(c.Content))
	for _, t := range c.Content {
		tl := protocol.TokenLogprob{Token: t.Token, Logprob: t.Logprob}
		for _, a := range t.TopLogprobs {
			tl.Top = append(
				tl.Top,
				protocol.TopLogprob{Token: a.Token, Logprob: a.Logprob},
			)
		}
		out = append(out, tl)
	}
	return out
}

func probeBody(model string, p *protocol.ChallengeProbe) ([]byte, error) {
	body := map[string]any{
		"model":      model,
		"messages":   p.Messages,
		"max_tokens": p.MaxTokens,
		"stream":     false,
	}
	if p.Temperature != nil {
		body["temperature"] = *p.Temperature
	}
	if p.Kind == protocol.ChallengeLogprob {
		body["logprobs"] = true
		body["top_logprobs"] = p.TopLogprobs
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode probe request: %w", err)
	}
	return b, nil
}
