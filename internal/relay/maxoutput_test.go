package relay_test

// --- #236: the output cap travels; the gateway never rewrites it.
// --- A thinking model's entry carries reasoning (the "this model
// --- thinks" flag) and max_output_tokens (the reply's ceiling, the
// --- catalog's own number). The published cap is the one owner of
// --- the output budget, so the gateway dispatches the client's
// --- max_tokens verbatim — #114's raise-to-floor retired with it.

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

// thinkerCatalog is one thinking model's Book of Rates: the flag,
// the cap, the digest the attestation gate reads.
func thinkerCatalog() *fakeRates {
	return &fakeRates{entries: map[string]fakeEntry{
		"m-think": {
			price:     protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling:   1e9,
			digest:    "sha256:think",
			reasoning: true,
			maxOutput: 32768,
		},
		"m-plain": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
			digest:  "sha256:plain",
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
// included — the nil case is its own fact (the client omitted the
// cap, and the gateway did not invent one).
func sentTokens(t *testing.T, j *protocol.JobStart) *int {
	t.Helper()
	return j.Request.MaxTokens
}

// TestCapDispatchesVerbatim pins the owner rule: the client's
// max_tokens reaches the engine untouched on a thinking model —
// no raise, no budget header — and an omitted cap stays omitted.
// The published cap (#236) is the ceiling clients offer; the
// gateway is not a second opinion on it.
func TestCapDispatchesVerbatim(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: thinkerCatalog()}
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

	// The client's cap stands, however far below the published cap
	// it sits — the client chose it.
	resp := postChat(
		t, srv, chatBody("m-think", "hi", true, `"max_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Guild-Reasoning-Budget"); got != "" {
		t.Fatalf("reasoning budget header %q, want none — "+
			"the header retired with the raise", got)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 200 {
		t.Fatalf("dispatched max_tokens %v, want the client's 200", got)
	}

	// An omitted cap stays omitted: the engine's own default rules
	// the reply, not a gateway-invented number. The buffered path
	// gets the same verbatim dispatch — one pass-through, applied
	// before either render path begins.
	resp = postChat(t, srv, chatBody("m-think", "again", true))
	if got := sentTokens(t, awaitJob(t, jobs)); got != nil {
		t.Fatalf("dispatched max_tokens %v, want nil — omitted stays omitted", got)
	}
	resp = postChat(t, srv,
		chatBody("m-think", "buffered", false, `"max_tokens":300`))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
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
	if len(body.Choices) != 1 || body.Choices[0].Message.Content != "the answer" {
		t.Fatalf("buffered body %+v", body)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got == nil || *got != 300 {
		t.Fatalf("dispatched max_tokens %v, want the client's 300 "+
			"on the buffered path", got)
	}
}

// TestNoCatalogStillVerbatim pins the nil seam: no Book of Rates,
// no cap, and the client's max_tokens still dispatches verbatim —
// the pass-through is unconditional, catalog or no catalog.
func TestNoCatalogStillVerbatim(t *testing.T) {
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
	got := sentTokens(t, awaitJob(t, jobs))
	if got == nil || *got != 200 {
		t.Fatalf("dispatched max_tokens %v, want the client's 200", got)
	}
}

// TestModelsCarriesOutputCap pins the models surface (#236): the
// cap travels as x-guild-max-output-tokens and the thinking flag
// as x-guild-reasoning, a thinking model's label ends with
// "· thinks", and an instruct entry reads zero, false, and plain.
// The node serving both models is the served set's (#179) —
// unserved entries do not list at all.
func TestModelsCarriesOutputCap(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: thinkerCatalog()}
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
	if think.XGuildMaxOutputTokens != 32768 {
		t.Fatalf(
			"%s: x-guild-max-output-tokens %d, want 32768",
			think.ID,
			think.XGuildMaxOutputTokens,
		)
	}
	if !think.XGuildReasoning {
		t.Fatalf("%s: x-guild-reasoning false, want true", think.ID)
	}
	if want := "M Think · 1 node hot · queue 3 · thinks"; think.Label != want {
		t.Fatalf("label %q, want %q", think.Label, want)
	}
	plain := entryOf(t, list, "m-plain")
	if plain.XGuildMaxOutputTokens != 0 || plain.XGuildReasoning {
		t.Fatalf(
			"%s: cap %d flag %v, want zero and false — an instruct entry names neither",
			plain.ID,
			plain.XGuildMaxOutputTokens,
			plain.XGuildReasoning,
		)
	}
	if want := "M Plain · 1 node hot · queue 3"; plain.Label != want {
		t.Fatalf("label %q, want %q — no flag, no thinks mark", plain.Label, want)
	}
}

// TestAliasFoldsVerbatim pins the #212 fold end to end, under the
// retired raise: a client that sends OpenAI's current word alone —
// max_completion_tokens, no max_tokens — dispatches that ceiling
// under the declared word, and the engine body carries one word
// for the one field. The engine refuses a body carrying both, so
// the relay body is asserted, not just the parsed field.
func TestAliasFoldsVerbatim(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: thinkerCatalog()}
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

	// The alias names the cap; one word reaches the engine.
	resp := postChat(
		t, srv,
		chatBody("m-think", "hi", true, `"max_completion_tokens":200`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	j := awaitJob(t, jobs)
	if got := j.Request.MaxTokens; got == nil || *got != 200 {
		t.Fatalf("dispatched max_tokens %v, want the client's 200", got)
	}
	body := relayBody(t, j)
	if body["max_tokens"] != float64(200) {
		t.Fatalf("relayed max_tokens = %v, want 200: %v", body["max_tokens"], body)
	}
	if _, ok := body["max_completion_tokens"]; ok {
		t.Fatalf("alias re-emitted beside the declared word: %v", body)
	}

	// A malformed alias is dropped at parse: the cap reads as
	// omitted and nothing rides beside it.
	resp = postChat(
		t, srv,
		chatBody("m-think", "garbage", true, `"max_completion_tokens":null`),
	)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	j = awaitJob(t, jobs)
	if got := sentTokens(t, j); got != nil {
		t.Fatalf("dispatched max_tokens %v, want nil — "+
			"a dropped alias names no cap", got)
	}
	if _, ok := relayBody(t, j)["max_completion_tokens"]; ok {
		t.Fatalf("malformed alias re-emitted beside the declared word")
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
