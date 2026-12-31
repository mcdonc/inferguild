package relay_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/relay"
	"github.com/mcdonc/inferguild/protocol"
)

func thinkerCatalog() *fakeRates {
	return &fakeRates{entries: map[string]fakeEntry{
		"m-think": {
			price:     protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling:   1e9,
			reasoning: true,
			maxOutput: 32768,
		},
		"m-plain": {
			price:   protocol.Price{InPer1k: 1, OutPer1k: 2},
			ceiling: 1e9,
		},
	}}
}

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

func sentTokens(t *testing.T, j *protocol.JobStart) *int {
	t.Helper()
	return j.Request.MaxTokens
}

func TestCapDispatchesVerbatim(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: thinkerCatalog()}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest("m-think", 1, "sha256:think")
	waitActive(t, h, "n_a")
	// The stored ad reads declared: the hub degraded the legacy
	// hash-verified word in place (#536).
	waitSlots(t, h, "n_a", []protocol.ModelSlot{{
		ID: "m-think", SlotsFree: 1, Assurance: protocol.AssuranceDeclared,
	}})
	jobs := serveEvents(
		n,
		[]string{"the answer"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
	)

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
	drainStream(t, resp)

	resp = postChat(t, srv, chatBody("m-think", "again", true))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := sentTokens(t, awaitJob(t, jobs)); got != nil {
		t.Fatalf("dispatched max_tokens %v, want nil — omitted stays omitted", got)
	}
	drainStream(t, resp)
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

func TestNoCatalogStillVerbatim(t *testing.T) {
	h, srv := startRelay(t, nil)
	n := dialFakeNode(t, srv, "n_a")
	n.advertise(protocol.NodeStateActive, "m-q4", 1)
	waitActive(t, h, "n_a")
	waitSlots(t, h, "n_a", []protocol.ModelSlot{{
		ID: "m-q4", SlotsFree: 1, Assurance: protocol.AssuranceDeclared,
	}})
	jobs := serveEvents(
		n,
		[]string{"plain"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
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

func TestModelsCarriesOutputCap(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: thinkerCatalog()}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseQueued(protocol.NodeStateActive, 3, []protocol.ModelSlot{
		{ID: "m-think", SlotsFree: 1,
			Assurance: protocol.AssuranceLegacyHashVerified},
		{ID: "m-plain", SlotsFree: 1,
			Assurance: protocol.AssuranceLegacyHashVerified},
	})
	waitActive(t, h, "n_a")
	// The stored ad reads declared: the hub degraded the legacy
	// hash-verified word in place (#536).
	waitSlots(t, h, "n_a", []protocol.ModelSlot{
		{ID: "m-think", SlotsFree: 1, Assurance: protocol.AssuranceDeclared},
		{ID: "m-plain", SlotsFree: 1, Assurance: protocol.AssuranceDeclared},
	})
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

func TestAliasFoldsVerbatim(t *testing.T) {
	h, srv := startRelay(t, func(cfg *relay.Config) {
		cfg.Billing = &relay.Billing{Catalog: thinkerCatalog()}
	})
	n := dialFakeNode(t, srv, "n_a")
	n.advertiseDigest("m-think", 1, "sha256:think")
	waitActive(t, h, "n_a")
	// The stored ad reads declared: the hub degraded the legacy
	// hash-verified word in place (#536).
	waitSlots(t, h, "n_a", []protocol.ModelSlot{{
		ID: "m-think", SlotsFree: 1, Assurance: protocol.AssuranceDeclared,
	}})
	jobs := serveEvents(
		n,
		[]string{"alias answer"},
		protocol.UsageReport{PromptTokens: 4, OutputTokens: 1},
	)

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
	drainStream(t, resp)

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

// drainStream reads a streaming reply to its end. The stream's end
// is the job's end: the relay frees the node's slot when the job
// retires, so the next request routes on a free node.
func drainStream(t *testing.T, resp *http.Response) {
	t.Helper()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain stream: %v", err)
	}
	_ = resp.Body.Close()
}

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
