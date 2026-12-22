package relay_test

// --- #114: the reasoning budget hint. A thinking model's entry
// --- carries reasoning_min_tokens — the tokens it typically spends
// --- in reasoning_content before user-visible content. The gateway
// --- raises a request below the hint (or without a max_tokens at
// --- all) to the hint before dispatch, names the hint in
// --- X-Guild-Reasoning-Budget on every response for the model, and
// --- leaves both a request at or above the hint and a model with
// --- no hint entirely alone.

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// reasonerCatalog is one thinking model's Book of Rates: a hint of
// 1024, the digest the attestation gate reads.
func reasonerCatalog(hint int) *fakeRates {
	return &fakeRates{entries: map[string]fakeEntry{
		"m-think": {
			price:        protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling:      1e9,
			digest:       "sha256:think",
			reasoningMin: hint,
		},
	}}
}

// awaitJob reads one job.start the node received.
func awaitJob(t *testing.T, jobs chan *protocol.JobStart) *protocol.JobStart {
	t.Helper()
	select {
	case j := <-jobs:
		return j
	case <-time.After(2 * time.Second):
		t.Fatal("node never saw the job.start")
		return nil
	}
}

// sentTokens reads the dispatched request's max_tokens, nil
// included — the nil case is its own fact (nothing was raised and
// nothing was set).
func sentTokens(t *testing.T, j *protocol.JobStart) *int {
	t.Helper()
	return j.Request.MaxTokens
}

// TestReasoningBudgetRaise pins the raise: a request below the hint
// is dispatched at the hint, a request without any max_tokens is
// raised too, a request at or above the hint passes untouched, and
// every response for the model carries the hint in
// X-Guild-Reasoning-Budget — the number a client budgets its next
// request from.
func TestReasoningBudgetRaise(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: reasonerCatalog(1024)}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-think", 1, "sha256:think")
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"the answer"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
		"stop",
	)

	// Below the hint: raised, and the header names the hint.
	resp := postChat(
		t, srv, chatBody("m-think", "hi", true, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "1024" {
		t.Fatalf("reasoning budget header %q, want 1024", got)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 1024 {
		t.Fatalf("dispatched max_tokens %v, want 1024", got)
	}

	// No max_tokens at all: the same raise — an unset cap on a
	// reasoner is the empty-answer failure at its most silent.
	resp = postChat(t, srv, chatBody("m-think", "again", true))
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "1024" {
		t.Fatalf("reasoning budget header %q, want 1024", got)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 1024 {
		t.Fatalf("dispatched max_tokens %v, want 1024", got)
	}

	// At the hint: untouched — the client asked for exactly the
	// budget, and the gateway does not second-guess it.
	resp = postChat(
		t, srv, chatBody("m-think", "precise", true, `"max_tokens":1024`),
	)
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 1024 {
		t.Fatalf("dispatched max_tokens %v, want the client's 1024", got)
	}

	// Above the hint: the client's own ceiling stands — the hint is
	// a floor, never a clamp.
	resp = postChat(
		t, srv, chatBody("m-think", "roomy", true, `"max_tokens":3000`),
	)
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "1024" {
		t.Fatalf("reasoning budget header %q, want the hint 1024", got)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 3000 {
		t.Fatalf("dispatched max_tokens %v, want the client's 3000", got)
	}
}

// TestNoHintNeverRaised pins the other half: a model whose entry
// names no hint dispatches the client's max_tokens verbatim and
// answers without the header — the raise is a per-model fact from
// the Book of Rates, never a gateway guess.
func TestNoHintNeverRaised(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-plain": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:plain",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-plain", 1, "sha256:plain")
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"plain"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
		"stop",
	)
	resp := postChat(
		t, srv, chatBody("m-plain", "hi", true, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "" {
		t.Fatalf("reasoning budget header %q, want none — no hint, no header", got)
	}
	got := sentTokens(t, awaitJob(t, jobs))
	if got == nil || *got != 200 {
		t.Fatalf("dispatched max_tokens %v, want the client's 200", got)
	}
}

// TestReasoningBudgetBuffered pins the raise on the stream:false
// path: the buffered renderer gets the same raised dispatch and the
// same header — one raise, applied before either render path
// begins.
func TestReasoningBudgetBuffered(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: reasonerCatalog(1024)}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-think", 1, "sha256:think")
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"buffered answer"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 2},
		"stop",
	)
	resp := postChat(
		t, srv, chatBody("m-think", "hi", false, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "1024" {
		t.Fatalf("reasoning budget header %q, want 1024", got)
	}
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	got := ""
	if len(body.Choices) == 1 {
		got = body.Choices[0].Message.Content
	}
	if got != "buffered answer" {
		t.Fatalf("body %+v", body)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 1024 {
		t.Fatalf("dispatched max_tokens %v, want 1024", got)
	}
}

// TestNoBillingNeverRaised pins the nil seam: no Book of Rates, no
// hint, no raise, no header — the gateway never guesses a budget a
// catalog did not carry.
func TestNoBillingNeverRaised(t *testing.T) {
	h, srv := startRelay(t, nil) // Billing nil: the flag-seam world
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"plain"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
		"stop",
	)
	resp := postChat(
		t, srv, chatBody("m-q4", "hi", true, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "" {
		t.Fatalf("reasoning budget header %q, want none", got)
	}
	got := sentTokens(t, awaitJob(t, jobs))
	if got == nil || *got != 200 {
		t.Fatalf("dispatched max_tokens %v, want the client's 200", got)
	}
}

// TestReasoningBudgetSurvivesReroute pins the raise's persistence
// across a reject: the raised request is the one parsed request,
// and a reroute re-dispatches it verbatim — the second node's
// job.start carries the budget, not the client's original cap.
func TestReasoningBudgetSurvivesReroute(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: reasonerCatalog(1024)}
	})
	nA := dialFakeNode(t, srv, "n_a")
	nA.advertiseDigest(protocol.NodeStateActive, "m-think", 1, "sha256:think")
	waitActive(t, h, "n_a")
	nB := dialFakeNode(t, srv, "n_b")
	nB.advertiseDigest(protocol.NodeStateActive, "m-think", 1, "sha256:think")
	waitActive(t, h, "n_b")

	startsA := make(chan *protocol.JobStart, 4)
	go func() {
		for {
			m := nA.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				startsA <- job
				nA.send(&protocol.JobReject{Job: job.Job, Reason: "overloaded"})
			}
		}
	}()
	startsB := make(chan *protocol.JobStart, 4)
	go func() {
		for {
			m := nB.recvMaybe(2 * time.Second)
			if m == nil {
				return
			}
			if job, ok := m.(*protocol.JobStart); ok {
				startsB <- job
				nB.send(&protocol.StreamDelta{Job: job.Job, Text: "by b"})
				nB.send(&protocol.StreamDone{
					Job: job.Job, FinishReason: "stop",
					UsageReport: protocol.UsageReport{
						PromptTokens: 2, OutputTokens: 2,
					},
				})
			}
		}
	}()

	resp := postChat(
		t, srv, chatBody("m-think", "hi", true, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want the reroute to serve", resp.StatusCode)
	}
	for _, ch := range []chan *protocol.JobStart{startsA, startsB} {
		got := sentTokens(t, awaitJob(t, ch))
		if got == nil || *got != 1024 {
			t.Fatalf("dispatched max_tokens %v, want 1024 on every attempt", got)
		}
	}
}

// TestErrorAnswerCarriesTheHeader pins the header comment's claim:
// the hint is set before dispatch, so an error answer for the model
// carries it too — here the 404 when no node serves the model.
func TestErrorAnswerCarriesTheHeader(t *testing.T) {
	_, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: reasonerCatalog(1024)}
	})
	// No node ever connects: dispatch 404s, after the header was set.
	resp := postChat(
		t, srv, chatBody("m-think", "hi", true, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404 model_not_found", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "1024" {
		t.Fatalf("reasoning budget header %q, want 1024 on the 404 too", got)
	}
}

// TestModelsCarriesReasoningHint pins the models surface (#114):
// the hint travels as x-guild-reasoning-min-tokens, a thinking
// model's label ends with "· thinks", and an instruct entry reads
// zero and plain. The node serving both models is the served set's
// (#179) — unserved entries do not list at all.
func TestModelsCarriesReasoningHint(t *testing.T) {
	cat := &fakeRates{entries: map[string]fakeEntry{
		"m-think": {
			price:        protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling:      1e9,
			digest:       "sha256:think",
			reasoningMin: 1024,
		},
		"m-plain": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:plain",
		},
	}}
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: cat}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 3, []protocol.ModelSlot{
		{ID: "m-think", SlotsFree: 1, Digest: "sha256:think",
			Assurance: protocol.AssuranceHashVerified},
		{ID: "m-plain", SlotsFree: 1, Digest: "sha256:plain",
			Assurance: protocol.AssuranceHashVerified},
	})
	waitActive(t, h, "n_a")
	list := getModels(t, srv)
	think := entryOf(t, list, "m-think")
	if think.XGuildReasoningMinTokens != 1024 {
		t.Fatalf(
			"%s: x-guild-reasoning-min-tokens %d, want 1024",
			think.ID,
			think.XGuildReasoningMinTokens,
		)
	}
	if want := "M Think · 1 node hot · queue 3 · thinks"; think.Label != want {
		t.Fatalf("label %q, want %q", think.Label, want)
	}
	plain := entryOf(t, list, "m-plain")
	if plain.XGuildReasoningMinTokens != 0 {
		t.Fatalf(
			"%s: x-guild-reasoning-min-tokens %d, want 0 — no hint",
			plain.ID,
			plain.XGuildReasoningMinTokens,
		)
	}
	if want := "M Plain · 1 node hot · queue 3"; plain.Label != want {
		t.Fatalf("label %q, want %q — no hint, no thinks mark", plain.Label, want)
	}
}

// TestReasoningBudgetAlias pins the #212 failure chain end to end: a
// client that sends OpenAI's current word alone —
// max_completion_tokens, no max_tokens — still gets the raise, and
// the dispatched request carries one word for the one field. The
// engine refuses a body carrying both ("max_completion_tokens:
// disagrees with max_tokens, which is the same field"), so the relay
// body is asserted, not just the parsed field: the job's request
// marshals with max_tokens and without the alias, the shape the
// engine body builder produces from it.
func TestReasoningBudgetAlias(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: reasonerCatalog(1024)}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest(protocol.NodeStateActive, "m-think", 1, "sha256:think")
	waitActive(t, h, "n_a")
	jobs := serveEvents(
		n,
		[]string{"alias answer"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
		"stop",
	)

	// Below the hint through the alias: raised, and one word on the
	// wire.
	resp := postChat(
		t, srv,
		chatBody("m-think", "hi", true, `"max_completion_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	j := awaitJob(t, jobs)
	if got := j.Request.MaxTokens; got == nil || *got != 1024 {
		t.Fatalf("dispatched max_tokens %v, want the raised 1024", got)
	}
	body := relayBody(t, j)
	if body["max_tokens"] != float64(1024) {
		t.Fatalf("relayed max_tokens = %v, want 1024: %v", body["max_tokens"], body)
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Fatalf("alias re-emitted beside the declared word: %v", body)
	}

	// Above the hint through the alias: the client's own ceiling, not
	// a raise — 2048, not the hint, pins the difference — and still
	// one word.
	resp = postChat(
		t, srv,
		chatBody("m-think", "roomy", true, `"max_completion_tokens":2048`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	j = awaitJob(t, jobs)
	if got := j.Request.MaxTokens; got == nil || *got != 2048 {
		t.Fatalf("dispatched max_tokens %v, want the client's 2048", got)
	}
	if _, ok := relayBody(t, j)["max_completion_tokens"]; ok {
		t.Fatalf("alias re-emitted beside the declared word")
	}

	// A malformed alias on a thinking model — the corner where the
	// raise once met the verbatim alias on the wire (#212's frame-
	// level form): the alias is dropped at parse, the raise sets the
	// hint, and the engine body carries one word. A null alias never
	// rides beside a raised max_tokens again.
	resp = postChat(
		t, srv,
		chatBody("m-think", "garbage", true, `"max_completion_tokens":null`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	j = awaitJob(t, jobs)
	if got := j.Request.MaxTokens; got == nil || *got != 1024 {
		t.Fatalf("dispatched max_tokens %v, want the raised 1024", got)
	}
	body = relayBody(t, j)
	if body["max_tokens"] != float64(1024) {
		t.Fatalf("relayed max_tokens = %v, want 1024: %v", body["max_tokens"], body)
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Fatalf("malformed alias re-emitted beside the raised word: %v", body)
	}
}

// relayBody marshals the job's request the way the daemon's engine
// body builder does (json.Marshal of the ChatRequest) and reads it
// back as a map — the engine-visible shape, not the parsed struct.
func relayBody(t *testing.T, j *protocol.JobStart) map[string]any {
	t.Helper()
	b, err := json.Marshal(j.Request)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	return body
}
